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
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	storagev1alpha1 "github.com/deckhouse/state-snapshotter/api/storage/v1alpha1"
)

// EnrichDataBindingsWithVolumeMetadata fills volumeMode/fsType/storageClassName on each
// PVC-targeted binding by reading the live source PVC (and its bound PV). CSI snapshots are
// mode-agnostic, so this metadata MUST be captured now to faithfully restore the volume on export
// (VolumeRestoreRequest builds CSI VolumeCapabilities from it) and to recreate the PVC on import.
//
// direct is a non-cached reader used for the cluster-scoped PV read: the controller's RBAC grants only
// "get" on persistentvolumes, so a cached read would start a cluster-wide PV informer whose initial
// LIST is Forbidden (and the fsType read would fail). Callers pass their API reader (directReader);
// when nil it falls back to c.
//
// It mutates and returns the same slice. A transient read error is returned so the caller requeues
// instead of publishing partial metadata (which would otherwise be frozen by the steady-state coverage
// gate). Only a genuinely-gone source PVC (NotFound) is tolerated: it is logged and its binding's
// metadata is left empty; for a capture completeVolumeMetadataFromCapturedPVC fills it later. A live PVC that
// carries the source name but a different UID is treated the same way — it is a different volume (see below).
func EnrichDataBindingsWithVolumeMetadata(ctx context.Context, c client.Client, direct client.Reader, bindings []storagev1alpha1.SnapshotDataBinding) ([]storagev1alpha1.SnapshotDataBinding, error) {
	if direct == nil {
		direct = c
	}
	log := logf.FromContext(ctx)
	for i := range bindings {
		b := &bindings[i]
		// Size lives on the durable data artifact (VolumeSnapshotContent.status.restoreSize, bytes), not
		// on the source PVC: it is the real allocated size the snapshot can be restored to and outlives
		// the PVC. Read it for every artifact-bearing binding (domain data leaves too, which have no PVC
		// target). A not-yet-populated restoreSize is left empty (best-effort) rather than blocking.
		// The same VSC read also backfills the durable artifact uid when an upstream producer (e.g. the
		// import path) referenced the artifact by name only; producers that already know the uid (VCR /
		// orphan paths) keep theirs.
		size, uid, serr := readArtifactRestoreSizeAndUID(ctx, c, b.ArtifactRef)
		if serr != nil {
			return bindings, serr
		}
		if size != "" {
			b.Size = size
		}
		if b.ArtifactRef.UID == "" && uid != "" {
			b.ArtifactRef.UID = uid
		}
		if b.SourceRef.Kind != "PersistentVolumeClaim" || b.SourceRef.Name == "" {
			continue
		}
		pvc := &corev1.PersistentVolumeClaim{}
		if err := c.Get(ctx, client.ObjectKey{Namespace: b.SourceRef.Namespace, Name: b.SourceRef.Name}, pvc); err != nil {
			if apierrors.IsNotFound(err) {
				log.Info("source PVC gone; skipping volume-metadata enrichment",
					"pvc", b.SourceRef.Namespace+"/"+b.SourceRef.Name)
				continue
			}
			return bindings, fmt.Errorf("read source PVC %s/%s for volume metadata: %w", b.SourceRef.Namespace, b.SourceRef.Name, err)
		}
		// A PVC name identifies a volume only while that PVC exists, so a name match is not an identity
		// match. Two producers of this binding hand us a name whose live holder may be a stranger: an
		// IMPORTED leaf's sourceRef is reconstructed from the checkpoint manifest (the PVC it describes lives
		// in another cluster, or another incarnation of this one), and a restore can recreate a PVC under the
		// captured name. Enriching from a different volume is worse than enriching from nothing: an inverted
		// volumeMode restores a Block source as a filesystem and serves garbage, and the wrong fsType /
		// StorageClass is silently plausible. So verify identity and skip when it does not hold; the import
		// path fills these fields from the DataImport, which is their only authority. A sourceRef without a
		// UID cannot be verified and is enriched as before.
		if b.SourceRef.UID != "" && pvc.UID != b.SourceRef.UID {
			log.Info("live PVC with the captured source name has a different UID; skipping volume-metadata enrichment",
				"pvc", b.SourceRef.Namespace+"/"+b.SourceRef.Name, "sourceRefUID", string(b.SourceRef.UID), "livePVCUID", string(pvc.UID))
			continue
		}
		// PVC.spec.volumeMode defaults to Filesystem when nil (Kubernetes semantics).
		if pvc.Spec.VolumeMode != nil && *pvc.Spec.VolumeMode != "" {
			b.VolumeMode = string(*pvc.Spec.VolumeMode)
		} else {
			b.VolumeMode = string(corev1.PersistentVolumeFilesystem)
		}
		if pvc.Spec.StorageClassName != nil {
			b.StorageClassName = *pvc.Spec.StorageClassName
		}
		// fsType lives on the bound PV's CSI source (ignored for Block volumes). Read via the direct
		// reader so the get-only PV RBAC suffices and no cluster-wide PV cache is started.
		if b.VolumeMode != string(corev1.PersistentVolumeBlock) && pvc.Spec.VolumeName != "" {
			pv := &corev1.PersistentVolume{}
			if err := direct.Get(ctx, client.ObjectKey{Name: pvc.Spec.VolumeName}, pv); err != nil {
				return bindings, fmt.Errorf("read bound PV %s for fsType of PVC %s/%s: %w", pvc.Spec.VolumeName, b.SourceRef.Namespace, b.SourceRef.Name, err)
			}
			if pv.Spec.CSI != nil {
				b.FsType = pv.Spec.CSI.FSType
			}
		}
	}
	return bindings, nil
}

// readArtifactRestoreSize returns the binding's data artifact size as a resource.Quantity string,
// read from VolumeSnapshotContent.status.restoreSize (an int64 byte count). It returns an empty string
// (no error) when the artifact is not a VSC, is unnamed, is being deleted, or has not published its
// restoreSize yet; a transient read error is returned so the caller can requeue.
func readArtifactRestoreSize(ctx context.Context, c client.Client, artifact storagev1alpha1.SnapshotDataArtifactRef) (string, error) {
	size, _, err := readArtifactRestoreSizeAndUID(ctx, c, artifact)
	return size, err
}

// readArtifactRestoreSizeAndUID reads the durable VolumeSnapshotContent once and returns both its
// restoreSize (see readArtifactRestoreSize) and its uid. The uid is best-effort: it is empty (no error)
// whenever the artifact is not a readable, live VSC, mirroring the size semantics. A single read backs
// both values so enrichment does not double-GET the VSC.
func readArtifactRestoreSizeAndUID(ctx context.Context, c client.Client, artifact storagev1alpha1.SnapshotDataArtifactRef) (string, types.UID, error) {
	if artifact.Kind != "VolumeSnapshotContent" || artifact.Name == "" {
		return "", "", nil
	}
	vsc := &unstructured.Unstructured{}
	vsc.SetGroupVersionKind(schema.GroupVersionKind{Group: "snapshot.storage.k8s.io", Version: "v1", Kind: "VolumeSnapshotContent"})
	if err := c.Get(ctx, client.ObjectKey{Name: artifact.Name}, vsc); err != nil {
		if apierrors.IsNotFound(err) {
			return "", "", nil
		}
		return "", "", fmt.Errorf("read VolumeSnapshotContent %s for restoreSize: %w", artifact.Name, err)
	}
	if !vsc.GetDeletionTimestamp().IsZero() {
		return "", "", nil
	}
	uid := vsc.GetUID()
	bytes, found, err := unstructured.NestedInt64(vsc.Object, "status", "restoreSize")
	if err != nil {
		// restoreSize present but not an int64 (decoder/schema drift). Leave Size empty (best-effort) but
		// surface it at debug so an unexpected type is observable instead of silently swallowed.
		logf.FromContext(ctx).V(1).Info("VolumeSnapshotContent status.restoreSize is present but not int64; leaving Size empty",
			"vsc", artifact.Name, "error", err.Error())
		return "", uid, nil
	}
	if !found || bytes <= 0 {
		return "", uid, nil
	}
	return resource.NewQuantity(bytes, resource.BinarySI).String(), uid, nil
}

// carryPublishedUIDsForward replaces the uids of a binding assembled THIS pass with the ones already
// published, when the identity around them is the same. Both uids are set-once at the API boundary, and a
// binding is reassembled from live objects on every pass while status.data.Size is empty — so an object
// deleted and recreated under the captured name hands the writer a uid that contradicts the published one.
// Handing that to the apiserver is not a lost field: it is a rejection this content never gets past, on
// every pass, forever.
//
// Identity is spelled the way the set-once rules spell it — apiVersion, kind and name, plus the namespace
// for the namespaced source. A divergent identity is decided upstream (holdPublishedDataIfDiverged) and is
// not supposed to reach a writer at all; matching the full identity here means neither caller depends on
// every other caller having gone through that guard.
//
// It runs BEFORE the volume-metadata enrichment as well as inside the writer. The enricher refuses to read
// a live PVC whose uid contradicts the binding's (see EnrichDataBindingsWithVolumeMetadata), and that
// refusal is the only thing standing between a recreated namesake and a volumeMode read off the wrong
// volume — so the binding must already carry the PUBLISHED uid when the enricher compares. Running it in
// the writer too costs nothing: the second call finds the values already equal.
func carryPublishedUIDsForward(published, cp *storagev1alpha1.SnapshotDataBinding) {
	if published == nil || cp == nil {
		return
	}
	if published.ArtifactRef.UID != "" &&
		published.ArtifactRef.APIVersion == cp.ArtifactRef.APIVersion &&
		published.ArtifactRef.Kind == cp.ArtifactRef.Kind &&
		published.ArtifactRef.Name == cp.ArtifactRef.Name {
		cp.ArtifactRef.UID = published.ArtifactRef.UID
	}
	if published.SourceRef.UID != "" &&
		published.SourceRef.APIVersion == cp.SourceRef.APIVersion &&
		published.SourceRef.Kind == cp.SourceRef.Kind &&
		published.SourceRef.Name == cp.SourceRef.Name &&
		published.SourceRef.Namespace == cp.SourceRef.Namespace {
		cp.SourceRef.UID = published.SourceRef.UID
	}
}

// PublishSnapshotContentDataRefs copies the durable data binding onto a logical SnapshotContent (N5 PR-4).
//
// Variant A (cardinality ≤1): a SnapshotContent holds at most one dataRef. Domain leaves own exactly one
// PVC, so refs carries exactly one binding here; multi-PVC scopes (root residual/orphan) fan out into
// child volume nodes upstream and never publish more than one binding onto a single content. As a
// defensive guard against a foundation VCR returning >1 dataRef for a single logical content, len>1 is a
// terminal programming error rather than a silently-truncated publish.
func PublishSnapshotContentDataRefs(ctx context.Context, c client.Client, contentName string, refs []storagev1alpha1.SnapshotDataBinding) error {
	if contentName == "" || len(refs) == 0 {
		return nil
	}
	if len(refs) > 1 {
		return fmt.Errorf("SnapshotContent %s: cannot publish %d dataRefs onto one content (Variant A cardinality ≤1; multiple volumes must be modeled as child volume nodes)", contentName, len(refs))
	}
	return PublishSnapshotContentDataRef(ctx, c, contentName, &refs[0])
}

// PublishSnapshotContentDataRef writes the single durable data binding onto a logical SnapshotContent.
// The write is idempotent under optimistic retry.
//
// A nil ref clears status.data, and nothing in this repository asks for that: the only caller is
// PublishSnapshotContentDataRefs, which returns before this point on an empty slice, and otherwise passes
// a binding. That is a checked fact, not an accident of the current call graph — the API now refuses to
// clear a published binding (a set-once companion rule on the SnapshotContent root), so a future caller
// that reaches for the nil to un-publish would get an admission rejection rather than an empty status.
// Clearing before the first publish is what remains legal, and it is a no-op.
func PublishSnapshotContentDataRef(ctx context.Context, c client.Client, contentName string, ref *storagev1alpha1.SnapshotDataBinding) error {
	if contentName == "" {
		return nil
	}
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		content := &storagev1alpha1.SnapshotContent{}
		if err := c.Get(ctx, client.ObjectKey{Name: contentName}, content); err != nil {
			return err
		}
		if snapshotDataRefEqual(content.Status.Data, ref) {
			return nil
		}
		base := content.DeepCopy()
		if ref == nil {
			content.Status.Data = nil
		} else {
			cp := *ref
			carryPublishedUIDsForward(content.Status.Data, &cp)
			content.Status.Data = &cp
		}
		return c.Status().Patch(ctx, content, client.MergeFrom(base))
	})
}

// SnapshotDataBindingToUnstructuredMap renders a SnapshotDataBinding as a JSON-typed unstructured map
// suitable for unstructured.SetNestedMap, which accepts only string / []interface{} / map[string]interface{}
// values; every field of the binding is a string, so the rendered map holds nested maps of strings and
// nothing else. sourceRef and artifactRef are always present (required); the volume-metadata fields are
// written only when non-empty. This is the single wire-shape serializer for mirroring a binding onto a
// namespaced object's top-level status.data — shared by the domain data-leaf mirror
// (genericbinder.mirrorDataToLeaf) and the extended-VolumeSnapshot import mirror (volumesnapshotimport), so
// the two stay byte-identical for d8.
func SnapshotDataBindingToUnstructuredMap(d *storagev1alpha1.SnapshotDataBinding) map[string]interface{} {
	sourceRef := map[string]interface{}{
		"apiVersion": d.SourceRef.APIVersion,
		"kind":       d.SourceRef.Kind,
		"name":       d.SourceRef.Name,
	}
	if d.SourceRef.Namespace != "" {
		sourceRef["namespace"] = d.SourceRef.Namespace
	}
	if d.SourceRef.UID != "" {
		sourceRef["uid"] = string(d.SourceRef.UID)
	}
	artifactRef := map[string]interface{}{
		"apiVersion": d.ArtifactRef.APIVersion,
		"kind":       d.ArtifactRef.Kind,
		"name":       d.ArtifactRef.Name,
	}
	if d.ArtifactRef.UID != "" {
		artifactRef["uid"] = string(d.ArtifactRef.UID)
	}
	out := map[string]interface{}{
		"sourceRef":   sourceRef,
		"artifactRef": artifactRef,
	}
	if d.VolumeMode != "" {
		out["volumeMode"] = d.VolumeMode
	}
	if d.FsType != "" {
		out["fsType"] = d.FsType
	}
	if d.StorageClassName != "" {
		out["storageClassName"] = d.StorageClassName
	}
	if d.Size != "" {
		out["size"] = d.Size
	}
	return out
}

// volumeSnapshotContentRetainPolicy keeps the bound VSC durable after the per-run VolumeSnapshot /
// VolumeCaptureRequest is deleted (durable-artifact contract).
const volumeSnapshotContentRetainPolicy = "Retain"

// EnsureVolumeSnapshotContentsOwnedByContent performs the durable-artifact handoff for each bound VSC:
// it re-parents the VSC ownerReference to the bound SnapshotContent and forces spec.deletionPolicy to
// Retain so the artifact survives deletion of the per-run VolumeSnapshot/VCR. This mirrors the orphan PVC
// path (ensureVolumeSnapshotContentRetain): without the Retain step a class-default Delete policy would let
// the underlying snapshot be garbage-collected, breaking durability (the domain VCR path previously left the
// VSC at deletionPolicy=Delete).
//
// It is deliberately blind to what an object says about itself: it acts on the VSC named by the caller, and
// that name reaches it only through an already established relationship — the owner VolumeSnapshot's
// status.boundVolumeSnapshotContentName, or a VolumeCaptureRequest's published dataRefs. Adding a second
// opinion here about whether a VSC is "ours" would be a classifier competing with the ownership graph.
//
// The one artifact it leaves untouched is the one that owns the content itself. That inversion is the shape
// of a snapshot this module did not create: the artifact is somebody else's and the content merely wraps it
// (genericbinder.isArtifactOwnedRoot). Handing it off would do two harmful things at once — pin a
// deletionPolicy its owner did not ask for, and close an ownership cycle between two cluster-scoped objects
// that garbage collection never resolves, leaving both behind forever.
func EnsureVolumeSnapshotContentsOwnedByContent(
	ctx context.Context,
	c client.Client,
	content *storagev1alpha1.SnapshotContent,
	refs []storagev1alpha1.SnapshotDataBinding,
) error {
	if content == nil {
		return nil
	}
	for _, binding := range refs {
		if binding.ArtifactRef.Kind != "VolumeSnapshotContent" || binding.ArtifactRef.Name == "" {
			continue
		}
		if err := ensureVolumeSnapshotContentOwnedByContent(ctx, c, binding.ArtifactRef.Name, content); err != nil {
			return err
		}
	}
	return nil
}

// contentOwnedByArtifact reports whether the named VolumeSnapshotContent is the controller owner of the
// SnapshotContent whose references these are — that is, whether the content is a wrapper over an artifact it
// does not own. It reads only the owner references already in hand, so every caller (the handoff writer
// below and the teardown reclaim) answers the question from the same fact and they cannot drift apart.
func contentOwnedByArtifact(ownerRefs []metav1.OwnerReference, vscName string) bool {
	for _, ref := range ownerRefs {
		if ref.Controller != nil && *ref.Controller && ref.Kind == kindVolumeSnapshotContent && ref.Name == vscName {
			return true
		}
	}
	return false
}

// ensureVolumeSnapshotContentOwnedByContent is the single writer of the handoff. The artifact that owns the
// content is refused here rather than in one of the callers so that no path can reach the write without the
// question being asked: the caller must hand over a content carrying its real owner references.
func ensureVolumeSnapshotContentOwnedByContent(
	ctx context.Context,
	c client.Client,
	vscName string,
	content *storagev1alpha1.SnapshotContent,
) error {
	if contentOwnedByArtifact(content.OwnerReferences, vscName) {
		return nil
	}
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(schema.GroupVersionKind{Group: "snapshot.storage.k8s.io", Version: "v1", Kind: "VolumeSnapshotContent"})
		if err := c.Get(ctx, client.ObjectKey{Name: vscName}, obj); err != nil {
			return err
		}
		// A VSC that is being deleted MUST NOT be patched: touching ownerRef or
		// deletionPolicy on an object with a deletionTimestamp is pointless (it is going away) and could
		// race finalizer removal. Data readiness already treats a deleting VSC as ArtifactMissing. The
		// self-heal caller pre-checks this too; the guard here makes the publish-path handoff equally safe.
		if !obj.GetDeletionTimestamp().IsZero() {
			return nil
		}
		ownerRef := metav1.OwnerReference{
			APIVersion: storagev1alpha1.SchemeGroupVersion.String(),
			Kind:       "SnapshotContent",
			Name:       content.Name,
			UID:        content.UID,
			Controller: func() *bool { b := true; return &b }(),
		}
		refs, ownerChanged, err := snapshotContentControllerOwnerRefsForHandoff(obj.GetOwnerReferences(), ownerRef)
		if err != nil {
			return fmt.Errorf("VolumeSnapshotContent %s: %w", vscName, err)
		}
		policy, _, perr := unstructured.NestedString(obj.Object, "spec", "deletionPolicy")
		if perr != nil {
			return fmt.Errorf("read VolumeSnapshotContent %s deletionPolicy: %w", vscName, perr)
		}
		policyChanged := policy != volumeSnapshotContentRetainPolicy
		if !ownerChanged && !policyChanged {
			return nil
		}
		base := obj.DeepCopy()
		if ownerChanged {
			obj.SetOwnerReferences(refs)
		}
		if policyChanged {
			if serr := unstructured.SetNestedField(obj.Object, volumeSnapshotContentRetainPolicy, "spec", "deletionPolicy"); serr != nil {
				return fmt.Errorf("set VolumeSnapshotContent %s deletionPolicy=Retain: %w", vscName, serr)
			}
		}
		return c.Patch(ctx, obj, client.MergeFrom(base))
	})
}

// snapshotDataRefEqual compares two optional singular dataRef bindings (Variant A).
func snapshotDataRefEqual(a, b *storagev1alpha1.SnapshotDataBinding) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return dataBindingEqual(*a, *b)
}

func dataBindingEqual(x, y storagev1alpha1.SnapshotDataBinding) bool {
	if x.SourceRef.APIVersion != y.SourceRef.APIVersion || x.SourceRef.Kind != y.SourceRef.Kind ||
		x.SourceRef.Name != y.SourceRef.Name || x.SourceRef.Namespace != y.SourceRef.Namespace ||
		string(x.SourceRef.UID) != string(y.SourceRef.UID) {
		return false
	}
	if x.ArtifactRef != y.ArtifactRef {
		return false
	}
	return x.VolumeMode == y.VolumeMode && x.FsType == y.FsType &&
		x.StorageClassName == y.StorageClassName && x.Size == y.Size
}
