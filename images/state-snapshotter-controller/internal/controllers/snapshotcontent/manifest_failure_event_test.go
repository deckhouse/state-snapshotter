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
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	storagev1alpha1 "github.com/deckhouse/state-snapshotter/api/storage/v1alpha1"
	"github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/pkg/snapshot"
)

func TestFailedManifestCaptureIsReportedInAnEventOnce(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	if err := storagev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	owner := &unstructured.Unstructured{}
	owner.SetGroupVersionKind(storagev1alpha1.SchemeGroupVersion.WithKind("Snapshot"))
	owner.SetNamespace("app")
	owner.SetName("snap")
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(owner).WithStatusSubresource(owner).Build()
	rec := events.NewFakeRecorder(8)
	r := &SnapshotContentController{Client: cl, APIReader: cl, Recorder: rec}

	message := "Secret app/large is too large " + strings.Repeat("x", 2*maxEventNoteBytes)
	mirror := func(reason string) {
		t.Helper()
		if err := r.patchOwnerReadyFromContent(ctx, owner.DeepCopy(), metav1.ConditionFalse, reason, message); err != nil {
			t.Fatal(err)
		}
	}
	mirror(snapshot.ReasonManifestCapturePending)
	if got := drainEvents(rec); len(got) != 0 {
		t.Fatalf("events for a capture in progress: %q", got)
	}
	mirror(snapshot.ReasonManifestCheckpointFailed)
	mirror(snapshot.ReasonManifestCheckpointFailed)
	got := drainEvents(rec)
	if len(got) != 1 || !strings.HasPrefix(got[0], "Warning ManifestCheckpointFailed Secret app/large") {
		t.Fatalf("events = %.200q, want one Warning", got)
	}
	if length := len(strings.TrimPrefix(got[0], "Warning ManifestCheckpointFailed ")); length > maxEventNoteBytes {
		t.Errorf("the note has %d bytes, the API server accepts %d", length, maxEventNoteBytes)
	}
}
