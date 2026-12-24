/*
Copyright 2026 Flant JSC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/
package manifestcapture

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	controllerruntime "sigs.k8s.io/controller-runtime"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/deckhouse/sds-common-lib/logger"
	storagev1alpha1 "github.com/deckhouse/state-snapshotter/api/v1alpha1"
	deckhousev1alpha1 "github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/internal/deckhouseio/v1alpha1"
	"github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/pkg/config"
	"github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/pkg/manifestchunk"
)

// incompressible returns n Base64 characters of random data, as in a Secret with an archive or a key store.
func incompressible(n int) string {
	raw := make([]byte, n)
	rand.New(rand.NewSource(1)).Read(raw)
	return base64.StdEncoding.EncodeToString(raw)[:n]
}

func secretOf(name string, chars int) unstructured.Unstructured {
	return unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "Secret",
		"metadata": map[string]interface{}{"name": name, "namespace": "app"},
		"data":     map[string]interface{}{"blob": incompressible(chars)},
	}}
}

func chunkLimitController(t *testing.T, maxChunkSize int64, funcs interceptor.Funcs, objs ...ctrlclient.Object) (*ManifestCheckpointController, ctrlclient.Client) {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, storagev1alpha1.AddToScheme, deckhousev1alpha1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithRESTMapper(testRESTMapper()).WithObjects(objs...).
		WithStatusSubresource(&storagev1alpha1.ManifestCaptureRequest{}, &storagev1alpha1.ManifestCheckpoint{}).
		WithInterceptorFuncs(funcs).Build()
	r, err := NewManifestCheckpointController(cl, cl, scheme, logger.NewNop(),
		&config.Options{DefaultTTL: 10 * time.Minute, DefaultTTLStr: "10m", MaxChunkSizeBytes: maxChunkSize})
	if err != nil {
		t.Fatal(err)
	}
	return r, cl
}

func storedChunks(t *testing.T, cl ctrlclient.Client) []storagev1alpha1.ManifestCheckpointContentChunk {
	t.Helper()
	list := &storagev1alpha1.ManifestCheckpointContentChunkList{}
	if err := cl.List(context.Background(), list); err != nil {
		t.Fatal(err)
	}
	return list.Items
}

// largestStoredSecret finds how many characters of data still fit into a chunk.
func largestStoredSecret(t *testing.T) int {
	t.Helper()
	fits, refused := 900_000, 1_100_000
	for refused-fits > 1 {
		middle := (fits + refused) / 2
		r, _ := chunkLimitController(t, config.DefaultMaxChunkSizeBytes, interceptor.Funcs{})
		if _, err := r.createChunks(context.Background(), "cp", "uid", []unstructured.Unstructured{secretOf("s", middle)}); err != nil {
			refused = middle
		} else {
			fits = middle
		}
	}
	return fits
}

func TestCreateChunks_ObjectAtTheLimit(t *testing.T) {
	ctx := context.Background()
	fits := largestStoredSecret(t)

	// Whatever limit is configured, an object is refused only when the API server would refuse it.
	for _, maxChunkSize := range []int64{1000, config.DefaultMaxChunkSizeBytes, 5_000_000} {
		t.Run(fmt.Sprintf("maxChunkSizeBytes %d", maxChunkSize), func(t *testing.T) {
			r, cl := chunkLimitController(t, maxChunkSize, interceptor.Funcs{})
			if _, err := r.createChunks(ctx, "cp", "uid", []unstructured.Unstructured{secretOf("s", fits)}); err != nil {
				t.Fatalf("the largest object that fits is refused: %v", err)
			}
			chunks := storedChunks(t, cl)
			if len(chunks) != 1 || len(chunks[0].Spec.Data) != manifestchunk.MaxDataLength {
				t.Fatalf("want one chunk with %d characters of data", manifestchunk.MaxDataLength)
			}

			r, cl = chunkLimitController(t, maxChunkSize, interceptor.Funcs{})
			_, err := r.createChunks(ctx, "cp", "uid", []unstructured.Unstructured{secretOf("s", fits+1)})
			var tooLarge *manifestchunk.TooLargeError
			if !errors.As(err, &tooLarge) || !isTerminalCaptureError(err) {
				t.Fatalf("error = %v, want a terminal TooLargeError", err)
			}
			if len(storedChunks(t, cl)) != 0 {
				t.Error("a refused capture left chunks")
			}
		})
	}
}

// Together these objects fill more than one chunk, and none of them is too large.
func TestCreateChunks_GroupsStayWithinTheLimit(t *testing.T) {
	objects := make([]unstructured.Unstructured, 0, 40)
	for i := range 40 {
		objects = append(objects, unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "v1", "kind": "ConfigMap",
			"metadata": map[string]interface{}{"name": fmt.Sprintf("cm-%02d", i), "namespace": "app"},
			"data":     map[string]interface{}{"blob": incompressible(2_000_000)[i*45_000 : (i+1)*45_000]},
		}})
	}
	r, cl := chunkLimitController(t, config.DefaultMaxChunkSizeBytes, interceptor.Funcs{})
	infos, err := r.createChunks(context.Background(), "cp", "uid", objects)
	if err != nil {
		t.Fatal(err)
	}
	total := 0
	for _, info := range infos {
		total += info.ObjectsCount
	}
	if total != len(objects) || len(infos) < 2 {
		t.Errorf("%d objects in %d chunks, want %d in several", total, len(infos), len(objects))
	}
	for _, chunk := range storedChunks(t, cl) {
		if len(chunk.Spec.Data) > manifestchunk.MaxDataLength {
			t.Errorf("chunk %d has %d characters of data", chunk.Spec.Index, len(chunk.Spec.Data))
		}
	}
}

// captureOfConfigMaps returns a request for four ConfigMaps: two with the given amount of data between two small ones.
func captureOfConfigMaps(t *testing.T, large int, funcs interceptor.Funcs) (*ManifestCheckpointController, ctrlclient.Client, controllerruntime.Request) {
	t.Helper()
	mcr := &storagev1alpha1.ManifestCaptureRequest{
		ObjectMeta: metav1.ObjectMeta{
			Name: "mcr", Namespace: "app", UID: "mcr-uid",
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "Snapshot", Name: "snap", UID: "snap-uid", Controller: ptr.To(true)}},
		},
	}
	objs := []ctrlclient.Object{mcr}
	for _, name := range []string{"a-small", "b-large", "c-large", "d-small"} {
		size := 1000
		if strings.HasSuffix(name, "large") {
			size = large
		}
		mcr.Spec.Targets = append(mcr.Spec.Targets, storagev1alpha1.ManifestTarget{APIVersion: "v1", Kind: "ConfigMap", Name: name})
		objs = append(objs, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "app", UID: types.UID(name)},
			Data:       map[string]string{"blob": incompressible(size)},
		})
	}
	r, cl := chunkLimitController(t, config.DefaultMaxChunkSizeBytes, funcs, objs...)
	return r, cl, controllerruntime.Request{NamespacedName: ctrlclient.ObjectKeyFromObject(mcr)}
}

func TestCaptureOfTooLargeObjectsFailsForGood(t *testing.T) {
	ctx := context.Background()
	r, cl, req := captureOfConfigMaps(t, 1_100_000, interceptor.Funcs{})
	for range 3 {
		if result, err := r.Reconcile(ctx, req); err != nil || !result.IsZero() {
			t.Fatalf("Reconcile() = %+v, %v; want no retry", result, err)
		}
	}

	mcr := &storagev1alpha1.ManifestCaptureRequest{}
	if err := cl.Get(ctx, req.NamespacedName, mcr); err != nil {
		t.Fatal(err)
	}
	if mcr.Status.CheckpointName == "" {
		t.Fatal("the request does not name its checkpoint, so the snapshot cannot learn about the failure")
	}
	checkpoint := &storagev1alpha1.ManifestCheckpoint{}
	if err := cl.Get(ctx, ctrlclient.ObjectKey{Name: mcr.Status.CheckpointName}, checkpoint); err != nil {
		t.Fatal(err)
	}
	for kind, conditions := range map[string][]metav1.Condition{"request": mcr.Status.Conditions, "checkpoint": checkpoint.Status.Conditions} {
		ready := meta.FindStatusCondition(conditions, "Ready")
		if ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != "Failed" {
			t.Fatalf("%s Ready = %+v, want Failed", kind, ready)
		}
		for _, want := range []string{"2 object(s)", "ConfigMap app/b-large", "ConfigMap app/c-large", "1048576 bytes"} {
			if !strings.Contains(ready.Message, want) {
				t.Errorf("%s message %q does not contain %q", kind, ready.Message, want)
			}
		}
		if strings.Contains(ready.Message, incompressible(1000)[:20]) {
			t.Errorf("%s message quotes the object", kind)
		}
	}
	if len(storedChunks(t, cl)) != 0 {
		t.Error("the failed capture left chunks")
	}

	// The TTL must not remove the request while the snapshot exists: the snapshot would create it again.
	mcr.Status.CompletionTimestamp = ptr.To(metav1.NewTime(time.Now().Add(-24 * time.Hour)))
	if err := cl.Status().Update(ctx, mcr); err != nil {
		t.Fatal(err)
	}
	r.scanAndDeleteExpiredMCRs(ctx, cl)
	if err := cl.Get(ctx, req.NamespacedName, mcr); err != nil {
		t.Errorf("the failed request of a live snapshot: %v", err)
	}
	mcr.OwnerReferences = nil
	if err := cl.Update(ctx, mcr); err != nil {
		t.Fatal(err)
	}
	r.scanAndDeleteExpiredMCRs(ctx, cl)
	if err := cl.Get(ctx, req.NamespacedName, mcr); ctrlclient.IgnoreNotFound(err) != nil || err == nil {
		t.Errorf("a request without an owner is kept after its TTL: %v", err)
	}
}

// A request that ended before its checkpoint would leave the snapshot waiting for the checkpoint forever.
func TestCaptureFailureIsRetriedUntilTheCheckpointHasIt(t *testing.T) {
	ctx := context.Background()
	refuse := true
	r, cl, req := captureOfConfigMaps(t, 1_100_000, interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c ctrlclient.Client, sub string, obj ctrlclient.Object, opts ...ctrlclient.SubResourceUpdateOption) error {
			if cp, ok := obj.(*storagev1alpha1.ManifestCheckpoint); ok && refuse && meta.FindStatusCondition(cp.Status.Conditions, "Ready").Reason == "Failed" {
				return errors.New("apiserver blip")
			}
			return c.SubResource(sub).Update(ctx, obj, opts...)
		},
	})
	if _, err := r.Reconcile(ctx, req); err == nil {
		t.Fatal("the lost status update is not retried")
	}
	refuse = false
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	mcr := &storagev1alpha1.ManifestCaptureRequest{}
	if err := cl.Get(ctx, req.NamespacedName, mcr); err != nil {
		t.Fatal(err)
	}
	if !r.isTerminal(mcr) || mcr.Status.CheckpointName == "" {
		t.Errorf("status = %+v, want a failure that names the checkpoint", mcr.Status)
	}
	if message := meta.FindStatusCondition(mcr.Status.Conditions, "Ready").Message; !strings.Contains(message, "c-large") || strings.Contains(message, recreateHint) {
		t.Errorf("message = %q, want the recorded failure", message)
	}
}

// The failure is recorded in the checkpoint, but not in the request, and an object is gone before the retry.
func TestRecordedFailureOutlivesTheObjects(t *testing.T) {
	ctx := context.Background()
	refuse := true
	r, cl, req := captureOfConfigMaps(t, 1_100_000, interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, c ctrlclient.Client, sub string, obj ctrlclient.Object, patch ctrlclient.Patch, opts ...ctrlclient.SubResourcePatchOption) error {
			if mcr, ok := obj.(*storagev1alpha1.ManifestCaptureRequest); ok && refuse && meta.FindStatusCondition(mcr.Status.Conditions, "Ready").Reason == "Failed" {
				return errors.New("apiserver blip")
			}
			return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
		},
	})
	if _, err := r.Reconcile(ctx, req); err == nil {
		t.Fatal("the lost status update is not retried")
	}
	refuse = false
	if err := cl.Delete(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "a-small", Namespace: "app"}}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := r.Reconcile(ctx, req); err != nil {
			t.Fatal(err)
		}
	}
	mcr := &storagev1alpha1.ManifestCaptureRequest{}
	if err := cl.Get(ctx, req.NamespacedName, mcr); err != nil {
		t.Fatal(err)
	}
	if message := meta.FindStatusCondition(mcr.Status.Conditions, "Ready").Message; mcr.Status.CheckpointName == "" ||
		!strings.Contains(message, "c-large") || strings.Contains(message, recreateHint) {
		t.Errorf("status = %+v, want the recorded failure", mcr.Status)
	}
}

// The first attempt wrote chunks and was interrupted, and an object has grown before the second one.
func TestFailedCaptureDeletesChunksOfAnEarlierAttempt(t *testing.T) {
	ctx := context.Background()
	creations, deletions := 0, 0
	r, cl, req := captureOfConfigMaps(t, 700_000, interceptor.Funcs{
		Create: func(ctx context.Context, c ctrlclient.WithWatch, obj ctrlclient.Object, opts ...ctrlclient.CreateOption) error {
			if _, ok := obj.(*storagev1alpha1.ManifestCheckpointContentChunk); ok {
				if creations++; creations == 3 {
					return errors.New("apiserver blip")
				}
			}
			return c.Create(ctx, obj, opts...)
		},
		Delete: func(ctx context.Context, c ctrlclient.WithWatch, obj ctrlclient.Object, opts ...ctrlclient.DeleteOption) error {
			if deletions++; deletions == 2 {
				return errors.New("apiserver blip")
			}
			return c.Delete(ctx, obj, opts...)
		},
	})
	// Every object gets a chunk of its own.
	r.Config.MaxChunkSizeBytes = 1
	foreign := &storagev1alpha1.ManifestCheckpointContentChunk{ObjectMeta: metav1.ObjectMeta{Name: "foreign"}}
	if err := cl.Create(ctx, foreign); err != nil {
		t.Fatal(err)
	}
	creations = 0
	if _, err := r.Reconcile(ctx, req); err == nil || len(storedChunks(t, cl)) != 3 {
		t.Fatalf("error %v, %d chunks; want an interrupted capture with two chunks and the foreign one", err, len(storedChunks(t, cl)))
	}

	grown := &corev1.ConfigMap{}
	if err := cl.Get(ctx, ctrlclient.ObjectKey{Namespace: "app", Name: "c-large"}, grown); err != nil {
		t.Fatal(err)
	}
	grown.Data["more"] = incompressible(400_000)
	if err := cl.Update(ctx, grown); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx, req); err == nil {
		t.Fatal("the interrupted deletion is not retried")
	}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	if left := storedChunks(t, cl); len(left) != 1 || left[0].Name != "foreign" {
		t.Errorf("%d chunks are left, want the foreign one alone", len(left))
	}
	mcr := &storagev1alpha1.ManifestCaptureRequest{}
	if err := cl.Get(ctx, req.NamespacedName, mcr); err != nil {
		t.Fatal(err)
	}
	if !r.isTerminal(mcr) || mcr.Status.CheckpointName == "" {
		t.Errorf("status = %+v, want a failure that names the checkpoint", mcr.Status)
	}
}

// Earlier versions ended a failed request without the name of its checkpoint.
func TestFailedRequestOfAnEarlierVersionGetsItsCheckpointName(t *testing.T) {
	ctx := context.Background()
	r, cl, req := captureOfConfigMaps(t, 1_100_000, interceptor.Funcs{})
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	mcr := &storagev1alpha1.ManifestCaptureRequest{}
	if err := cl.Get(ctx, req.NamespacedName, mcr); err != nil {
		t.Fatal(err)
	}
	expired := ptr.To(metav1.NewTime(time.Now().Add(-24 * time.Hour).Truncate(time.Second)))
	name, completed := mcr.Status.CheckpointName, expired
	mcr.Status.CheckpointName, mcr.Status.CompletionTimestamp = "", expired
	if err := cl.Status().Update(ctx, mcr); err != nil {
		t.Fatal(err)
	}
	// After an upgrade the TTL scan can come first.
	r.scanAndDeleteExpiredMCRs(ctx, cl)
	for range 2 {
		if _, err := r.Reconcile(ctx, req); err != nil {
			t.Fatal(err)
		}
	}
	if err := cl.Get(ctx, req.NamespacedName, mcr); err != nil {
		t.Fatal(err)
	}
	if name == "" || mcr.Status.CheckpointName != name || !mcr.Status.CompletionTimestamp.Equal(completed) {
		t.Errorf("status = %+v, want checkpoint %q completed at %v", mcr.Status, name, completed)
	}
}

func TestFailureOfAnEarlierVersionTellsToRecreateTheSnapshot(t *testing.T) {
	for name, tc := range map[string]struct{ recorded, want string }{
		"short":       {"Failed to create chunks: Too long", "Failed to create chunks: Too long" + recreateHint},
		"no room":     {strings.Repeat("x", maxConditionMessage-1), strings.Repeat("x", maxConditionMessage-1)},
		"exactly fit": {strings.Repeat("x", maxConditionMessage-len(recreateHint)), strings.Repeat("x", maxConditionMessage-len(recreateHint)) + recreateHint},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			r, cl, req := captureOfConfigMaps(t, 1_100_000, interceptor.Funcs{})
			if _, err := r.Reconcile(ctx, req); err != nil {
				t.Fatal(err)
			}
			mcr, checkpoint := &storagev1alpha1.ManifestCaptureRequest{}, &storagev1alpha1.ManifestCheckpoint{}
			if err := cl.Get(ctx, req.NamespacedName, mcr); err != nil {
				t.Fatal(err)
			}
			key := ctrlclient.ObjectKey{Name: mcr.Status.CheckpointName}
			if err := cl.Get(ctx, key, checkpoint); err != nil {
				t.Fatal(err)
			}
			if message := checkpoint.Status.Conditions[0].Message; strings.Contains(message, recreateHint) {
				t.Errorf("a failure of this version has the hint: %s", message)
			}
			checkpoint.Status.Conditions[0].Message = tc.recorded
			if err := cl.Status().Update(ctx, checkpoint); err != nil {
				t.Fatal(err)
			}
			want := checkpoint.Status.Conditions[0]
			want.Message = tc.want

			// The snapshot may find the checkpoint only when the hint is there.
			mcr.Status.CheckpointName = ""
			if err := cl.Status().Update(ctx, mcr); err != nil {
				t.Fatal(err)
			}
			result, err := r.Reconcile(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			if err := cl.Get(ctx, req.NamespacedName, mcr); err != nil {
				t.Fatal(err)
			}
			if hinted := tc.want != tc.recorded; hinted != (result.RequeueAfter > 0) || hinted != (mcr.Status.CheckpointName == "") {
				t.Fatalf("result = %+v, checkpoint name = %q", result, mcr.Status.CheckpointName)
			}

			// The second pass is a repeat after the name of the checkpoint was not saved, the third an ordinary one.
			for pass := range 3 {
				if pass < 2 {
					mcr.Status.CheckpointName = ""
					if err := cl.Status().Update(ctx, mcr); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := r.Reconcile(ctx, req); err != nil {
					t.Fatal(err)
				}
				if err := cl.Get(ctx, key, checkpoint); err != nil {
					t.Fatal(err)
				}
				if got := checkpoint.Status.Conditions; len(got) != 1 || got[0] != want {
					t.Fatalf("pass %d: conditions differ from the recorded failure with the hint: %.200v", pass, got)
				}
				if err := cl.Get(ctx, req.NamespacedName, mcr); err != nil {
					t.Fatal(err)
				}
				if mcr.Status.CheckpointName != key.Name {
					t.Fatalf("pass %d: checkpoint name = %q, want %q", pass, mcr.Status.CheckpointName, key.Name)
				}
			}
		})
	}
}

// The request is changed between the read and the deletion.
func TestTTLScanDoesNotDeleteAChangedRequest(t *testing.T) {
	ctx := context.Background()
	mcr := &storagev1alpha1.ManifestCaptureRequest{ObjectMeta: metav1.ObjectMeta{Name: "mcr", Namespace: "app", UID: "mcr-uid"}}
	mcr.Status.CompletionTimestamp = ptr.To(metav1.NewTime(time.Now().Add(-24 * time.Hour)))
	mcr.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionFalse, Reason: "Failed", LastTransitionTime: metav1.Now()}}
	var used *metav1.Preconditions
	r, cl := chunkLimitController(t, config.DefaultMaxChunkSizeBytes, interceptor.Funcs{
		Delete: func(_ context.Context, _ ctrlclient.WithWatch, _ ctrlclient.Object, opts ...ctrlclient.DeleteOption) error {
			used = (&ctrlclient.DeleteOptions{}).ApplyOptions(opts).Preconditions
			return nil
		},
	}, mcr)
	if err := cl.Get(ctx, ctrlclient.ObjectKeyFromObject(mcr), mcr); err != nil {
		t.Fatal(err)
	}
	r.scanAndDeleteExpiredMCRs(ctx, cl)
	if used == nil || used.ResourceVersion == nil || *used.ResourceVersion != mcr.ResourceVersion || used.UID == nil || *used.UID != mcr.UID {
		t.Errorf("preconditions = %+v, want the version that was read", used)
	}
}

// Two of the objects fit at the best compression level only. Everything else must be stored as before, or a capture
// that an earlier version has started could not be continued.
func TestInterruptedCaptureWithLargeObjectsIsContinued(t *testing.T) {
	ctx := context.Background()
	creations := 0
	r, cl, req := captureOfConfigMaps(t, 900_000, interceptor.Funcs{
		Create: func(ctx context.Context, c ctrlclient.WithWatch, obj ctrlclient.Object, opts ...ctrlclient.CreateOption) error {
			if _, ok := obj.(*storagev1alpha1.ManifestCheckpointContentChunk); ok {
				if creations++; creations == 3 {
					return errors.New("apiserver blip")
				}
				obj.SetUID(types.UID(fmt.Sprintf("chunk-%d", creations)))
			}
			return c.Create(ctx, obj, opts...)
		},
	})
	if _, err := r.Reconcile(ctx, req); err == nil {
		t.Fatal("the capture is not interrupted")
	}
	before := map[int]storagev1alpha1.ManifestCheckpointContentChunk{}
	for _, chunk := range storedChunks(t, cl) {
		before[chunk.Spec.Index] = chunk
	}
	if len(before) != 2 {
		t.Fatalf("%d chunks, want 2", len(before))
	}

	restarted, err := NewManifestCheckpointController(cl, cl, r.Scheme, logger.NewNop(), r.Config)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := restarted.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	mcr := &storagev1alpha1.ManifestCaptureRequest{}
	if err := cl.Get(ctx, req.NamespacedName, mcr); err != nil {
		t.Fatal(err)
	}
	checkpoint := &storagev1alpha1.ManifestCheckpoint{}
	if err := cl.Get(ctx, ctrlclient.ObjectKey{Name: mcr.Status.CheckpointName}, checkpoint); err != nil {
		t.Fatal(err)
	}
	if !meta.IsStatusConditionTrue(checkpoint.Status.Conditions, "Ready") || len(checkpoint.Status.Chunks) != 4 {
		t.Fatalf("checkpoint status = %+v, want four chunks and Ready", checkpoint.Status)
	}
	for i, info := range checkpoint.Status.Chunks {
		chunk := &storagev1alpha1.ManifestCheckpointContentChunk{}
		if err := cl.Get(ctx, ctrlclient.ObjectKey{Name: info.Name}, chunk); err != nil {
			t.Fatal(err)
		}
		if old, ok := before[i]; ok && (chunk.Name != old.Name || chunk.UID != old.UID || chunk.Spec.Checksum != old.Spec.Checksum) {
			t.Errorf("chunk %d has been replaced: %s %s, was %s %s", i, chunk.Name, chunk.UID, old.Name, old.UID)
		}
		if chunk.Spec.Checksum != info.Checksum || len(chunk.Spec.Data) > manifestchunk.MaxDataLength {
			t.Errorf("chunk %d: checksum %s, want %s; %d characters", i, chunk.Spec.Checksum, info.Checksum, len(chunk.Spec.Data))
		}
		stored, err := base64.StdEncoding.DecodeString(chunk.Spec.Data)
		if err != nil {
			t.Fatal(err)
		}
		reader, err := gzip.NewReader(bytes.NewReader(stored))
		if err != nil {
			t.Fatal(err)
		}
		manifests, err := io.ReadAll(reader)
		if err != nil {
			t.Fatal(err)
		}
		var objects []corev1.ConfigMap
		if err := json.Unmarshal(manifests, &objects); err != nil {
			t.Fatal(err)
		}
		size := 900_000
		small := i == 0 || i == 3
		if small {
			size = 1000
		}
		if len(objects) != 1 || objects[0].Data["blob"] != incompressible(size) {
			t.Errorf("chunk %d does not hold its object unchanged", i)
		}
		// What every earlier version writes.
		var plain bytes.Buffer
		w := gzip.NewWriter(&plain)
		if _, err := w.Write(manifests); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		if same := bytes.Equal(stored, plain.Bytes()); same != small {
			t.Errorf("chunk %d stored at the default level: %v", i, same)
		}
	}
}
