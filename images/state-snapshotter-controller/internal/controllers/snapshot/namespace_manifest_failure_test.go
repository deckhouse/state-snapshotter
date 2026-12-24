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

package snapshot

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	storagev1alpha1 "github.com/deckhouse/state-snapshotter/api/storage/v1alpha1"
	snapshotpkg "github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/pkg/snapshot"
)

func TestReconcileNamespaceCaptureStopsAfterAFailedManifestLeg(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		reason, request string
		wantStop        bool
	}{
		{snapshotpkg.ReasonManifestCheckpointFailed, "request", true},
		{snapshotpkg.ReasonManifestCapturePending, "request", false},
		// The root plans its own request only after the children have captured their manifests.
		{snapshotpkg.ReasonChildrenFailed, "", true},
		{storagev1alpha1.ReasonChildSnapshotLost, "", true},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			reason, wantStop := tc.reason, tc.wantStop
			snap := &storagev1alpha1.Snapshot{ObjectMeta: metav1.ObjectMeta{Namespace: "app", Name: "root", UID: "root-uid"}}
			snap.Status.BoundSnapshotContentName = "content"
			snap.Status.CaptureState = &storagev1alpha1.CaptureStateStatus{
				CommonController: &storagev1alpha1.CommonControllerCaptureState{ManifestCaptured: ptr.To(false)},
				DomainSpecificController: &storagev1alpha1.DomainSpecificControllerCaptureState{
					Phase: storagev1alpha1.SnapshotCapturePhasePlanned, ManifestCaptureRequestName: tc.request,
				},
			}
			snap.Status.Conditions = []metav1.Condition{{
				Type: snapshotpkg.ConditionReady, Status: metav1.ConditionFalse, Reason: reason, Message: "why", LastTransitionTime: metav1.Now(),
			}}
			r, _ := newUnreadablePlanReconciler(t, snap, nil)
			if err := r.Client.Create(ctx, &storagev1alpha1.SnapshotContent{ObjectMeta: metav1.ObjectMeta{Name: "content"}}); err != nil {
				t.Fatal(err)
			}
			result, err := r.reconcileNamespaceCapture(ctx, snap, &corev1.Namespace{})
			if err != nil || (result == ctrl.Result{}) != wantStop {
				t.Fatalf("result %+v, error %v; want stop: %v", result, err, wantStop)
			}
			got := &storagev1alpha1.Snapshot{}
			if err := r.Client.Get(ctx, client.ObjectKeyFromObject(snap), got); err != nil {
				t.Fatal(err)
			}
			if phase := got.Status.CaptureState.DomainSpecificController.Phase; phase != storagev1alpha1.SnapshotCapturePhasePlanned {
				t.Errorf("phase = %q, the failure of the core leg must not be copied into it", phase)
			}
		})
	}
}
