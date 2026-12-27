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

package snapshotcontent

import (
	"context"
	"errors"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	storagev1alpha1 "github.com/deckhouse/state-snapshotter/api/storage/v1alpha1"
	ssv1alpha1 "github.com/deckhouse/state-snapshotter/api/v1alpha1"
	"github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/pkg/snapshot"
)

// An earlier version has deleted a failed request by TTL, and nothing creates it again.
func TestSnapshotWithoutItsCaptureRequestFails(t *testing.T) {
	ctx := context.Background()
	request := &ssv1alpha1.ManifestCaptureRequest{ObjectMeta: metav1.ObjectMeta{Namespace: projTestNS, Name: projTestMCRName}}
	blip := errors.New("apiserver blip")
	volume := schema.GroupVersionKind{Group: "snapshot.storage.k8s.io", Version: "v1", Kind: "VolumeSnapshot"}
	other := schema.GroupVersionKind{Group: "demo.example.com", Version: "v1", Kind: "DiskSnapshot"}
	ofKind := func(gvk schema.GroupVersionKind) *unstructured.Unstructured {
		o := captureOwnerWithMCR(projTestMCRName)
		o.SetGroupVersionKind(gvk)
		return o
	}
	for name, tc := range map[string]struct {
		owner      func() *unstructured.Unstructured
		live       []client.Object
		published  string
		readErr    error
		wantReason string
	}{
		"deleted": {wantReason: snapshot.ReasonManifestCheckpointFailed},
		"not requested yet": {
			owner:      func() *unstructured.Unstructured { return captureOwnerWithMCR("") },
			wantReason: snapshot.ReasonManifestCapturePending,
		},
		"deleted, a snapshot of a volume": {
			owner:      func() *unstructured.Unstructured { return ofKind(volume) },
			wantReason: snapshot.ReasonManifestCheckpointFailed,
		},
		"another kind, its controller may create the request again": {
			owner:      func() *unstructured.Unstructured { return ofKind(other) },
			wantReason: snapshot.ReasonManifestCapturePending,
		},
		"the snapshot is being deleted": {
			owner: func() *unstructured.Unstructured {
				o := captureOwnerWithMCR(projTestMCRName)
				o.SetDeletionTimestamp(ptr.To(metav1.Now()))
				return o
			},
			wantReason: snapshot.ReasonManifestCapturePending,
		},
		"only the cache does not have it": {live: []client.Object{request}, wantReason: snapshot.ReasonManifestCapturePending},
		"deleted after the handover":      {published: projTestMCPName, wantReason: snapshot.ReasonManifestCapturePending},
		"the API server does not answer":  {readErr: blip},
	} {
		t.Run(name, func(t *testing.T) {
			scheme := aggScheme(t)
			stale := commonContentWithStatus("content", "")
			cached := fake.NewClientBuilder().WithScheme(scheme).WithObjects(stale).WithStatusSubresource(stale).Build()
			actual := &storagev1alpha1.SnapshotContent{ObjectMeta: metav1.ObjectMeta{Name: "content"}}
			actual.Status.ManifestCheckpointName = tc.published
			live := fake.NewClientBuilder().WithScheme(scheme).WithObjects(append(tc.live, actual)...).WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if tc.readErr != nil {
						return tc.readErr
					}
					return c.Get(ctx, key, obj, opts...)
				},
			}).Build()
			r := &SnapshotContentController{Client: cached, APIReader: live, GVKRegistry: snapshot.NewGVKRegistry()}
			r.MarkDomainCaptureKind(storagev1alpha1.SchemeGroupVersion.WithKind("Snapshot"))
			r.MarkDomainCaptureKind(volume)
			r.MarkDomainCaptureKind(other)
			owner := captureOwnerWithMCR(projTestMCRName)
			if tc.owner != nil {
				owner = tc.owner()
			}
			_, err := r.reconcileCommonSnapshotContentStatus(ctx, stale, false, "", "", "", owner)
			if !errors.Is(err, tc.readErr) {
				t.Fatalf("error = %v, want %v", err, tc.readErr)
			}
			if tc.readErr != nil {
				return
			}
			ready := contentReadyCondition(ctx, t, cached, "content")
			if ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != tc.wantReason {
				t.Fatalf("Ready = %+v, want %s", ready, tc.wantReason)
			}
			if failed := tc.wantReason == snapshot.ReasonManifestCheckpointFailed; failed &&
				(!strings.Contains(ready.Message, projTestMCRName) || !strings.Contains(ready.Message, "create a new one")) {
				t.Errorf("message = %q, want the request and what to do", ready.Message)
			}
		})
	}
}
