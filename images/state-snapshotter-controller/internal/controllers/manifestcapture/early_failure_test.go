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
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	storagev1alpha1 "github.com/deckhouse/state-snapshotter/api/v1alpha1"
	deckhousev1alpha1 "github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/internal/deckhouseio/v1alpha1"
	"github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/pkg/namespacemanifest"
)

func checkpoints(t *testing.T, cl ctrlclient.Client) []storagev1alpha1.ManifestCheckpoint {
	t.Helper()
	list := &storagev1alpha1.ManifestCheckpointList{}
	if err := cl.List(context.Background(), list); err != nil {
		t.Fatal(err)
	}
	return list.Items
}

func TestObjectDeletedBeforeTheCheckpointFailsTheCapture(t *testing.T) {
	ctx := context.Background()
	r, cl, req := captureOfConfigMaps(t, 1000, interceptor.Funcs{})
	deleteTarget(t, cl, "d-small")
	if result, err := r.Reconcile(ctx, req); err != nil || !result.IsZero() {
		t.Fatalf("Reconcile() = %+v, %v; want no retry", result, err)
	}
	checkFailedCapture(t, cl, req, "d-small")

	mcr, checkpoint := captureState(t, cl, req)
	keeper := &deckhousev1alpha1.ObjectKeeper{}
	if err := cl.Get(ctx, ctrlclient.ObjectKey{Name: namespacemanifest.ManifestCaptureRequestObjectKeeperName(mcr.UID)}, keeper); err != nil {
		t.Fatal(err)
	}
	if owner := metav1.GetControllerOf(checkpoint); owner == nil || owner.Kind != "ObjectKeeper" || owner.Name != keeper.Name {
		t.Errorf("the checkpoint is owned by %+v, want ObjectKeeper %s", owner, keeper.Name)
	}
	if follow := keeper.Spec.FollowObjectRef; follow == nil || follow.UID != string(mcr.UID) {
		t.Errorf("the ObjectKeeper follows %+v, want the request", follow)
	}
	if reqs := mapManifestCheckpointToMCR(ctx, checkpoint); len(reqs) != 1 || reqs[0] != req {
		t.Errorf("a change of the checkpoint wakes %v, want %v", reqs, req)
	}

	// The object is back, and the TTL of the request has passed: the outcome stays.
	if err := cl.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "d-small", Namespace: "app"}}); err != nil {
		t.Fatal(err)
	}
	r.Config.DefaultTTL = time.Nanosecond
	r.scanAndDeleteExpiredMCRs(ctx, cl)
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	again, checkpointAgain := captureState(t, cl, req)
	if again.ResourceVersion != mcr.ResourceVersion || checkpointAgain.ResourceVersion != checkpoint.ResourceVersion {
		t.Error("a repeated reconcile has changed the recorded failure")
	}
}

// Each write of the failure is lost once, or stored without an answer, as when the controller stops right after it.
func TestEarlyFailureIsRecordedDespiteLostWrites(t *testing.T) {
	ctx := context.Background()
	for name, stored := range map[string]bool{"lost": false, "stored": true} {
		t.Run(name, func(t *testing.T) {
			hit := map[string]bool{}
			once := func(step string, write func() error) error {
				if hit[step] {
					return write()
				}
				hit[step] = true
				if stored {
					if err := write(); err != nil {
						return err
					}
				}
				return apierrors.NewForbidden(schema.GroupResource{Resource: step}, "", errors.New("no role yet"))
			}
			r, cl, req := captureOfConfigMaps(t, 1000, interceptor.Funcs{
				Create: func(ctx context.Context, c ctrlclient.WithWatch, obj ctrlclient.Object, opts ...ctrlclient.CreateOption) error {
					write := func() error { return c.Create(ctx, obj, opts...) }
					switch obj.(type) {
					case *deckhousev1alpha1.ObjectKeeper:
						return once("keeper", write)
					case *storagev1alpha1.ManifestCheckpoint:
						return once("checkpoint", write)
					}
					return write()
				},
				SubResourceUpdate: func(ctx context.Context, c ctrlclient.Client, sub string, obj ctrlclient.Object, opts ...ctrlclient.SubResourceUpdateOption) error {
					write := func() error { return c.SubResource(sub).Update(ctx, obj, opts...) }
					if _, ok := obj.(*storagev1alpha1.ManifestCheckpoint); ok {
						return once("checkpoint status", write)
					}
					return write()
				},
				SubResourcePatch: func(ctx context.Context, c ctrlclient.Client, sub string, obj ctrlclient.Object, patch ctrlclient.Patch, opts ...ctrlclient.SubResourcePatchOption) error {
					return once("request status", func() error { return c.SubResource(sub).Patch(ctx, obj, patch, opts...) })
				},
			})
			deleteTarget(t, cl, "a-small")
			for attempt := range 4 {
				if _, err := r.Reconcile(ctx, req); err == nil {
					t.Fatalf("attempt %d: the lost write is not retried", attempt)
				}
				mcr := &storagev1alpha1.ManifestCaptureRequest{}
				if err := cl.Get(ctx, req.NamespacedName, mcr); err != nil {
					t.Fatal(err)
				}
				if r.isTerminal(mcr) && mcr.Status.CheckpointName == "" {
					t.Fatalf("attempt %d: the request has ended without a checkpoint: %+v", attempt, mcr.Status)
				}
			}
			if _, err := r.Reconcile(ctx, req); err != nil {
				t.Fatal(err)
			}
			checkFailedCapture(t, cl, req, "a-small")
			if len(hit) != 4 || len(checkpoints(t, cl)) != 1 {
				t.Errorf("lost writes %v, %d checkpoints; want four and one", hit, len(checkpoints(t, cl)))
			}
		})
	}
}

func TestTemporaryErrorsBeforeTheCheckpointAreRetried(t *testing.T) {
	ctx := context.Background()
	configMaps := schema.GroupResource{Resource: "configmaps"}
	for name, temporary := range map[string]error{
		"timeout":             apierrors.NewTimeoutError("slow", 1),
		"internal error":      apierrors.NewInternalError(errors.New("etcd")),
		"too many requests":   apierrors.NewTooManyRequests("later", 1),
		"forbidden":           apierrors.NewForbidden(configMaps, "a-small", errors.New("no role yet")),
		"resource not served": apierrors.NewGenericServerResponse(404, "GET", configMaps, "a-small", "404 page not found", 0, true),
	} {
		t.Run(name, func(t *testing.T) {
			failing := true
			r, cl, req := captureOfConfigMaps(t, 1000, interceptor.Funcs{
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
			if left := len(checkpoints(t, cl)); left != 0 {
				t.Fatalf("a temporary error has created %d checkpoints", left)
			}
			failing = false
			if _, err := r.Reconcile(ctx, req); err != nil {
				t.Fatal(err)
			}
			if _, checkpoint := captureState(t, cl, req); !manifestCheckpointReady(checkpoint) {
				t.Errorf("checkpoint = %+v, want a complete one", checkpoint.Status)
			}
		})
	}
}

// Another replica has read the object before it was deleted, and completes the checkpoint first.
func TestEarlyFailureDoesNotOverwriteACompleteCheckpoint(t *testing.T) {
	ctx := context.Background()
	r, cl, req := captureOfConfigMaps(t, 1000, interceptor.Funcs{
		Create: func(ctx context.Context, c ctrlclient.WithWatch, obj ctrlclient.Object, opts ...ctrlclient.CreateOption) error {
			if checkpoint, ok := obj.(*storagev1alpha1.ManifestCheckpoint); ok {
				other := checkpoint.DeepCopy()
				if err := c.Create(ctx, other); err != nil {
					return err
				}
				other.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Completed", LastTransitionTime: metav1.Now()}}
				if err := c.Status().Update(ctx, other); err != nil {
					return err
				}
			}
			return c.Create(ctx, obj, opts...)
		},
	})
	deleteTarget(t, cl, "a-small")
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	mcr, checkpoint := captureState(t, cl, req)
	if r.isTerminal(mcr) || mcr.Status.CheckpointName != checkpoint.Name || !manifestCheckpointReady(checkpoint) {
		t.Errorf("request %+v, checkpoint %+v; want what the other replica has left", mcr.Status, checkpoint.Status)
	}
}

// Another replica has recorded a failure, and this one still holds the object it has read before.
func TestCompleteCollectionDoesNotReviveAFailedCheckpoint(t *testing.T) {
	ctx := context.Background()
	r, cl, req := captureOfConfigMaps(t, 1000, interceptor.Funcs{
		Create: func(ctx context.Context, c ctrlclient.WithWatch, obj ctrlclient.Object, opts ...ctrlclient.CreateOption) error {
			if checkpoint, ok := obj.(*storagev1alpha1.ManifestCheckpoint); ok {
				other := checkpoint.DeepCopy()
				if err := c.Create(ctx, other); err != nil {
					return err
				}
				other.Status.Conditions = []metav1.Condition{{
					Type: "Ready", Status: metav1.ConditionFalse, Reason: "Failed", Message: "a-small not found" + recreateHint, LastTransitionTime: metav1.Now(),
				}}
				if err := c.Status().Update(ctx, other); err != nil {
					return err
				}
			}
			return c.Create(ctx, obj, opts...)
		},
	})
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	checkFailedCapture(t, cl, req, "a-small")
}

// An earlier version has ended the request before the checkpoint was created.
func TestFailedRequestWithoutACheckpointGetsOne(t *testing.T) {
	ctx := context.Background()
	end := func(t *testing.T, cl ctrlclient.Client, req ctrlclient.ObjectKey, owned bool) {
		t.Helper()
		mcr := &storagev1alpha1.ManifestCaptureRequest{}
		if err := cl.Get(ctx, req, mcr); err != nil {
			t.Fatal(err)
		}
		if !owned {
			mcr.OwnerReferences = nil
			if err := cl.Update(ctx, mcr); err != nil {
				t.Fatal(err)
			}
		}
		completed := metav1.NewTime(time.Now().Add(-24 * time.Hour).Truncate(time.Second))
		mcr.Status.CompletionTimestamp = ptr.To(completed)
		mcr.Status.Conditions = []metav1.Condition{{
			Type: "Ready", Status: metav1.ConditionFalse, Reason: "Failed", LastTransitionTime: completed,
			Message: `Failed to collect objects: failed to get ConfigMap app/a-small: configmaps "a-small" not found`,
		}}
		if err := cl.Status().Update(ctx, mcr); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("of a snapshot", func(t *testing.T) {
		r, cl, req := captureOfConfigMaps(t, 1000, interceptor.Funcs{})
		end(t, cl, req.NamespacedName, true)
		// After the upgrade the TTL scan can come first.
		r.scanAndDeleteExpiredMCRs(ctx, cl)
		result, err := r.Reconcile(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		if mcr, _ := captureState(t, cl, req); result.RequeueAfter == 0 || mcr.Status.CheckpointName != "" {
			t.Fatalf("result %+v, checkpoint name %q; the snapshot may find the checkpoint only after the failure", result, mcr.Status.CheckpointName)
		}
		if _, err := r.Reconcile(ctx, req); err != nil {
			t.Fatal(err)
		}
		r.scanAndDeleteExpiredMCRs(ctx, cl)
		checkFailedCapture(t, cl, req, "a-small")
	})
	t.Run("without an owner", func(t *testing.T) {
		r, cl, req := captureOfConfigMaps(t, 1000, interceptor.Funcs{})
		end(t, cl, req.NamespacedName, false)
		if result, err := r.Reconcile(ctx, req); err != nil || !result.IsZero() || len(checkpoints(t, cl)) != 0 {
			t.Fatalf("Reconcile() = %+v, %v, %d checkpoints; want nothing to be done", result, err, len(checkpoints(t, cl)))
		}
		r.scanAndDeleteExpiredMCRs(ctx, cl)
		if err := cl.Get(ctx, req.NamespacedName, &storagev1alpha1.ManifestCaptureRequest{}); !apierrors.IsNotFound(err) {
			t.Errorf("the expired request is still there: %v", err)
		}
	})
}
