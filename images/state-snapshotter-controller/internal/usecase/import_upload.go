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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	storagev1alpha1 "github.com/deckhouse/state-snapshotter/api/storage/v1alpha1"
	ssv1alpha1 "github.com/deckhouse/state-snapshotter/api/v1alpha1"
	"github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/pkg/manifestchunk"
)

// ReasonImportContentNotBound is the canonical status.reason of the 409 the NAMESPACED upload
// (manifests-and-children-refs-upload) returns while the addressed import CR has no
// status.boundSnapshotContentName yet (bind-first). It is a transport
// "wait for the binder" signal, NOT a Ready-condition reason (d8 waits/retries on it). Code and
// clients (d8, domain facade) MUST match this string verbatim. The cluster-scoped
// snapshotcontents/<name>/manifests-upload layer has NO bind-gate: a missing content is a 404 addressing
// error, never ImportContentNotBound.
const ReasonImportContentNotBound = "ImportContentNotBound"

// ManifestsAndChildrenUpload is the NAMESPACED per-CR import payload (POST
// manifests-and-children-refs-upload): one node's own manifests plus the list of its DIRECT children
// (refs, not the child objects). There is NO volume descriptor — volume parameters are read from the
// manifests in MCP on import. The upload is a single atomic request per node: not resumable, no
// ?node=/?finalize and no completeness marker.
type ManifestsAndChildrenUpload struct {
	// Manifests is a JSON array of raw objects (this node's own manifests, the same shape returned by
	// manifests-download). Stored verbatim in the reconstructed ManifestCheckpoint.
	Manifests json.RawMessage `json:"manifests"`

	// ChildRefs lists the direct children of this node as namespaced snapshot refs (apiVersion/kind/name;
	// child namespace is implicit = this CR's namespace). May be empty for a leaf.
	ChildRefs []UploadChildRef `json:"childRefs"`
}

// ManifestsUpload is the CLUSTER-SCOPED content-addressed import payload (POST
// snapshotcontents/<name>/manifests-upload): only the node's own manifests. childRefs are a
// namespaced-layer attribute (written on the owning CR's status) and are deliberately absent here — the
// domain upload facade writes them on its own CR and forwards ONLY manifests to this layer.
type ManifestsUpload struct {
	// Manifests is a JSON array of raw objects (same shape as the namespaced layer's manifests).
	Manifests json.RawMessage `json:"manifests"`
}

// UploadChildRef is one direct-child reference in an import payload (Kubernetes-style ref, name-only
// namespace-implicit), mirroring storagev1alpha1.SnapshotChildRef.
type UploadChildRef struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Name       string `json:"name"`
}

// ImportUploadService persists import uploads across two layers:
//
//   - NAMESPACED, user-facing (Upload): validates the target CR (import mode), records the DIRECT children
//     on status.childrenSnapshotRefs, then enforces bind-first — an unbound CR (empty
//     status.boundSnapshotContentName) is refused with 409 ImportContentNotBound. Once bound it resolves
//     the SnapshotContent, checks the anti-spoofing back-reference, and forwards ONLY the manifests to the
//     content-addressed layer.
//   - CLUSTER-SCOPED, internal (UploadToContent): given a SnapshotContent (which exists by definition —
//     cluster-scoped addressing) it reconstructs the node's raw ManifestCheckpoint + chunks owned by that
//     content FROM BIRTH (bind-first removed the ownerless-MCP window, so there is no more ObjectKeeper
//     backstop). It is manifests-only; childRefs never reach this layer.
//
// The reconstructed MCP name stays deterministic from the owning snapshot UID
// (ReconstructedManifestCheckpointName), so the aggregator's status.manifestCheckpointName projection is
// unchanged. Errors are AggregatedStatusError so the HTTP layer maps them to Kubernetes Status responses.
type ImportUploadService struct {
	client client.Client
	scopes KindScopes
}

// NewImportUploadService creates an ImportUploadService backed by a writing client. scopes tells
// cluster-scoped kinds, which an upload must not carry, from namespaced ones.
func NewImportUploadService(c client.Client, scopes KindScopes) *ImportUploadService {
	return &ImportUploadService{client: c, scopes: scopes}
}

// Upload is the NAMESPACED layer: it persists one node's direct-children refs for the snapshot CR
// identified by (snapshotGVK, namespace, name) and, once the CR is bound, forwards the manifests to the
// content-addressed layer. It returns the reconstructed ManifestCheckpoint name.
//
// It serves the kinds whose namespaced upload THIS module answers, which is the core Snapshot kind and
// nothing else, so it enforces no leaf rule: a core Snapshot node is never a leaf of the tree. A leaf is a
// volume node, addressed through the group of the module that owns its kind, and refusing a declared child
// on it is that server's rule to hold — a second copy here would be a rule with no subject, free to drift
// away from the one clients actually meet.
//
// Ordering (mirrors the domain upload facade): validate -> write childRefs (idempotent, a snapshot-layer
// attribute the CR owner writes regardless of bind) -> bind-first gate (empty boundSnapshotContentName ->
// 409 ImportContentNotBound) -> resolve content + anti-spoofing back-ref (403 on mismatch/missing) ->
// forward manifests to UploadToContent.
func (s *ImportUploadService) Upload(ctx context.Context, snapshotGVK schema.GroupVersionKind, namespace, name string, body []byte) (string, error) {
	if snapshotGVK.Empty() || namespace == "" || name == "" {
		return "", NewAggregatedStatusError(http.StatusBadRequest, "BadRequest", "snapshot GVK, namespace, and name are required")
	}

	var payload ManifestsAndChildrenUpload
	if err := json.Unmarshal(body, &payload); err != nil {
		return "", NewAggregatedStatusError(http.StatusBadRequest, "BadRequest", fmt.Sprintf("invalid upload payload: %v", err))
	}
	manifests, err := validateUploadManifests(payload.Manifests)
	if err != nil {
		return "", err
	}
	if err := validateUploadChildRefs(payload.ChildRefs); err != nil {
		return "", err
	}

	cr := &unstructured.Unstructured{}
	cr.SetGroupVersionKind(snapshotGVK)
	if err := s.client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, cr); err != nil {
		if apierrors.IsNotFound(err) {
			return "", NewAggregatedStatusError(http.StatusNotFound, "NotFound", fmt.Sprintf("%s %s/%s not found", snapshotGVK.String(), namespace, name))
		}
		return "", fmt.Errorf("get %s %s/%s: %w", snapshotGVK.String(), namespace, name, err)
	}
	if !uploadTargetIsImportMode(cr) {
		return "", NewAggregatedStatusError(http.StatusConflict, "Conflict",
			fmt.Sprintf("%s %s/%s is not in import mode (spec.mode is not Import): refusing manifests upload", snapshotGVK.String(), namespace, name))
	}
	uid := cr.GetUID()
	if uid == "" {
		return "", NewAggregatedStatusError(http.StatusConflict, "Conflict", "target snapshot has no UID yet")
	}
	if err := s.verifyManifestScopes(ctx, snapshotGVK, namespace, name, manifests); err != nil {
		return "", err
	}

	// Before anything is written, childRefs included.
	if err := s.refuseTooLargeManifests(ctx, uid, manifests); err != nil {
		return "", err
	}

	// childRefs is a snapshot-layer attribute: the CR owner records it on its own status regardless of bind
	// (idempotent, skip-if-equal). A node with no children makes this a no-op.
	if err := s.writeChildrenSnapshotRefs(ctx, snapshotGVK, namespace, name, payload.ChildRefs); err != nil {
		return "", err
	}

	// Bind-first: the binder creates + binds the SnapshotContent independently of upload. Until it
	// has, refuse the manifests write with the canonical 409 so the client waits/retries. Content-slug
	// resolution and the MCP write are content-addressed (below); nothing is written pre-bind.
	boundContentName, _, berr := unstructured.NestedString(cr.Object, "status", "boundSnapshotContentName")
	if berr != nil {
		return "", NewAggregatedStatusError(http.StatusInternalServerError, "InternalError",
			fmt.Sprintf("%s %s/%s has invalid status.boundSnapshotContentName: %v", snapshotGVK.String(), namespace, name, berr))
	}
	if boundContentName == "" {
		return "", NewAggregatedStatusError(http.StatusConflict, ReasonImportContentNotBound,
			fmt.Sprintf("%s %s/%s is not bound to a SnapshotContent yet (status.boundSnapshotContentName is empty): waiting for the binder", snapshotGVK.String(), namespace, name))
	}

	// Anti-spoofing: status.boundSnapshotContentName is user-writable, so verify the resolved content points
	// back at THIS CR (spec.snapshotRef) before forwarding manifests into it (fail-closed 403). The
	// content-addressed layer has no addressed CR, so the back-ref lives here, not there.
	content := &storagev1alpha1.SnapshotContent{}
	if err := s.client.Get(ctx, client.ObjectKey{Name: boundContentName}, content); err != nil {
		if apierrors.IsNotFound(err) {
			return "", NewAggregatedStatusError(http.StatusNotFound, "NotFound", fmt.Sprintf("SnapshotContent %q not found", boundContentName))
		}
		return "", fmt.Errorf("get SnapshotContent %q: %w", boundContentName, err)
	}
	if err := verifyContentSnapshotRef(content, snapshotGVK.GroupVersion().String(), snapshotGVK.Kind, namespace, name, string(uid)); err != nil {
		return "", err
	}

	return s.uploadToContent(ctx, content, manifests)
}

// UploadToContent is the CLUSTER-SCOPED, content-addressed layer: given a SnapshotContent (which exists by
// definition) it reconstructs the node's raw ManifestCheckpoint + chunks owned by that content from birth
// and returns the checkpoint name. manifests is a JSON array (this node's own manifests, no childRefs).
//
// The checkpoint name is derived from the content's spec.snapshotRef.uid so it matches the aggregator's
// ReconstructedManifestCheckpointName(owner.UID) projection. It is idempotent: a client that lost the
// response may send the same manifests again. Other manifests are refused with 409 once a checkpoint is
// written, and so is any upload into a content whose snapshot is not in import mode.
func (s *ImportUploadService) UploadToContent(ctx context.Context, content *storagev1alpha1.SnapshotContent, manifests []byte) (string, error) {
	if content != nil && content.Spec.SnapshotRef != nil {
		ref := content.Spec.SnapshotRef
		if err := s.verifyManifestScopes(ctx, schema.FromAPIVersionAndKind(ref.APIVersion, ref.Kind), ref.Namespace, ref.Name, manifests); err != nil {
			return "", err
		}
	}
	return s.uploadToContent(ctx, content, manifests)
}

// uploadToContent is UploadToContent for manifests whose scopes are already verified.
func (s *ImportUploadService) uploadToContent(ctx context.Context, content *storagev1alpha1.SnapshotContent, manifests []byte) (string, error) {
	if content == nil {
		return "", NewAggregatedStatusError(http.StatusInternalServerError, "InternalError", "nil SnapshotContent")
	}
	validated, err := validateUploadManifests(manifests)
	if err != nil {
		return "", err
	}
	if content.Spec.SnapshotRef == nil || content.Spec.SnapshotRef.UID == "" {
		return "", NewAggregatedStatusError(http.StatusConflict, "Conflict",
			fmt.Sprintf("SnapshotContent %q has no spec.snapshotRef.uid to key the reconstructed ManifestCheckpoint", content.Name))
	}
	snapshotUID := content.Spec.SnapshotRef.UID

	if err := s.verifyContentAcceptsUpload(ctx, content); err != nil {
		return "", err
	}

	// The MCP is born owned by the SnapshotContent (bind-first guarantees the content exists), so it is
	// GC-safe immediately — no ObjectKeeper backstop and no aggregator re-parent needed.
	controllerTrue := true
	contentOwnerRef := metav1.OwnerReference{
		APIVersion: storagev1alpha1.SchemeGroupVersion.String(),
		Kind:       "SnapshotContent",
		Name:       content.Name,
		UID:        content.UID,
		Controller: &controllerTrue,
	}
	checkpointName := ReconstructedManifestCheckpointName(snapshotUID, "")
	if err := ReconstructManifestCheckpoint(ctx, s.client, checkpointName, []metav1.OwnerReference{contentOwnerRef}, validated); err != nil {
		return "", classifyReconstructError(err)
	}
	return checkpointName, nil
}

// refuseTooLargeManifests refuses manifests that cannot be stored. If the snapshot already has its manifests, nothing
// is going to be stored, and the upload is answered by comparing them.
func (s *ImportUploadService) refuseTooLargeManifests(ctx context.Context, snapshotUID types.UID, manifests []byte) error {
	name := ReconstructedManifestCheckpointName(snapshotUID, "")
	checkpoint := &ssv1alpha1.ManifestCheckpoint{}
	if err := s.client.Get(ctx, client.ObjectKey{Name: name}, checkpoint); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("get ManifestCheckpoint %s: %w", name, err)
	}
	if meta.IsStatusConditionTrue(checkpoint.Status.Conditions, ssv1alpha1.ManifestCheckpointConditionTypeReady) {
		return nil
	}
	if err := checkManifestsFitChunks(manifests); err != nil {
		return classifyReconstructError(err)
	}
	return nil
}

// verifyManifestScopes refuses manifests a namespace snapshot cannot hold: objects of cluster-scoped kinds,
// whatever metadata.namespace they claim, and lists, whose items a client would apply. The one exception is
// the Namespace that capture puts into the node of a core Snapshot. Its name may differ from the namespace
// of the snapshot, because an archive can be imported into another one.
//
// A kind the cluster does not serve is accepted, so that an archive can be moved before the module that owns
// the kind is installed. Restore checks it again.
func (s *ImportUploadService) verifyManifestScopes(ctx context.Context, node schema.GroupVersionKind, namespace, name string, manifests []byte) error {
	refuse := func(format string, args ...interface{}) error {
		return NewAggregatedStatusError(http.StatusBadRequest, "BadRequest",
			fmt.Sprintf("%s %s/%s: ", node.Kind, namespace, name)+fmt.Sprintf(format, args...))
	}
	// Maps, not a struct: the field names must match exactly, as they do for whoever reads the manifests.
	var objects []map[string]interface{}
	if err := json.Unmarshal(manifests, &objects); err != nil {
		return refuse("manifests must be a JSON array of objects: %v", err)
	}
	lookup := s.scopes()
	namespaces := 0
	for i := range objects {
		obj := &unstructured.Unstructured{Object: objects[i]}
		subject := fmt.Sprintf("manifests[%d] %s %s %q", i, obj.GetAPIVersion(), obj.GetKind(), obj.GetName())
		gv, err := schema.ParseGroupVersion(obj.GetAPIVersion())
		if err != nil || !validGroupVersion(gv) || obj.GetKind() == "" {
			return refuse("%s must set a valid apiVersion and kind", subject)
		}
		if obj.IsList() {
			return refuse("%s is a list, upload its items as separate manifests", subject)
		}
		if IsNamespaceObject(obj) {
			namespaces++
			switch {
			case node.Group != storagev1alpha1.SchemeGroupVersion.Group || node.Kind != "Snapshot":
				return refuse("%s is only allowed in the manifests of a Snapshot", subject)
			case obj.GetNamespace() != "":
				return refuse("%s must not set metadata.namespace", subject)
			case namespaces > 1:
				return refuse("%s is not the only Namespace, at most one is allowed", subject)
			}
			continue
		}
		scope, err := lookup(ctx, gv.WithKind(obj.GetKind()))
		if err != nil {
			return NewAggregatedStatusError(http.StatusServiceUnavailable, "ServiceUnavailable",
				fmt.Sprintf("%s %s/%s: cannot check %s, retry later: %v", node.Kind, namespace, name, subject, err))
		}
		if scope == KindClusterScoped {
			return refuse("%s is cluster-scoped, a namespace snapshot cannot contain it", subject)
		}
	}
	return nil
}

// verifyContentAcceptsUpload refuses an upload that could never become the manifests of the content: its
// snapshot is captured rather than imported, or the content already names another checkpoint, or names the
// uploaded one and it is gone.
func (s *ImportUploadService) verifyContentAcceptsUpload(ctx context.Context, content *storagev1alpha1.SnapshotContent) error {
	conflict := func(format string, args ...interface{}) error {
		return NewAggregatedStatusError(http.StatusConflict, "Conflict", fmt.Sprintf(format, args...))
	}
	ref := content.Spec.SnapshotRef
	owner := &unstructured.Unstructured{}
	owner.SetGroupVersionKind(schema.FromAPIVersionAndKind(ref.APIVersion, ref.Kind))
	if err := s.client.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, owner); err != nil {
		if apierrors.IsNotFound(err) {
			return conflict("%s %s/%s of SnapshotContent %q not found: refusing manifests upload", ref.Kind, ref.Namespace, ref.Name, content.Name)
		}
		return fmt.Errorf("get %s %s/%s of SnapshotContent %q: %w", ref.Kind, ref.Namespace, ref.Name, content.Name, err)
	}
	if owner.GetUID() != ref.UID {
		return conflict("%s %s/%s is not the snapshot SnapshotContent %q belongs to (UID %s, want %s): refusing manifests upload",
			ref.Kind, ref.Namespace, ref.Name, content.Name, owner.GetUID(), ref.UID)
	}
	if !uploadTargetIsImportMode(owner) {
		return conflict("%s %s/%s is not in import mode (spec.mode is not Import): refusing manifests upload", ref.Kind, ref.Namespace, ref.Name)
	}

	published := content.Status.ManifestCheckpointName
	if published == "" {
		return nil
	}
	if published != ReconstructedManifestCheckpointName(ref.UID, "") {
		return conflict("SnapshotContent %q already has manifests (ManifestCheckpoint %s): refusing manifests upload", content.Name, published)
	}
	if err := s.client.Get(ctx, client.ObjectKey{Name: published}, &ssv1alpha1.ManifestCheckpoint{}); err != nil {
		if apierrors.IsNotFound(err) {
			return conflict("ManifestCheckpoint %s of SnapshotContent %q is gone: refusing to replace it", published, content.Name)
		}
		return fmt.Errorf("get ManifestCheckpoint %s: %w", published, err)
	}
	return nil
}

// writeChildrenSnapshotRefs sets status.childrenSnapshotRefs on the import CR from the uploaded child
// list (namespaced snapshot refs, used by export and recursive restore to walk the imported tree). The
// content-graph counterpart (SnapshotContent.status.childrenSnapshotContentRefs) is written by the
// import orchestrator (C5) once the child SnapshotContents are materialized.
func (s *ImportUploadService) writeChildrenSnapshotRefs(ctx context.Context, snapshotGVK schema.GroupVersionKind, namespace, name string, childRefs []UploadChildRef) error {
	refs := make([]interface{}, 0, len(childRefs))
	for _, ref := range childRefs {
		refs = append(refs, map[string]interface{}{
			"apiVersion": ref.APIVersion,
			"kind":       ref.Kind,
			"name":       ref.Name,
		})
	}
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		fresh := &unstructured.Unstructured{}
		fresh.SetGroupVersionKind(snapshotGVK)
		if err := s.client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, fresh); err != nil {
			return err
		}
		// Skip the status write when the children are already recorded as desired. This makes the upload a
		// true no-op on retries and, when the payload declares no children, avoids touching status at all:
		// there is nothing to record, so a blind Status().Update only races whoever owns the CR's status.
		// That race is not hypothetical — it was observed on a node whose status the binder reconciles
		// actively (see genericbinder/import.go): the blind write lost the conflict for the whole retry
		// budget and the upload returned 409. The graph consumers treat an absent list as "no children",
		// so skipping the empty write is behavior-neutral.
		current, _, err := unstructured.NestedSlice(fresh.Object, "status", "childrenSnapshotRefs")
		if err != nil {
			return err
		}
		if childRefSlicesEqual(current, refs) {
			return nil
		}
		if err := unstructured.SetNestedSlice(fresh.Object, refs, "status", "childrenSnapshotRefs"); err != nil {
			return err
		}
		return s.client.Status().Update(ctx, fresh)
	})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return NewAggregatedStatusError(http.StatusNotFound, "NotFound", fmt.Sprintf("%s %s/%s not found", snapshotGVK.String(), namespace, name))
		}
		if apierrors.IsConflict(err) {
			return NewAggregatedStatusError(http.StatusConflict, "Conflict",
				fmt.Sprintf("conflict writing status.childrenSnapshotRefs on %s %s/%s: %v", snapshotGVK.String(), namespace, name, err))
		}
		return fmt.Errorf("write status.childrenSnapshotRefs on %s %s/%s: %w", snapshotGVK.String(), namespace, name, err)
	}
	return nil
}

// childRefSlicesEqual reports whether the recorded status.childrenSnapshotRefs already match the desired
// refs. An absent field (nil) and an empty list are treated as equal (both mean "no children"), so a leaf
// upload neither writes nor races the CR's status owner when there is nothing to record.
func childRefSlicesEqual(current, desired []interface{}) bool {
	if len(current) == 0 && len(desired) == 0 {
		return true
	}
	return reflect.DeepEqual(current, desired)
}

// uploadTargetIsImportMode reports whether a snapshot CR is an import target. Every snapshot kind the
// upload endpoint sees — our snapshot CRDs (core/structural nodes, domain data leaves) AND the extended
// CSI VolumeSnapshot fork — carries the same enum spec.mode: Import (the former spec.source.import: {}
// fork marker was replaced by spec.mode on the fork CRD). This keeps the upload endpoint from clobbering
// a live-capture snapshot.
func uploadTargetIsImportMode(obj *unstructured.Unstructured) bool {
	return IsUnstructuredImportMode(obj)
}

// IsUnstructuredImportMode reports whether an unstructured snapshot object is in import mode: the enum
// spec.mode: Import, uniform across ALL snapshot kinds (root Snapshot, domain XxxxSnapshot, and the
// extended CSI VolumeSnapshot fork, whose CRD now hosts the same top-level spec.mode). A live-capture
// snapshot carries mode: Capture (or omits it — the CRD default).
func IsUnstructuredImportMode(obj *unstructured.Unstructured) bool {
	mode, _, _ := unstructured.NestedString(obj.Object, "spec", "mode")
	return mode == string(storagev1alpha1.SnapshotModeImport)
}

// validateUploadManifests checks that manifests is present and is a JSON array (rejecting absent/null and
// non-array values, e.g. an object), returning the original bytes for reconstruction.
func validateUploadManifests(manifests json.RawMessage) ([]byte, error) {
	trimmed := bytes.TrimSpace(manifests)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil, NewAggregatedStatusError(http.StatusBadRequest, "BadRequest", "manifests is required")
	}
	var arr []json.RawMessage
	if err := json.Unmarshal(trimmed, &arr); err != nil {
		return nil, NewAggregatedStatusError(http.StatusBadRequest, "BadRequest", fmt.Sprintf("manifests must be a JSON array: %v", err))
	}
	return manifests, nil
}

// validateUploadChildRefs rejects child refs missing apiVersion/kind/name.
func validateUploadChildRefs(childRefs []UploadChildRef) error {
	for i, ref := range childRefs {
		if ref.APIVersion == "" || ref.Kind == "" || ref.Name == "" {
			return NewAggregatedStatusError(http.StatusBadRequest, "BadRequest",
				fmt.Sprintf("childRefs[%d] must set apiVersion, kind, and name", i))
		}
	}
	return nil
}

// classifyReconstructError maps a malformed-manifests reconstruction error to 400, manifests other than the
// stored ones to 409, objects that no chunk can hold to 413, and everything else to 500.
func classifyReconstructError(err error) error {
	if errors.Is(err, errOtherManifestsStored) {
		return NewAggregatedStatusError(http.StatusConflict, "Conflict", err.Error())
	}
	var tooLarge *manifestchunk.TooLargeError
	if errors.As(err, &tooLarge) {
		return NewAggregatedStatusError(http.StatusRequestEntityTooLarge, string(metav1.StatusReasonRequestEntityTooLarge), tooLarge.Error())
	}
	if strings.Contains(err.Error(), "not a JSON array") {
		return NewAggregatedStatusError(http.StatusBadRequest, "BadRequest", err.Error())
	}
	return NewAggregatedStatusError(http.StatusInternalServerError, "InternalError", err.Error())
}
