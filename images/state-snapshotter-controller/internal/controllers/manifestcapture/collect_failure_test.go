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
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	controllerruntime "sigs.k8s.io/controller-runtime"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	storagev1alpha1 "github.com/deckhouse/state-snapshotter/api/v1alpha1"
	"github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/pkg/namespacemanifest"
)

// interruptedCapture returns a capture of four ConfigMaps that has stored the first two and was interrupted. Every
// object has a chunk of its own. The functions in funcs work only after that; Create is not available.
func interruptedCapture(t *testing.T, funcs interceptor.Funcs) (*ManifestCheckpointController, ctrlclient.Client, controllerruntime.Request) {
	t.Helper()
	ctx := context.Background()
	creations, interrupted := 0, false
	r, cl, req := captureOfConfigMaps(t, 1000, interceptor.Funcs{
		Create: func(ctx context.Context, c ctrlclient.WithWatch, obj ctrlclient.Object, opts ...ctrlclient.CreateOption) error {
			if _, ok := obj.(*storagev1alpha1.ManifestCheckpointContentChunk); ok {
				if creations++; creations == 3 {
					return errors.New("apiserver blip")
				}
			}
			return c.Create(ctx, obj, opts...)
		},
		Get: func(ctx context.Context, c ctrlclient.WithWatch, key ctrlclient.ObjectKey, obj ctrlclient.Object, opts ...ctrlclient.GetOption) error {
			if interrupted && funcs.Get != nil {
				return funcs.Get(ctx, c, key, obj, opts...)
			}
			return c.Get(ctx, key, obj, opts...)
		},
		SubResourceUpdate: func(ctx context.Context, c ctrlclient.Client, sub string, obj ctrlclient.Object, opts ...ctrlclient.SubResourceUpdateOption) error {
			if interrupted && funcs.SubResourceUpdate != nil {
				return funcs.SubResourceUpdate(ctx, c, sub, obj, opts...)
			}
			return c.SubResource(sub).Update(ctx, obj, opts...)
		},
		SubResourcePatch: func(ctx context.Context, c ctrlclient.Client, sub string, obj ctrlclient.Object, patch ctrlclient.Patch, opts ...ctrlclient.SubResourcePatchOption) error {
			if interrupted && funcs.SubResourcePatch != nil {
				return funcs.SubResourcePatch(ctx, c, sub, obj, patch, opts...)
			}
			return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
		},
	})
	r.Config.MaxChunkSizeBytes = 1
	if _, err := r.Reconcile(ctx, req); err == nil || len(storedChunks(t, cl)) != 2 {
		t.Fatalf("error %v, %d chunks; want an interrupted capture with two", err, len(storedChunks(t, cl)))
	}
	interrupted = true
	return r, cl, req
}

func deleteTarget(t *testing.T, cl ctrlclient.Client, name string) {
	t.Helper()
	if err := cl.Delete(context.Background(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "app"}}); err != nil {
		t.Fatal(err)
	}
}

// captureState returns the request and the checkpoint that belongs to it.
func captureState(t *testing.T, cl ctrlclient.Client, req controllerruntime.Request) (*storagev1alpha1.ManifestCaptureRequest, *storagev1alpha1.ManifestCheckpoint) {
	t.Helper()
	mcr, checkpoint := &storagev1alpha1.ManifestCaptureRequest{}, &storagev1alpha1.ManifestCheckpoint{}
	if err := cl.Get(context.Background(), req.NamespacedName, mcr); err != nil {
		t.Fatal(err)
	}
	if err := cl.Get(context.Background(), ctrlclient.ObjectKey{Name: namespacemanifest.GenerateManifestCheckpointNameFromUID(mcr.UID)}, checkpoint); err != nil {
		t.Fatal(err)
	}
	return mcr, checkpoint
}

// checkFailedCapture checks everything the snapshot needs to report the failure, and that nothing else is left.
func checkFailedCapture(t *testing.T, cl ctrlclient.Client, req controllerruntime.Request, object string) {
	t.Helper()
	mcr, checkpoint := captureState(t, cl, req)
	if mcr.Status.CheckpointName != checkpoint.Name {
		t.Errorf("the request names checkpoint %q, want %q", mcr.Status.CheckpointName, checkpoint.Name)
	}
	for kind, conditions := range map[string][]metav1.Condition{"request": mcr.Status.Conditions, "checkpoint": checkpoint.Status.Conditions} {
		ready := meta.FindStatusCondition(conditions, "Ready")
		if ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != "Failed" ||
			!strings.Contains(ready.Message, object) || strings.Count(ready.Message, recreateHint) != 1 {
			t.Errorf("%s Ready = %+v, want a failure that names %s and tells what to do", kind, ready, object)
		}
	}
	if left := len(storedChunks(t, cl)); left != 0 {
		t.Errorf("the failed capture left %d chunks", left)
	}
}

func TestObjectDeletedAfterAnInterruptionFailsTheCheckpoint(t *testing.T) {
	ctx := context.Background()
	// The first one is already in a chunk, the other is not.
	for _, object := range []string{"a-small", "d-small"} {
		t.Run(object, func(t *testing.T) {
			r, cl, req := interruptedCapture(t, interceptor.Funcs{})
			deleteTarget(t, cl, object)
			if result, err := r.Reconcile(ctx, req); err != nil || !result.IsZero() {
				t.Fatalf("Reconcile() = %+v, %v; want no retry", result, err)
			}
			checkFailedCapture(t, cl, req, object)

			mcr, checkpoint := captureState(t, cl, req)
			if _, err := r.Reconcile(ctx, req); err != nil {
				t.Fatal(err)
			}
			again, checkpointAgain := captureState(t, cl, req)
			if again.ResourceVersion != mcr.ResourceVersion || checkpointAgain.ResourceVersion != checkpoint.ResourceVersion {
				t.Error("a repeated reconcile has changed the recorded failure")
			}
		})
	}
}

// Every write of the failure is lost once.
func TestFailedCollectionIsRecordedDespiteLostWrites(t *testing.T) {
	ctx := context.Background()
	checkpointLost, requestLost := false, false
	r, cl, req := interruptedCapture(t, interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c ctrlclient.Client, sub string, obj ctrlclient.Object, opts ...ctrlclient.SubResourceUpdateOption) error {
			if _, ok := obj.(*storagev1alpha1.ManifestCheckpoint); ok && !checkpointLost {
				checkpointLost = true
				return errors.New("apiserver blip")
			}
			return c.SubResource(sub).Update(ctx, obj, opts...)
		},
		SubResourcePatch: func(ctx context.Context, c ctrlclient.Client, sub string, obj ctrlclient.Object, patch ctrlclient.Patch, opts ...ctrlclient.SubResourcePatchOption) error {
			if _, ok := obj.(*storagev1alpha1.ManifestCaptureRequest); ok && !requestLost {
				requestLost = true
				return errors.New("apiserver blip")
			}
			return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
		},
	})
	deleteTarget(t, cl, "a-small")
	for attempt := range 2 {
		if _, err := r.Reconcile(ctx, req); err == nil {
			t.Fatalf("attempt %d: the lost write is not retried", attempt)
		}
		if mcr, _ := captureState(t, cl, req); r.isTerminal(mcr) {
			t.Fatalf("attempt %d: the request has ended before the failure is recorded: %+v", attempt, mcr.Status)
		}
	}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	checkFailedCapture(t, cl, req, "a-small")
}

func TestTemporaryErrorsDoNotFailAnInterruptedCapture(t *testing.T) {
	ctx := context.Background()
	configMaps := schema.GroupResource{Resource: "configmaps"}
	for name, temporary := range map[string]error{
		"timeout":           apierrors.NewTimeoutError("slow", 1),
		"server timeout":    apierrors.NewServerTimeout(configMaps, "get", 1),
		"internal error":    apierrors.NewInternalError(errors.New("etcd")),
		"unavailable":       apierrors.NewServiceUnavailable("restart"),
		"too many requests": apierrors.NewTooManyRequests("later", 1),
		"forbidden":         apierrors.NewForbidden(configMaps, "a-small", errors.New("no role yet")),
		"unauthorized":      apierrors.NewUnauthorized("token"),
		// The resource is not served for a while: as client-go reports a plain answer, and as a status without the object.
		"resource not served": apierrors.NewGenericServerResponse(404, "GET", configMaps, "a-small", "404 page not found", 0, true),
		"resource not found": &apierrors.StatusError{ErrStatus: metav1.Status{
			Status: metav1.StatusFailure, Code: 404, Reason: metav1.StatusReasonNotFound, Message: "the server could not find the requested resource",
		}},
		"deadline":   context.DeadlineExceeded,
		"connection": errors.New("connection refused"),
	} {
		t.Run(name, func(t *testing.T) {
			failing := true
			r, cl, req := interruptedCapture(t, interceptor.Funcs{
				Get: func(ctx context.Context, c ctrlclient.WithWatch, key ctrlclient.ObjectKey, obj ctrlclient.Object, opts ...ctrlclient.GetOption) error {
					if _, ok := obj.(*unstructured.Unstructured); ok && failing {
						return temporary
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})
			if _, err := r.Reconcile(ctx, req); !errors.Is(err, temporary) {
				t.Fatalf("Reconcile() error = %v, want a retry after %v", err, temporary)
			}
			mcr, checkpoint := captureState(t, cl, req)
			if r.isTerminal(mcr) || manifestCheckpointDoneOrFailed(checkpoint) || len(storedChunks(t, cl)) != 2 {
				t.Fatalf("request %+v, checkpoint %+v, %d chunks; want the capture untouched", mcr.Status, checkpoint.Status, len(storedChunks(t, cl)))
			}
			failing = false
			if _, err := r.Reconcile(ctx, req); err != nil {
				t.Fatal(err)
			}
			if _, checkpoint := captureState(t, cl, req); !manifestCheckpointReady(checkpoint) || len(checkpoint.Status.Chunks) != 4 {
				t.Errorf("checkpoint = %+v, want a complete one", checkpoint.Status)
			}
		})
	}
}

// All the chunks are stored and the checkpoint is complete, but the request does not name it yet.
func TestObjectDeletedAfterACompleteCaptureDoesNotFailIt(t *testing.T) {
	ctx := context.Background()
	r, cl, req := interruptedCapture(t, interceptor.Funcs{})
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	mcr, _ := captureState(t, cl, req)
	mcr.Status.CheckpointName = ""
	if err := cl.Status().Update(ctx, mcr); err != nil {
		t.Fatal(err)
	}
	deleteTarget(t, cl, "a-small")
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	mcr, checkpoint := captureState(t, cl, req)
	if r.isTerminal(mcr) || mcr.Status.CheckpointName != checkpoint.Name || !manifestCheckpointReady(checkpoint) || len(storedChunks(t, cl)) != 4 {
		t.Errorf("request %+v, checkpoint %+v, %d chunks; want the complete capture", mcr.Status, checkpoint.Status, len(storedChunks(t, cl)))
	}
}

// Another replica completes the checkpoint after this one has read it.
func TestFailedCollectionDoesNotOverwriteACompleteCheckpoint(t *testing.T) {
	ctx := context.Background()
	raced := false
	r, cl, req := interruptedCapture(t, interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c ctrlclient.Client, sub string, obj ctrlclient.Object, opts ...ctrlclient.SubResourceUpdateOption) error {
			if _, ok := obj.(*storagev1alpha1.ManifestCheckpoint); ok && !raced {
				raced = true
				other := &storagev1alpha1.ManifestCheckpoint{}
				if err := c.Get(ctx, ctrlclient.ObjectKeyFromObject(obj), other); err != nil {
					return err
				}
				other.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Completed", LastTransitionTime: metav1.Now()}}
				if err := c.SubResource(sub).Update(ctx, other); err != nil {
					return err
				}
			}
			return c.SubResource(sub).Update(ctx, obj, opts...)
		},
	})
	deleteTarget(t, cl, "a-small")
	if _, err := r.Reconcile(ctx, req); !apierrors.IsConflict(err) {
		t.Fatalf("Reconcile() error = %v, want a conflict", err)
	}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	mcr, checkpoint := captureState(t, cl, req)
	if r.isTerminal(mcr) || mcr.Status.CheckpointName != checkpoint.Name || !manifestCheckpointReady(checkpoint) || len(storedChunks(t, cl)) != 2 {
		t.Errorf("request %+v, checkpoint %+v, %d chunks; want what the other replica has left", mcr.Status, checkpoint.Status, len(storedChunks(t, cl)))
	}
}

// An earlier version has ended the request, for example after a downgrade, and left its checkpoint unfinished.
func TestUnfinishedCheckpointOfAFailedRequestIsFailed(t *testing.T) {
	ctx := context.Background()
	r, cl, req := interruptedCapture(t, interceptor.Funcs{})
	deleteTarget(t, cl, "a-small")
	mcr, _ := captureState(t, cl, req)
	completed := metav1.NewTime(time.Now().Add(-24 * time.Hour).Truncate(time.Second))
	mcr.Status.CompletionTimestamp = ptr.To(completed)
	mcr.Status.Conditions = []metav1.Condition{{
		Type: "Ready", Status: metav1.ConditionFalse, Reason: "Failed", LastTransitionTime: completed,
		Message: `Failed to collect objects: failed to get ConfigMap app/a-small: configmaps "a-small" not found`,
	}}
	if err := cl.Status().Update(ctx, mcr); err != nil {
		t.Fatal(err)
	}
	// After the upgrade the TTL scan can come first.
	r.scanAndDeleteExpiredMCRs(ctx, cl)
	result, err := r.Reconcile(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if mcr, _ := captureState(t, cl, req); result.RequeueAfter == 0 || mcr.Status.CheckpointName != "" {
		t.Fatalf("result %+v, checkpoint name %q; the snapshot may find the checkpoint only after the failure", result, mcr.Status.CheckpointName)
	}
	for range 2 {
		if _, err := r.Reconcile(ctx, req); err != nil {
			t.Fatal(err)
		}
	}
	checkFailedCapture(t, cl, req, "a-small")
	r.scanAndDeleteExpiredMCRs(ctx, cl)
	if mcr, _ := captureState(t, cl, req); !mcr.Status.CompletionTimestamp.Equal(&completed) {
		t.Errorf("completed at %v, want %v", mcr.Status.CompletionTimestamp, completed)
	}
}
