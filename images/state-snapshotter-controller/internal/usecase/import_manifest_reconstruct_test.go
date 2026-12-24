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

package usecase

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/deckhouse/state-snapshotter/api/names"
	ssv1alpha1 "github.com/deckhouse/state-snapshotter/api/v1alpha1"
	"github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/pkg/namespacemanifest"
)

func newReconstructClient(t *testing.T) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := ssv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add scheme: %v", err)
	}
	return fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&ssv1alpha1.ManifestCheckpoint{}).
		Build()
}

func sampleManifests(t *testing.T) []byte {
	t.Helper()
	objs := []map[string]interface{}{
		{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]interface{}{"name": "a", "namespace": "ns1"}},
		{"apiVersion": "v1", "kind": "Secret", "metadata": map[string]interface{}{"name": "b", "namespace": "ns1"}},
	}
	raw, err := json.Marshal(objs)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return raw
}

func TestReconstructManifestCheckpoint_BuildsReadyCheckpoint(t *testing.T) {
	ctx := context.Background()
	cl := newReconstructClient(t)
	name := ReconstructedManifestCheckpointName(types.UID("import-uid"), "Snapshot--ns1--snap")
	ownerRefs := []metav1.OwnerReference{{APIVersion: "state-snapshotter.deckhouse.io/v1alpha1", Kind: "Snapshot", Name: "imp", UID: "import-uid"}}

	if err := ReconstructManifestCheckpoint(ctx, cl, name, ownerRefs, sampleManifests(t)); err != nil {
		t.Fatalf("reconstruct: %v", err)
	}

	cp := &ssv1alpha1.ManifestCheckpoint{}
	if err := cl.Get(ctx, types.NamespacedName{Name: name}, cp); err != nil {
		t.Fatalf("get checkpoint: %v", err)
	}
	if !meta.IsStatusConditionTrue(cp.Status.Conditions, ssv1alpha1.ManifestCheckpointConditionTypeReady) {
		t.Fatalf("checkpoint must be Ready, conditions=%v", cp.Status.Conditions)
	}
	if cp.Status.TotalObjects != 2 {
		t.Fatalf("expected 2 objects, got %d", cp.Status.TotalObjects)
	}
	if len(cp.Status.Chunks) == 0 {
		t.Fatal("expected at least one chunk in status")
	}
	if cp.OwnerReferences[0].Kind != "Snapshot" {
		t.Fatalf("expected Snapshot owner, got %v", cp.OwnerReferences)
	}
	if !strings.HasPrefix(name, namespacemanifest.CheckpointNamePrefix) {
		t.Fatalf("checkpoint name %q must use the capture prefix %q", name, namespacemanifest.CheckpointNamePrefix)
	}

	// Chunk names are recorded in status and read back from there (unified scheme keys them by the
	// checkpoint UID, not the name), so resolve chunk 0 via the recorded ChunkInfo rather than derivation.
	chunk := &ssv1alpha1.ManifestCheckpointContentChunk{}
	if err := cl.Get(ctx, types.NamespacedName{Name: cp.Status.Chunks[0].Name}, chunk); err != nil {
		t.Fatalf("get chunk 0: %v", err)
	}
	if chunk.Spec.CheckpointName != name {
		t.Fatalf("chunk must reference checkpoint %q, got %q", name, chunk.Spec.CheckpointName)
	}
	if chunk.OwnerReferences[0].Kind != "ManifestCheckpoint" {
		t.Fatalf("chunk must be owned by the checkpoint, got %v", chunk.OwnerReferences)
	}
}

func TestReconstructManifestCheckpoint_Idempotent(t *testing.T) {
	ctx := context.Background()
	cl := newReconstructClient(t)
	name := ReconstructedManifestCheckpointName(types.UID("import-uid"), "Snapshot--ns1--snap")
	raw := sampleManifests(t)

	if err := ReconstructManifestCheckpoint(ctx, cl, name, nil, raw); err != nil {
		t.Fatalf("first reconstruct: %v", err)
	}
	// A second call on an already-Ready checkpoint is a no-op and must not error.
	if err := ReconstructManifestCheckpoint(ctx, cl, name, nil, raw); err != nil {
		t.Fatalf("second reconstruct: %v", err)
	}
	cp := &ssv1alpha1.ManifestCheckpoint{}
	if err := cl.Get(ctx, types.NamespacedName{Name: name}, cp); err != nil {
		t.Fatalf("get checkpoint: %v", err)
	}
	if cp.Status.TotalObjects != 2 {
		t.Fatalf("expected 2 objects after idempotent re-run, got %d", cp.Status.TotalObjects)
	}
}

// TestReconstructManifestCheckpoint_ReadyCheckpointLeftUntouched pins the idempotency contract after the
// ObjectKeeper backstop removal: an already-Ready checkpoint's ownerRefs are never modified, even when
// ReconstructManifestCheckpoint is called again with a different ownerRef. Since bind-first the MCP is born
// owned by its SnapshotContent, so there is no anchoring/re-parent step to run on a repeat upload.
func TestReconstructManifestCheckpoint_ReadyCheckpointLeftUntouched(t *testing.T) {
	ctx := context.Background()
	cl := newReconstructClient(t)
	name := ReconstructedManifestCheckpointName(types.UID("import-uid"), "owned")
	controllerTrue := true
	contentRef := metav1.OwnerReference{APIVersion: "state-snapshotter.deckhouse.io/v1alpha1", Kind: "SnapshotContent", Name: "content", UID: "content-uid", Controller: &controllerTrue}
	if err := ReconstructManifestCheckpoint(ctx, cl, name, []metav1.OwnerReference{contentRef}, sampleManifests(t)); err != nil {
		t.Fatalf("seed reconstruct: %v", err)
	}

	// A repeat call passing a DIFFERENT owner must be a no-op on an already-Ready checkpoint.
	otherRef := metav1.OwnerReference{APIVersion: "state-snapshotter.deckhouse.io/v1alpha1", Kind: "SnapshotContent", Name: "other-content", UID: "other-uid", Controller: &controllerTrue}
	if err := ReconstructManifestCheckpoint(ctx, cl, name, []metav1.OwnerReference{otherRef}, sampleManifests(t)); err != nil {
		t.Fatalf("re-run: %v", err)
	}

	cp := &ssv1alpha1.ManifestCheckpoint{}
	if err := cl.Get(ctx, types.NamespacedName{Name: name}, cp); err != nil {
		t.Fatalf("get: %v", err)
	}
	if ctrlRef := metav1.GetControllerOf(cp); ctrlRef == nil || ctrlRef.Name != "content" {
		t.Fatalf("a Ready checkpoint must keep its original SnapshotContent owner, got %#v", cp.OwnerReferences)
	}
	for _, ref := range cp.OwnerReferences {
		if ref.Name == "other-content" {
			t.Fatalf("a Ready checkpoint must not gain a second owner on re-upload, got %#v", cp.OwnerReferences)
		}
	}
}

func TestReconstructManifestCheckpoint_EmptyObjectsSingleChunk(t *testing.T) {
	ctx := context.Background()
	cl := newReconstructClient(t)
	name := ReconstructedManifestCheckpointName(types.UID("import-uid"), "Snapshot--ns1--empty")

	if err := ReconstructManifestCheckpoint(ctx, cl, name, nil, []byte("[]")); err != nil {
		t.Fatalf("reconstruct empty: %v", err)
	}
	cp := &ssv1alpha1.ManifestCheckpoint{}
	if err := cl.Get(ctx, types.NamespacedName{Name: name}, cp); err != nil {
		t.Fatalf("get checkpoint: %v", err)
	}
	if len(cp.Status.Chunks) != 1 {
		t.Fatalf("empty manifests must still yield a single chunk, got %d", len(cp.Status.Chunks))
	}
	if cp.Status.TotalObjects != 0 {
		t.Fatalf("expected 0 objects, got %d", cp.Status.TotalObjects)
	}
}

func TestReconstructManifestCheckpoint_RejectsNonArray(t *testing.T) {
	ctx := context.Background()
	cl := newReconstructClient(t)
	name := ReconstructedManifestCheckpointName(types.UID("import-uid"), "Snapshot--ns1--bad")
	if err := ReconstructManifestCheckpoint(ctx, cl, name, nil, []byte(`{"not":"an array"}`)); err == nil {
		t.Fatal("expected error for non-array manifests")
	}
}

func TestCollectReconstructedManifestObjects_RoundTrip(t *testing.T) {
	ctx := context.Background()
	cl := newReconstructClient(t)
	name := ReconstructedManifestCheckpointName(types.UID("import-uid"), "Snapshot--ns1--rt")

	// A reconstructed orphan-PVC leaf checkpoint carries the PVC manifest (uid preserved) the import
	// binder reads back to target the dataRef at the PVC.
	objs := []map[string]interface{}{
		{"apiVersion": "v1", "kind": "PersistentVolumeClaim", "metadata": map[string]interface{}{"name": "bk-pvc", "namespace": "ns1", "uid": "pvc-uid-123"}},
	}
	raw, err := json.Marshal(objs)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := ReconstructManifestCheckpoint(ctx, cl, name, nil, raw); err != nil {
		t.Fatalf("reconstruct: %v", err)
	}

	cp := &ssv1alpha1.ManifestCheckpoint{}
	if err := cl.Get(ctx, types.NamespacedName{Name: name}, cp); err != nil {
		t.Fatalf("get checkpoint: %v", err)
	}

	got, err := CollectReconstructedManifestObjects(ctx, cl, cp)
	if err != nil {
		t.Fatalf("collect: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("expected 1 object, got %d", len(got))
	}
	if got[0].GetKind() != "PersistentVolumeClaim" || got[0].GetName() != "bk-pvc" {
		t.Fatalf("unexpected object: kind=%s name=%s", got[0].GetKind(), got[0].GetName())
	}
	if got[0].GetUID() != "pvc-uid-123" {
		t.Fatalf("PVC uid must be preserved for dataRef matching, got %q", got[0].GetUID())
	}
	if got[0].GetNamespace() != "ns1" {
		t.Fatalf("PVC namespace must be preserved, got %q", got[0].GetNamespace())
	}
}

func TestReconstructedNameStableAndUnique(t *testing.T) {
	a := ReconstructedManifestCheckpointName(types.UID("uid-1"), "node-a")
	if a != ReconstructedManifestCheckpointName(types.UID("uid-1"), "node-a") {
		t.Fatal("name must be stable across calls")
	}
	if a == ReconstructedManifestCheckpointName(types.UID("uid-1"), "node-b") {
		t.Fatal("different nodes must produce different names")
	}
	if a == ReconstructedManifestCheckpointName(types.UID("uid-2"), "node-a") {
		t.Fatal("different imports must produce different names")
	}
}

// TestReconstructManifestCheckpoint_ResumesInterrupted pins that an upload interrupted before the status write
// is finished by the same manifests, and that the published chunk info describes the stored bytes even if they
// were compressed differently.
func TestReconstructManifestCheckpoint_ResumesInterrupted(t *testing.T) {
	ctx := context.Background()
	c := newReconstructClient(t)
	raw := sampleManifests(t)
	const name = "mcp-resumed"
	cp := &ssv1alpha1.ManifestCheckpoint{ObjectMeta: metav1.ObjectMeta{Name: name, UID: "uid-resumed"}}
	if err := c.Create(ctx, cp); err != nil {
		t.Fatal(err)
	}
	var objects []json.RawMessage
	if err := json.Unmarshal(raw, &objects); err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(objects)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	gw, err := gzip.NewWriterLevel(&buf, gzip.NoCompression)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := gw.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(buf.Bytes())
	if err := c.Create(ctx, &ssv1alpha1.ManifestCheckpointContentChunk{
		ObjectMeta: metav1.ObjectMeta{Name: names.ChunkName(cp.UID, 0)},
		Spec: ssv1alpha1.ManifestCheckpointContentChunkSpec{
			CheckpointName: name, Data: base64.StdEncoding.EncodeToString(buf.Bytes()), Checksum: hex.EncodeToString(sum[:]), ObjectsCount: len(objects),
		},
	}); err != nil {
		t.Fatal(err)
	}

	if err := ReconstructManifestCheckpoint(ctx, c, name, nil, []byte(`[]`)); !errors.Is(err, errOtherManifestsStored) {
		t.Fatalf("other manifests: got %v, want errOtherManifestsStored", err)
	}
	if err := ReconstructManifestCheckpoint(ctx, c, name, nil, raw); err != nil {
		t.Fatalf("the same manifests: %v", err)
	}
	if err := c.Get(ctx, client.ObjectKey{Name: name}, cp); err != nil {
		t.Fatal(err)
	}
	if size := int64(buf.Len()); cp.Status.TotalSizeBytes != size || cp.Status.Chunks[0].SizeBytes != size {
		t.Fatalf("size = %d, %d, want the stored %d", cp.Status.TotalSizeBytes, cp.Status.Chunks[0].SizeBytes, size)
	}
	if objs, err := CollectReconstructedManifestObjects(ctx, c, cp); err != nil || len(objs) != len(objects) {
		t.Fatalf("stored manifests are not readable: %d, %v", len(objs), err)
	}
}

// TestIsCapturedCheckpoint_ReleasedVersions reads checkpoints as released versions created them. The labels
// are written out on purpose: snapshots taken before an upgrade must stay captured ones after it, so the
// keys must not change together with the constants.
func TestIsCapturedCheckpoint_ReleasedVersions(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name     string
		metadata string
		captured bool
	}{
		{"captured by v0.1.x", `"labels":{"state-snapshotter.deckhouse.io/source-namespace":"app","state-snapshotter.deckhouse.io/source-request":"mcr-1"}`, true},
		{"captured by v1.0.0 to v1.2.0", `"labels":{"state-snapshotter.deckhouse.io/source-request":"mcr-1","state-snapshotter.deckhouse.io/source-request-namespace":"app"}`, true},
		{"imported by v0.1.7", `"labels":{"state-snapshotter.deckhouse.io/source-namespace":"app","state-snapshotter.deckhouse.io/reconstructed":"true"}`, false},
		{"imported by v1.0.0 to v1.2.0", `"labels":{"state-snapshotter.deckhouse.io/reconstructed":"true"}`, false},
		{"both labels", `"labels":{"state-snapshotter.deckhouse.io/source-request":"mcr-1","state-snapshotter.deckhouse.io/reconstructed":"true"}`, false},
		{"no labels", `"labels":{}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cp := &ssv1alpha1.ManifestCheckpoint{}
			if err := json.Unmarshal([]byte(`{"metadata":{"name":"mcp-old",`+tc.metadata+`}}`), cp); err != nil {
				t.Fatal(err)
			}
			c := newReconstructClient(t)
			if err := c.Create(ctx, cp); err != nil {
				t.Fatal(err)
			}
			if got, err := IsCapturedCheckpoint(ctx, c, "mcp-old"); err != nil || got != tc.captured {
				t.Fatalf("captured = %t, %v, want %t", got, err, tc.captured)
			}
		})
	}
	if got, err := IsCapturedCheckpoint(ctx, newReconstructClient(t), "mcp-missing"); err != nil || got {
		t.Fatalf("a missing checkpoint: captured = %t, %v", got, err)
	}
}
