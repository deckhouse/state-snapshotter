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
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	storagev1alpha1 "github.com/deckhouse/state-snapshotter/api/storage/v1alpha1"
	ssv1alpha1 "github.com/deckhouse/state-snapshotter/api/v1alpha1"
	"github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/pkg/manifestchunk"
)

const (
	testSnapName    = "snap"
	testSnapNS      = "ns1"
	testSnapUID     = "snap-uid"
	testContentName = "content-snap"
	testContentUID  = "content-uid"
)

func coreSnapshotGVK() schema.GroupVersionKind {
	return storagev1alpha1.SchemeGroupVersion.WithKind("Snapshot")
}

func uploadTestClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	scheme := aggManifestTestScheme(t)
	return fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&ssv1alpha1.ManifestCheckpoint{}, &storagev1alpha1.Snapshot{}).
		WithObjects(objs...).
		Build()
}

// importModeSnapshot builds an import-mode core Snapshot. bound sets status.boundSnapshotContentName so
// the bind-first gate passes.
func importModeSnapshot(bound bool) *storagev1alpha1.Snapshot {
	snap := &storagev1alpha1.Snapshot{
		ObjectMeta: metav1.ObjectMeta{Name: testSnapName, Namespace: testSnapNS, UID: types.UID(testSnapUID)},
		Spec:       storagev1alpha1.SnapshotSpec{Mode: storagev1alpha1.SnapshotModeImport},
	}
	if bound {
		snap.Status.BoundSnapshotContentName = testContentName
	}
	return snap
}

// importContent builds the SnapshotContent the binder would create for the import Snapshot, with the
// back-reference (spec.snapshotRef, uid included) the anti-spoofing check requires and the content-slug
// UID the reconstructed-MCP name is keyed to.
func importContent() *storagev1alpha1.SnapshotContent {
	return &storagev1alpha1.SnapshotContent{
		ObjectMeta: metav1.ObjectMeta{Name: testContentName, UID: types.UID(testContentUID)},
		Spec: storagev1alpha1.SnapshotContentSpec{
			SnapshotRef: &storagev1alpha1.SnapshotSubjectRef{
				APIVersion: storagev1alpha1.SchemeGroupVersion.String(),
				Kind:       "Snapshot",
				Namespace:  testSnapNS,
				Name:       testSnapName,
				UID:        types.UID(testSnapUID),
			},
		},
	}
}

func uploadPayload(t *testing.T, childRefs ...UploadChildRef) []byte {
	t.Helper()
	manifests, _ := json.Marshal([]map[string]interface{}{
		{"apiVersion": "v1", "kind": "PersistentVolumeClaim", "metadata": map[string]interface{}{"name": "data", "namespace": testSnapNS}},
	})
	body, err := json.Marshal(ManifestsAndChildrenUpload{Manifests: manifests, ChildRefs: childRefs})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	return body
}

func assertAggConflict(t *testing.T, err error, wantReason string) {
	t.Helper()
	var st *AggregatedStatusError
	if !errors.As(err, &st) {
		t.Fatalf("expected AggregatedStatusError, got %T: %v", err, err)
	}
	if st.HTTPStatus != http.StatusConflict || st.Reason != wantReason {
		t.Fatalf("expected HTTP %d reason %q, got %d %q (%s)", http.StatusConflict, wantReason, st.HTTPStatus, st.Reason, st.Message)
	}
}

// TestImportUpload_HappyPath_BoundSnapshot pins the two-layer happy path for a bound core Snapshot: the
// namespaced layer records childRefs, and once the CR is bound it forwards the manifests to the
// content-addressed layer, which reconstructs the MCP owned by the SnapshotContent FROM BIRTH (no
// ObjectKeeper backstop). The checkpoint name stays deterministic from the snapshot UID.
func TestImportUpload_HappyPath_BoundSnapshot(t *testing.T) {
	ctx := context.Background()
	cl := uploadTestClient(t, importModeSnapshot(true), importContent())
	svc := NewImportUploadService(cl, NewKindScopes(testDiscovery()))

	child := UploadChildRef{APIVersion: storagev1alpha1.SchemeGroupVersion.String(), Kind: "Snapshot", Name: "child"}
	cpName, err := svc.Upload(ctx, coreSnapshotGVK(), testSnapNS, testSnapName, uploadPayload(t, child))
	if err != nil {
		t.Fatalf("Upload: %v", err)
	}
	if want := ReconstructedManifestCheckpointName(types.UID(testSnapUID), ""); cpName != want {
		t.Fatalf("checkpoint name = %q, want deterministic %q", cpName, want)
	}

	cp := &ssv1alpha1.ManifestCheckpoint{}
	if err := cl.Get(ctx, types.NamespacedName{Name: cpName}, cp); err != nil {
		t.Fatalf("get reconstructed MCP: %v", err)
	}
	if !meta.IsStatusConditionTrue(cp.Status.Conditions, ssv1alpha1.ManifestCheckpointConditionTypeReady) {
		t.Fatalf("reconstructed MCP must be Ready, got %v", cp.Status.Conditions)
	}
	if cp.Status.TotalObjects != 1 {
		t.Fatalf("want 1 object in MCP, got %d", cp.Status.TotalObjects)
	}
	if cp.Labels[ReconstructedManifestCheckpointLabelKey] != reconstructedManifestCheckpointLabelValue {
		t.Fatalf("reconstructed MCP must carry the %s label, got %v", ReconstructedManifestCheckpointLabelKey, cp.Labels)
	}

	// The MCP is owned by the SnapshotContent from birth — no import ObjectKeeper, no aggregator handoff.
	ctrlRef := metav1.GetControllerOf(cp)
	if ctrlRef == nil || ctrlRef.Kind != "SnapshotContent" || ctrlRef.Name != testContentName || ctrlRef.UID != types.UID(testContentUID) {
		t.Fatalf("reconstructed MCP must be controller-owned by SnapshotContent %s, got %#v", testContentName, cp.OwnerReferences)
	}
	for _, ref := range cp.OwnerReferences {
		if ref.Kind == "ObjectKeeper" {
			t.Fatalf("reconstructed MCP must NOT carry an ObjectKeeper owner anymore, got %#v", cp.OwnerReferences)
		}
	}

	// childRefs are recorded on the NAMESPACED layer (the CR's own status), not on the content layer.
	got := &storagev1alpha1.Snapshot{}
	if err := cl.Get(ctx, types.NamespacedName{Namespace: testSnapNS, Name: testSnapName}, got); err != nil {
		t.Fatalf("get snapshot: %v", err)
	}
	if len(got.Status.ChildrenSnapshotRefs) != 1 ||
		got.Status.ChildrenSnapshotRefs[0].Name != "child" ||
		got.Status.ChildrenSnapshotRefs[0].Kind != "Snapshot" {
		t.Fatalf("status.childrenSnapshotRefs not persisted: %#v", got.Status.ChildrenSnapshotRefs)
	}
}

// TestImportUpload_409UntilBound pins bind-first on the namespaced layer: an import CR without
// status.boundSnapshotContentName is refused with 409 ImportContentNotBound (the canonical string). No MCP
// is created pre-bind, but childRefs (a snapshot-layer attribute) are still recorded so a later bound
// retry needs no re-write.
func TestImportUpload_409UntilBound(t *testing.T) {
	ctx := context.Background()
	cl := uploadTestClient(t, importModeSnapshot(false))
	svc := NewImportUploadService(cl, NewKindScopes(testDiscovery()))

	child := UploadChildRef{APIVersion: storagev1alpha1.SchemeGroupVersion.String(), Kind: "Snapshot", Name: "child"}
	_, err := svc.Upload(ctx, coreSnapshotGVK(), testSnapNS, testSnapName, uploadPayload(t, child))
	assertAggConflict(t, err, ReasonImportContentNotBound)

	// No reconstructed MCP is created pre-bind (nothing is written to the content layer).
	cp := &ssv1alpha1.ManifestCheckpoint{}
	name := ReconstructedManifestCheckpointName(types.UID(testSnapUID), "")
	if err := cl.Get(ctx, types.NamespacedName{Name: name}, cp); !apierrors.IsNotFound(err) {
		t.Fatalf("no MCP must be created pre-bind, got err=%v", err)
	}
	// childRefs are recorded regardless of bind (idempotent, ordering matches the domain facade).
	got := &storagev1alpha1.Snapshot{}
	if err := cl.Get(ctx, types.NamespacedName{Namespace: testSnapNS, Name: testSnapName}, got); err != nil {
		t.Fatalf("get snapshot: %v", err)
	}
	if len(got.Status.ChildrenSnapshotRefs) != 1 || got.Status.ChildrenSnapshotRefs[0].Name != "child" {
		t.Fatalf("childRefs must be written even before bind: %#v", got.Status.ChildrenSnapshotRefs)
	}
}

// TestImportUpload_BackRefMismatch pins the anti-spoofing back-ref on the namespaced upload path: a CR
// bound to a content whose spec.snapshotRef points at a DIFFERENT snapshot is refused with 403, before any
// manifests are forwarded to the content layer.
func TestImportUpload_BackRefMismatch(t *testing.T) {
	ctx := context.Background()
	content := importContent()
	content.Spec.SnapshotRef.Name = "other-snap" // back-ref aims at a different Snapshot
	cl := uploadTestClient(t, importModeSnapshot(true), content)
	svc := NewImportUploadService(cl, NewKindScopes(testDiscovery()))

	_, err := svc.Upload(ctx, coreSnapshotGVK(), testSnapNS, testSnapName, uploadPayload(t))
	assertAggStatus(t, err, http.StatusForbidden)

	cp := &ssv1alpha1.ManifestCheckpoint{}
	name := ReconstructedManifestCheckpointName(types.UID(testSnapUID), "")
	if err := cl.Get(ctx, types.NamespacedName{Name: name}, cp); !apierrors.IsNotFound(err) {
		t.Fatalf("no MCP must be created on a back-ref mismatch, got err=%v", err)
	}
}

// TestImportUpload_BoundContentMissing pins that a CR bound to a non-existent content is a 404 (the bind
// name is stale), never ImportContentNotBound (the CR IS bound).
func TestImportUpload_BoundContentMissing(t *testing.T) {
	ctx := context.Background()
	cl := uploadTestClient(t, importModeSnapshot(true)) // bound name set, but no content object exists
	svc := NewImportUploadService(cl, NewKindScopes(testDiscovery()))
	_, err := svc.Upload(ctx, coreSnapshotGVK(), testSnapNS, testSnapName, uploadPayload(t))
	assertAggStatus(t, err, http.StatusNotFound)
}

// TestImportUpload_Idempotent pins that a repeat bound upload returns the same checkpoint name and does NOT
// overwrite an already-Ready MCP (idempotency at the content layer).
func TestImportUpload_Idempotent(t *testing.T) {
	ctx := context.Background()
	cl := uploadTestClient(t, importModeSnapshot(true), importContent())
	svc := NewImportUploadService(cl, NewKindScopes(testDiscovery()))

	body := uploadPayload(t)
	first, err := svc.Upload(ctx, coreSnapshotGVK(), testSnapNS, testSnapName, body)
	if err != nil {
		t.Fatalf("first upload: %v", err)
	}
	// Mutate the live MCP's TotalObjects so a non-idempotent second upload would be detectable.
	cp := &ssv1alpha1.ManifestCheckpoint{}
	if err := cl.Get(ctx, types.NamespacedName{Name: first}, cp); err != nil {
		t.Fatalf("get MCP: %v", err)
	}
	sentinel := int64(4242)
	cp.Status.TotalObjects = int(sentinel)
	if err := cl.Status().Update(ctx, cp); err != nil {
		t.Fatalf("mutate MCP: %v", err)
	}

	second, err := svc.Upload(ctx, coreSnapshotGVK(), testSnapNS, testSnapName, body)
	if err != nil {
		t.Fatalf("second upload: %v", err)
	}
	if first != second {
		t.Fatalf("upload not idempotent: %q != %q", first, second)
	}
	if err := cl.Get(ctx, types.NamespacedName{Name: first}, cp); err != nil {
		t.Fatalf("get MCP after re-upload: %v", err)
	}
	if cp.Status.TotalObjects != int(sentinel) {
		t.Fatalf("a Ready MCP must not be overwritten on re-upload, TotalObjects = %d, want %d", cp.Status.TotalObjects, sentinel)
	}
}

func TestImportUpload_RejectsNonImportMode(t *testing.T) {
	ctx := context.Background()
	// A Snapshot with no spec.mode is a live-capture snapshot — upload must be refused before the bind gate.
	snap := &storagev1alpha1.Snapshot{ObjectMeta: metav1.ObjectMeta{Name: testSnapName, Namespace: testSnapNS, UID: "u"}}
	cl := uploadTestClient(t, snap)
	svc := NewImportUploadService(cl, NewKindScopes(testDiscovery()))

	_, err := svc.Upload(ctx, coreSnapshotGVK(), testSnapNS, testSnapName, uploadPayload(t))
	assertAggStatus(t, err, http.StatusConflict)
}

func TestImportUpload_RejectsBadPayload(t *testing.T) {
	ctx := context.Background()
	cl := uploadTestClient(t, importModeSnapshot(true), importContent())
	svc := NewImportUploadService(cl, NewKindScopes(testDiscovery()))
	gvk := coreSnapshotGVK()

	// manifests missing.
	bad, _ := json.Marshal(ManifestsAndChildrenUpload{})
	_, err := svc.Upload(ctx, gvk, testSnapNS, testSnapName, bad)
	assertAggStatus(t, err, http.StatusBadRequest)

	// manifests not an array.
	notArray, _ := json.Marshal(map[string]interface{}{"manifests": map[string]string{"not": "array"}})
	_, err = svc.Upload(ctx, gvk, testSnapNS, testSnapName, notArray)
	assertAggStatus(t, err, http.StatusBadRequest)

	// childRef missing name.
	manifests, _ := json.Marshal([]map[string]interface{}{{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]interface{}{"name": "x", "namespace": testSnapNS}}})
	badChild, _ := json.Marshal(ManifestsAndChildrenUpload{Manifests: manifests, ChildRefs: []UploadChildRef{{APIVersion: "v1", Kind: "ConfigMap"}}})
	_, err = svc.Upload(ctx, gvk, testSnapNS, testSnapName, badChild)
	assertAggStatus(t, err, http.StatusBadRequest)
}

// An object that no chunk can hold is a permanent refusal, not a 500 the client would repeat, and leaves nothing.
func TestImportUpload_RefusesTooLargeObjects(t *testing.T) {
	ctx := context.Background()
	random := make([]byte, 1000*1024)
	rand.New(rand.NewSource(1)).Read(random)
	payload := func(size int) []byte {
		manifests, err := json.Marshal([]map[string]interface{}{
			{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]interface{}{"name": "small", "namespace": testSnapNS}},
			{"apiVersion": "v1", "kind": "Secret", "metadata": map[string]interface{}{"name": "large", "namespace": testSnapNS},
				"data": map[string]interface{}{"blob": random[:size]}},
		})
		if err != nil {
			t.Fatal(err)
		}
		body, err := json.Marshal(ManifestsAndChildrenUpload{Manifests: manifests, ChildRefs: []UploadChildRef{
			{APIVersion: "demo.example.com/v1", Kind: "DemoSnapshot", Name: "child"},
		}})
		if err != nil {
			t.Fatal(err)
		}
		return body
	}
	cl := uploadTestClient(t, importModeSnapshot(true), importContent())
	svc := NewImportUploadService(cl, NewKindScopes(testDiscovery()))

	_, err := svc.Upload(ctx, coreSnapshotGVK(), testSnapNS, testSnapName, payload(1000*1024))
	assertAggStatus(t, err, http.StatusRequestEntityTooLarge)
	if !strings.Contains(err.Error(), "Secret "+testSnapNS+"/large") || strings.Contains(err.Error(), "small") {
		t.Errorf("error = %v, want it to name the large Secret alone", err)
	}
	checkpoints, chunks := &ssv1alpha1.ManifestCheckpointList{}, &ssv1alpha1.ManifestCheckpointContentChunkList{}
	if err := cl.List(ctx, checkpoints); err != nil {
		t.Fatal(err)
	}
	if err := cl.List(ctx, chunks); err != nil {
		t.Fatal(err)
	}
	if len(checkpoints.Items)+len(chunks.Items) != 0 {
		t.Errorf("a refused upload left %d checkpoints and %d chunks", len(checkpoints.Items), len(chunks.Items))
	}

	snapshot := &storagev1alpha1.Snapshot{}
	if err := cl.Get(ctx, types.NamespacedName{Namespace: testSnapNS, Name: testSnapName}, snapshot); err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Status.ChildrenSnapshotRefs) != 0 {
		t.Errorf("a refused upload left childrenSnapshotRefs %v", snapshot.Status.ChildrenSnapshotRefs)
	}

	// It fits at the best compression level only. The repeated upload finds the stored manifests.
	for range 2 {
		if _, err := svc.Upload(ctx, coreSnapshotGVK(), testSnapNS, testSnapName, payload(700*1024)); err != nil {
			t.Fatalf("an object that fits is refused: %v", err)
		}
	}

	// The stored manifests come first: whatever the size, others are a conflict.
	_, err = svc.Upload(ctx, coreSnapshotGVK(), testSnapNS, testSnapName, payload(1000*1024))
	assertAggStatus(t, err, http.StatusConflict)
}

func TestUploadToContent_TooLargeObjects(t *testing.T) {
	ctx := context.Background()
	random := make([]byte, 1000*1024)
	rand.New(rand.NewSource(1)).Read(random)
	manifests, err := json.Marshal([]map[string]interface{}{{"apiVersion": "v1", "kind": "Secret",
		"metadata": map[string]interface{}{"name": "large", "namespace": testSnapNS}, "data": map[string]interface{}{"blob": random}}})
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		mode storagev1alpha1.SnapshotMode
		want int
	}{
		"import":  {storagev1alpha1.SnapshotModeImport, http.StatusRequestEntityTooLarge},
		"capture": {storagev1alpha1.SnapshotModeCapture, http.StatusConflict},
	} {
		t.Run(name, func(t *testing.T) {
			snapshot, content := importModeSnapshot(true), importContent()
			snapshot.Spec.Mode = tc.mode
			cl := uploadTestClient(t, snapshot, content)
			_, err := NewImportUploadService(cl, NewKindScopes(testDiscovery())).UploadToContent(ctx, content, manifests)
			assertAggStatus(t, err, tc.want)
			checkpoints := &ssv1alpha1.ManifestCheckpointList{}
			if err := cl.List(ctx, checkpoints); err != nil || len(checkpoints.Items) != 0 {
				t.Errorf("%d checkpoints, error %v; want none", len(checkpoints.Items), err)
			}
		})
	}
}

// Another gzip implementation may have fitted an object that this one cannot.
func TestImportUpload_RepeatIsNotCheckedForSize(t *testing.T) {
	ctx := context.Background()
	cl := uploadTestClient(t, importModeSnapshot(true), importContent())
	svc := NewImportUploadService(cl, NewKindScopes(testDiscovery()))
	name, err := svc.Upload(ctx, coreSnapshotGVK(), testSnapNS, testSnapName, uploadPayload(t))
	if err != nil {
		t.Fatal(err)
	}
	random := make([]byte, 1000*1024)
	rand.New(rand.NewSource(1)).Read(random)
	object, err := json.Marshal([]map[string]interface{}{{"apiVersion": "v1", "kind": "Secret",
		"metadata": map[string]interface{}{"name": "large", "namespace": testSnapNS}, "data": map[string]interface{}{"blob": random}}})
	if err != nil {
		t.Fatal(err)
	}
	checkpoint := &ssv1alpha1.ManifestCheckpoint{}
	if err := cl.Get(ctx, types.NamespacedName{Name: name}, checkpoint); err != nil {
		t.Fatal(err)
	}
	var compact []json.RawMessage
	if err := json.Unmarshal(object, &compact); err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(compact)
	if err != nil {
		t.Fatal(err)
	}
	gz, err := manifestchunk.Compress(payload)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(gz)
	chunk := &ssv1alpha1.ManifestCheckpointContentChunk{}
	if err := cl.Get(ctx, types.NamespacedName{Name: checkpoint.Status.Chunks[0].Name}, chunk); err != nil {
		t.Fatal(err)
	}
	chunk.Spec.Data, chunk.Spec.Checksum = base64.StdEncoding.EncodeToString(gz), hex.EncodeToString(sum[:])
	if err := cl.Update(ctx, chunk); err != nil {
		t.Fatal(err)
	}
	checkpoint.Status.Chunks[0].Checksum = chunk.Spec.Checksum
	if err := cl.Status().Update(ctx, checkpoint); err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(ManifestsAndChildrenUpload{Manifests: object})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Upload(ctx, coreSnapshotGVK(), testSnapNS, testSnapName, body); err != nil {
		t.Errorf("a repeated upload is refused: %v", err)
	}
}

func TestImportUpload_NotFound(t *testing.T) {
	ctx := context.Background()
	cl := uploadTestClient(t)
	svc := NewImportUploadService(cl, NewKindScopes(testDiscovery()))
	_, err := svc.Upload(ctx, coreSnapshotGVK(), testSnapNS, "missing", uploadPayload(t))
	assertAggStatus(t, err, http.StatusNotFound)
}

// TestUploadToContent_HappyPath pins the content-addressed layer in isolation: given a SnapshotContent it
// reconstructs the MCP owned by that content, keyed by spec.snapshotRef.uid (so the name matches the
// aggregator's ReconstructedManifestCheckpointName(owner.UID) projection).
func TestUploadToContent_HappyPath(t *testing.T) {
	ctx := context.Background()
	content := importContent()
	cl := uploadTestClient(t, importModeSnapshot(true), content)
	svc := NewImportUploadService(cl, NewKindScopes(testDiscovery()))

	manifests, _ := json.Marshal([]map[string]interface{}{{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]interface{}{"name": "cm", "namespace": testSnapNS}}})
	cpName, err := svc.UploadToContent(ctx, content, manifests)
	if err != nil {
		t.Fatalf("UploadToContent: %v", err)
	}
	if want := ReconstructedManifestCheckpointName(types.UID(testSnapUID), ""); cpName != want {
		t.Fatalf("checkpoint name = %q, want %q", cpName, want)
	}
	cp := &ssv1alpha1.ManifestCheckpoint{}
	if err := cl.Get(ctx, types.NamespacedName{Name: cpName}, cp); err != nil {
		t.Fatalf("get MCP: %v", err)
	}
	if ctrlRef := metav1.GetControllerOf(cp); ctrlRef == nil || ctrlRef.Kind != "SnapshotContent" || ctrlRef.Name != testContentName {
		t.Fatalf("MCP must be owned by the SnapshotContent, got %#v", cp.OwnerReferences)
	}
}

// TestUploadToContent_MissingSnapshotRefUID pins that the content layer refuses a content that has no
// spec.snapshotRef.uid to key the reconstructed checkpoint name.
func TestUploadToContent_MissingSnapshotRefUID(t *testing.T) {
	ctx := context.Background()
	content := importContent()
	content.Spec.SnapshotRef.UID = ""
	cl := uploadTestClient(t, content)
	svc := NewImportUploadService(cl, NewKindScopes(testDiscovery()))

	manifests, _ := json.Marshal([]map[string]interface{}{{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]interface{}{"name": "cm", "namespace": testSnapNS}}})
	_, err := svc.UploadToContent(ctx, content, manifests)
	assertAggStatus(t, err, http.StatusConflict)
}

// TestUploadToContent_RefusedContent pins that the content layer refuses, without writing a checkpoint, an
// upload that could never become the manifests of the content.
func TestUploadToContent_RefusedContent(t *testing.T) {
	uploaded := ReconstructedManifestCheckpointName(types.UID(testSnapUID), "")
	for _, tc := range []struct {
		name      string
		mode      storagev1alpha1.SnapshotMode
		uid       types.UID
		published string
		noOwner   bool
	}{
		{name: "capture mode", mode: storagev1alpha1.SnapshotModeCapture, uid: testSnapUID},
		{name: "mode not set", uid: testSnapUID},
		{name: "snapshot deleted", noOwner: true},
		{name: "snapshot recreated", mode: storagev1alpha1.SnapshotModeImport, uid: "other-uid"},
		{name: "other checkpoint published", mode: storagev1alpha1.SnapshotModeImport, uid: testSnapUID, published: "mcp-other"},
		{name: "published checkpoint lost", mode: storagev1alpha1.SnapshotModeImport, uid: testSnapUID, published: uploaded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			content := importContent()
			content.Status.ManifestCheckpointName = tc.published
			objs := []client.Object{content}
			if !tc.noOwner {
				snap := importModeSnapshot(true)
				snap.UID, snap.Spec.Mode = tc.uid, tc.mode
				objs = append(objs, snap)
			}
			cl := uploadTestClient(t, objs...)

			_, err := NewImportUploadService(cl, NewKindScopes(testDiscovery())).UploadToContent(ctx, content, []byte(`[{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"cm"}}]`))
			assertAggConflict(t, err, "Conflict")
			list := &ssv1alpha1.ManifestCheckpointList{}
			if err := cl.List(ctx, list); err != nil {
				t.Fatalf("list MCPs: %v", err)
			}
			if len(list.Items) != 0 {
				t.Fatalf("a refused upload must not leave a ManifestCheckpoint, got %d", len(list.Items))
			}
		})
	}
}

// TestUploadToContent_Repeat pins the difference between a retry and a replacement, before and after the
// aggregator publishes the checkpoint name: the same manifests succeed, other ones are refused.
func TestUploadToContent_Repeat(t *testing.T) {
	const first = `[{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"cm"},"data":{"n":"9007199254740993"},"x":9007199254740993}]`
	for _, published := range []bool{false, true} {
		t.Run(fmt.Sprintf("published=%t", published), func(t *testing.T) {
			ctx := context.Background()
			content := importContent()
			cl := uploadTestClient(t, importModeSnapshot(true), content)
			svc := NewImportUploadService(cl, NewKindScopes(testDiscovery()))
			name, err := svc.UploadToContent(ctx, content, []byte(first))
			if err != nil {
				t.Fatalf("first upload: %v", err)
			}
			if published {
				content.Status.ManifestCheckpointName = name
			}

			for _, same := range []string{first, strings.ReplaceAll(first, ",", " ,\n ")} {
				if got, err := svc.UploadToContent(ctx, content, []byte(same)); err != nil || got != name {
					t.Fatalf("a retry must succeed with %q, got %q, %v", name, got, err)
				}
			}
			for _, other := range []string{
				`[]`,
				strings.Replace(first, `"x":9007199254740993`, `"x":9007199254740992`, 1),
				strings.Replace(first, `"cm"`, `"other"`, 1),
			} {
				_, err := svc.UploadToContent(ctx, content, []byte(other))
				assertAggConflict(t, err, "Conflict")
			}
		})
	}
}

// TestImportUpload_ManifestScopes pins which manifests both upload layers refuse as not belonging to a
// namespace snapshot, and that a refusal names the node and the object and writes nothing.
func TestImportUpload_ManifestScopes(t *testing.T) {
	const (
		ns  = `{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"captured-elsewhere"}}`
		crb = `"apiVersion":"rbac.authorization.k8s.io/v1","kind":"ClusterRoleBinding"`
	)
	for _, tc := range []struct {
		name      string
		manifests string
		leaf      bool
		status    int
		message   []string
	}{
		{name: "namespace of another name", manifests: `[` + ns + `]`},
		{name: "kind not served", manifests: `[{"apiVersion":"absent.io/v1","kind":"Widget","metadata":{"name":"w"}}]`},
		{name: "two namespaces", manifests: `[` + ns + `,` + ns + `]`, status: http.StatusBadRequest,
			message: []string{"Namespace", `"captured-elsewhere"`, "at most one"}},
		{name: "namespace with a namespace", manifests: `[{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"x","namespace":"x"}}]`,
			status: http.StatusBadRequest, message: []string{"Namespace", `"x"`, "metadata.namespace"}},
		{name: "namespace in a leaf", manifests: `[` + ns + `]`, leaf: true, status: http.StatusBadRequest,
			message: []string{"VolumeSnapshot", "only allowed in the manifests of a Snapshot"}},
		{name: "cluster-scoped", manifests: `[{` + crb + `,"metadata":{"name":"admin"}}]`, status: http.StatusBadRequest,
			message: []string{"ClusterRoleBinding", `"admin"`, "cluster-scoped"}},
		{name: "cluster-scoped with a namespace", manifests: `[{` + crb + `,"metadata":{"name":"admin","namespace":"x"}}]`,
			status: http.StatusBadRequest, message: []string{"ClusterRoleBinding", `"admin"`, "cluster-scoped"}},
		{name: "cluster-scoped in a retired version", manifests: `[{"apiVersion":"rbac.authorization.k8s.io/v1beta1","kind":"ClusterRoleBinding","metadata":{"name":"admin","namespace":"x"}}]`,
			status: http.StatusBadRequest, message: []string{"ClusterRoleBinding", `"admin"`, "cluster-scoped"}},
		{name: "malformed apiVersion", manifests: `[{"apiVersion":"../v1","kind":"Widget","metadata":{"name":"w"}}]`,
			status: http.StatusBadRequest, message: []string{"valid apiVersion"}},
		{name: "cluster-scoped behind another case", manifests: `[{` + crb + `,"Kind":"ConfigMap","APIVersion":"v1","metadata":{"name":"admin"}}]`,
			status: http.StatusBadRequest, message: []string{"ClusterRoleBinding"}},
		{name: "list", manifests: `[{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"l"},"items":[{` + crb + `}]}]`,
			status: http.StatusBadRequest, message: []string{"ConfigMap", `"l"`, "list"}},
		{name: "no kind", manifests: `[{"apiVersion":"v1"}]`, status: http.StatusBadRequest, message: []string{"apiVersion and kind"}},
		{name: "null element", manifests: `[null]`, status: http.StatusBadRequest, message: []string{"manifests[0]"}},
		{name: "discovery failure", manifests: `[{"apiVersion":"broken.io/v1","kind":"Widget","metadata":{"name":"w"}}]`,
			status: http.StatusServiceUnavailable, message: []string{"Widget", `"w"`, "retry"}},
	} {
		for _, layer := range []string{"snapshot", "content"} {
			if tc.leaf && layer == "snapshot" {
				continue
			}
			t.Run(tc.name+"/"+layer, func(t *testing.T) {
				ctx := context.Background()
				content := importContent()
				if tc.leaf {
					content.Spec.SnapshotRef.APIVersion, content.Spec.SnapshotRef.Kind = "snapshot.storage.k8s.io/v1", "VolumeSnapshot"
				}
				cl := uploadTestClient(t, importModeSnapshot(true), content)
				svc := NewImportUploadService(cl, NewKindScopes(testDiscovery()))

				var err error
				if layer == "snapshot" {
					body := `{"manifests":` + tc.manifests + `,"childRefs":[{"apiVersion":"v1","kind":"Snapshot","name":"child"}]}`
					_, err = svc.Upload(ctx, coreSnapshotGVK(), testSnapNS, testSnapName, []byte(body))
				} else {
					_, err = svc.UploadToContent(ctx, content, []byte(tc.manifests))
				}
				if tc.status == 0 {
					if err != nil {
						t.Fatalf("must be accepted, got %v", err)
					}
					return
				}
				assertAggStatus(t, err, tc.status)
				for _, want := range append(tc.message, testSnapNS+"/"+testSnapName) {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("message %q must contain %q", err, want)
					}
				}
				list := &ssv1alpha1.ManifestCheckpointList{}
				if err := cl.List(ctx, list); err != nil || len(list.Items) != 0 {
					t.Fatalf("a refused upload must not leave a ManifestCheckpoint, got %d, %v", len(list.Items), err)
				}
				snap := &storagev1alpha1.Snapshot{}
				if err := cl.Get(ctx, client.ObjectKey{Namespace: testSnapNS, Name: testSnapName}, snap); err != nil || len(snap.Status.ChildrenSnapshotRefs) != 0 {
					t.Fatalf("a refused upload must not record children, got %v, %v", snap.Status.ChildrenSnapshotRefs, err)
				}
			})
		}
	}
}

// TestUploadToContent_Concurrent runs a whole second upload inside the first one, at every write the first
// one makes. The same manifests must succeed for both, other ones only for the upload that got there first,
// and the stored manifests must stay readable and belong to the winner.
func TestUploadToContent_Concurrent(t *testing.T) {
	const outer = `[{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"outer"}}]`
	const other = `[{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"other"}}]`
	for _, at := range []string{"checkpoint", "chunk", "status"} {
		for _, inner := range []string{outer, other} {
			t.Run(fmt.Sprintf("at=%s same=%t", at, inner == outer), func(t *testing.T) {
				ctx := context.Background()
				content := importContent()
				base := uploadTestClient(t, importModeSnapshot(true), content)
				var innerErr error
				ran := false
				race := func(point string) {
					if point != at || ran {
						return
					}
					ran = true
					_, innerErr = NewImportUploadService(base, NewKindScopes(testDiscovery())).UploadToContent(ctx, content, []byte(inner))
				}
				cl := interceptor.NewClient(base.(client.WithWatch), interceptor.Funcs{
					Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
						switch obj.(type) {
						case *ssv1alpha1.ManifestCheckpoint:
							race("checkpoint")
						case *ssv1alpha1.ManifestCheckpointContentChunk:
							race("chunk")
						}
						return c.Create(ctx, obj, opts...)
					},
					SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
						race("status")
						return c.SubResource(sub).Update(ctx, obj, opts...)
					},
				})

				name, outerErr := NewImportUploadService(cl, NewKindScopes(testDiscovery())).UploadToContent(ctx, content, []byte(outer))
				if !ran {
					t.Fatal("the second upload did not run")
				}
				// Before the status write the outer upload already owns the chunk, so it is the winner.
				want := inner
				switch {
				case inner == outer:
					if innerErr != nil || outerErr != nil {
						t.Fatalf("both uploads must succeed, got inner %v, outer %v", innerErr, outerErr)
					}
				case at == "status":
					want = outer
					assertAggConflict(t, innerErr, "Conflict")
					if outerErr != nil {
						t.Fatalf("outer: %v", outerErr)
					}
				default:
					assertAggConflict(t, outerErr, "Conflict")
					if innerErr != nil {
						t.Fatalf("inner: %v", innerErr)
					}
				}

				if name == "" {
					name = ReconstructedManifestCheckpointName(types.UID(testSnapUID), "")
				}
				cp := &ssv1alpha1.ManifestCheckpoint{}
				if err := base.Get(ctx, client.ObjectKey{Name: name}, cp); err != nil {
					t.Fatalf("get checkpoint: %v", err)
				}
				objs, err := CollectReconstructedManifestObjects(ctx, base, cp)
				if err != nil || len(objs) != 1 {
					t.Fatalf("stored manifests are not readable: %v, %v", objs, err)
				}
				if !strings.Contains(want, `"`+objs[0].GetName()+`"`) {
					t.Fatalf("stored %q, want the manifests of the winner %s", objs[0].GetName(), want)
				}
			})
		}
	}
}

// TestImportUpload_LeafSkipsChildrenStatusWriteUnderConflict pins the phase-5 regression: a leaf upload
// (no child refs) must not write status.childrenSnapshotRefs, so it never races whoever owns the CR's
// status. The concrete failure was the import VolumeSnapshot leaf — its forked status schema has no
// childrenSnapshotRefs field and the state-snapshotter binder reconciles its status continuously, so a
// blind Status().Update lost the conflict race for the whole retry budget and the upload returned 409.
// A non-leaf upload still needs the write, so the conflict must surface (no silent loss of child edges).
func TestImportUpload_LeafSkipsChildrenStatusWriteUnderConflict(t *testing.T) {
	ctx := context.Background()
	scheme := aggManifestTestScheme(t)
	// Fail every Snapshot status update (the competing status owner always wins). The reconstructed
	// ManifestCheckpoint status update is typed (*ManifestCheckpoint) and passes through untouched.
	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&ssv1alpha1.ManifestCheckpoint{}, &storagev1alpha1.Snapshot{}).
		WithObjects(importModeSnapshot(true), importContent()).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceUpdate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				if u, ok := obj.(*unstructured.Unstructured); ok && u.GetKind() == "Snapshot" {
					return apierrors.NewConflict(
						schema.GroupResource{Group: "state-snapshotter.deckhouse.io", Resource: "snapshots"},
						u.GetName(), fmt.Errorf("status writer race"))
				}
				return c.SubResource(subResourceName).Update(ctx, obj, opts...)
			},
		}).
		Build()
	svc := NewImportUploadService(cl, NewKindScopes(testDiscovery()))
	gvk := coreSnapshotGVK()

	// Leaf (empty childRefs): no status write, so the status-owner conflict never fires and the bound
	// upload succeeds through both layers.
	if _, err := svc.Upload(ctx, gvk, testSnapNS, testSnapName, uploadPayload(t)); err != nil {
		t.Fatalf("leaf upload must succeed despite a status-write conflict: %v", err)
	}

	// Non-leaf (childRefs present): the status write is required, so the conflict surfaces as 409.
	child := UploadChildRef{APIVersion: storagev1alpha1.SchemeGroupVersion.String(), Kind: "Snapshot", Name: "child"}
	_, err := svc.Upload(ctx, gvk, testSnapNS, testSnapName, uploadPayload(t, child))
	assertAggStatus(t, err, http.StatusConflict)
}
