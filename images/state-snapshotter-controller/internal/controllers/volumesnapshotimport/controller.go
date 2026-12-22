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

// Package volumesnapshotimport binds IMPORT-mode generic-PVC leaves: extended CSI VolumeSnapshots that
// carry the unified enum spec.mode: Import (parity with every other snapshot kind; the fork CRD hosts the
// field). The owning DataImport is found by reverse-lookup (DataImport.spec.snapshotRef -> this
// VolumeSnapshot), not named on the leaf. The forked snapshot-controller skips import-mode
// VolumeSnapshots, so this common controller is the sole binder for them.
//
// It is the generic-PVC twin of the domain data-leaf import branch in genericbinder: it materializes the
// backing cluster-scoped SnapshotContent with the parent's deletion policy from the uploaded
// ManifestCheckpoint and the DataImport's produced VolumeSnapshotContent, transfers the VSC into the content
// (force Retain + ownerRef), and writes the binding onto the VolumeSnapshot — both our extended status.boundSnapshotContentName
// and the legacy CSI status.boundVolumeSnapshotContentName/readyToUse (so the VS reads as a bound, ready
// snapshot pointing at the imported VSC). SnapshotContentController owns Ready; the parent aggregates this
// leaf through its childrenSnapshotContentRefs.
//
// A finished import outlives its DataImport (reaped by its own idle TTL), so the absence of a DataImport on
// an already-bound leaf is this controller's expected STEADY STATE, not a pending import: it stops polling
// and keeps only the status.data export mirror. Its readiness surface stays the one-shot legacy CSI
// readyToUse written at bind time — this controller never had, and does not gain, a steady-state Ready.
package volumesnapshotimport

import (
	"context"
	stderrors "errors"
	"fmt"
	"reflect"
	"regexp"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	storagev1alpha1 "github.com/deckhouse/state-snapshotter/api/storage/v1alpha1"
	ssv1alpha1 "github.com/deckhouse/state-snapshotter/api/v1alpha1"
	controllercommon "github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/internal/controllers/snaphelpers"
	"github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/internal/controllers/snapshotbinding"
	"github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/internal/controllers/snapshotcontent"
	"github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/internal/usecase"
	snapshotpkg "github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/pkg/snapshot"
)

const (
	// importPollInterval is the polling fallback while the import is CONVERGING (upload not yet present,
	// DataImport artifact not yet produced). No DataImport/MCP watch is taken; this poll drives progress.
	// A finished import stops polling even though its DataImport is gone — see Reconcile's di == nil branch.
	importPollInterval = 5 * time.Second
	// vscRetainPolicy keeps the bound VSC durable after the per-run VolumeSnapshot is deleted.
	vscRetainPolicy = "Retain"
	// kindPersistentVolumeClaim / corePVCAPIVersion identify the orphan PVC manifest carried by an
	// imported leaf inside its reconstructed ManifestCheckpoint (the dataRef target, see importDataBinding).
	kindPersistentVolumeClaim = "PersistentVolumeClaim"
	corePVCAPIVersion         = "v1"
)

var (
	csiVolumeSnapshotGVK = schema.GroupVersionKind{
		Group:   snapshotpkg.CSISnapshotGroup,
		Version: snapshotpkg.CSISnapshotVersion,
		Kind:    snapshotpkg.KindVolumeSnapshot,
	}
	csiVolumeSnapshotContentGVK = schema.GroupVersionKind{
		Group:   snapshotpkg.CSISnapshotGroup,
		Version: snapshotpkg.CSISnapshotVersion,
		Kind:    snapshotpkg.KindVolumeSnapshotContent,
	}
)

// Controller binds import-mode extended VolumeSnapshots to their materialized SnapshotContent.
type Controller struct {
	client.Client
	APIReader client.Reader
}

// AddToManager registers the import VolumeSnapshot binder. The watch is guarded by RESTMapping so a
// not-yet-installed VolumeSnapshot CRD (e.g. envtest without the extended-VS fork) degrades to "no
// controller" rather than failing manager startup; capture/domain paths are unaffected.
func AddToManager(mgr ctrl.Manager) error {
	if mapper := mgr.GetRESTMapper(); mapper != nil {
		if _, err := mapper.RESTMapping(csiVolumeSnapshotGVK.GroupKind(), csiVolumeSnapshotGVK.Version); err != nil {
			ctrl.Log.WithName("volumesnapshot-import").Info(
				"VolumeSnapshot import binder skipped (GVK not RESTMappable yet)",
				"gvk", csiVolumeSnapshotGVK.String(), "reason", err.Error())
			return nil
		}
	}
	vs := &unstructured.Unstructured{}
	vs.SetGroupVersionKind(csiVolumeSnapshotGVK)
	return ctrl.NewControllerManagedBy(mgr).
		For(vs, builder.WithPredicates(importVolumeSnapshotPredicate())).
		Named("volumesnapshot-import").
		Complete(&Controller{Client: mgr.GetClient(), APIReader: mgr.GetAPIReader()})
}

// importVolumeSnapshotPredicate restricts the controller to extended VolumeSnapshots in import mode
// (spec.mode: Import). Capture VolumeSnapshots (persistentVolumeClaimName) and plain pre-provisioned
// ones (volumeSnapshotContentName) are ignored — those are not ours to bind.
func importVolumeSnapshotPredicate() predicate.Predicate {
	return predicate.NewPredicateFuncs(func(o client.Object) bool {
		u, ok := o.(*unstructured.Unstructured)
		if !ok {
			return false
		}
		return isImportModeVolumeSnapshot(u)
	})
}

// isImportModeVolumeSnapshot reports whether an extended VolumeSnapshot is in IMPORT mode, signalled by
// the unified enum spec.mode: Import (parity with every other state-snapshotter snapshot kind; the fork
// CRD hosts the field). The owning DataImport is not named here; it is found by reverse-lookup
// (DataImport.spec.snapshotRef).
func isImportModeVolumeSnapshot(u *unstructured.Unstructured) bool {
	mode, _, _ := unstructured.NestedString(u.Object, "spec", "mode")
	return mode == string(storagev1alpha1.SnapshotModeImport)
}

func (r *Controller) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx).WithValues("volumeSnapshot", req.NamespacedName)

	vs := &unstructured.Unstructured{}
	vs.SetGroupVersionKind(csiVolumeSnapshotGVK)
	if err := r.Get(ctx, req.NamespacedName, vs); err != nil {
		if errors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	if !vs.GetDeletionTimestamp().IsZero() {
		// Import VS deleted before its content was bound: best-effort delete the ownerless reconstructed
		// ManifestCheckpoint (per-CR upload creates it ownerless; once content is bound it is adopted + GC'd
		// with the content). Mirrors the namespace Snapshot orchestrator's pre-bind cleanup.
		if contentName, _, _ := unstructured.NestedString(vs.Object, "status", "boundSnapshotContentName"); contentName == "" {
			if err := usecase.DeleteReconstructedManifestCheckpoint(ctx, r.Client, vs.GetUID()); err != nil {
				logger.Error(err, "Failed to delete reconstructed ManifestCheckpoint for deleted import VolumeSnapshot")
			}
		}
		return ctrl.Result{}, nil
	}
	if !isImportModeVolumeSnapshot(vs) {
		return ctrl.Result{}, nil
	}

	// A child content belongs to its parent content. A standalone root has no parent: the generic
	// binder creates its content and anchors it on a root ObjectKeeper. Wait for that binding rather
	// than waiting for a parent that will never exist or creating a competing root content here.
	parentContent, pending, err := controllercommon.ResolveParentSnapshotContent(ctx, r.Client, vs)
	if err != nil {
		return ctrl.Result{}, err
	}
	if pending {
		return ctrl.Result{RequeueAfter: importPollInterval}, nil
	}
	var ownerRef metav1.OwnerReference
	if parentContent != nil {
		ownerRef = controllercommon.SnapshotContentOwnerReference(parentContent)
	}

	contentName, _, _ := unstructured.NestedString(vs.Object, "status", "boundSnapshotContentName")
	if contentName == "" {
		if parentContent == nil {
			return ctrl.Result{RequeueAfter: importPollInterval}, nil
		}
		contentName = snapshotbinding.StableContentName(vs.GetName(), vs.GetUID())
		content := &storagev1alpha1.SnapshotContent{
			Name:            contentName,
			OwnerReferences: []metav1.OwnerReference{ownerRef},
			// snapshotRef points back at this extended VolumeSnapshot (the binding subject that sets
			// status.boundSnapshotContentName on this content), enabling the restore handshake.
			Spec: controllercommon.NewSnapshotContentSpec(
				controllercommon.ChildContentDeletionPolicy(parentContent),
				controllercommon.SnapshotSubjectRefFromObject(vs),
			),
		}
		if cErr := r.Create(ctx, content); cErr != nil && !errors.IsAlreadyExists(cErr) {
			return ctrl.Result{}, cErr
		}
		if bErr := r.bindBoundSnapshotContentName(ctx, req.NamespacedName, contentName); bErr != nil {
			return ctrl.Result{}, bErr
		}
		logger.Info("Materialized import SnapshotContent for extended VolumeSnapshot", "name", contentName)
		return ctrl.Result{RequeueAfter: controllercommon.RequeueAfterWrite}, nil
	}

	content := &storagev1alpha1.SnapshotContent{}
	if cErr := r.Get(ctx, client.ObjectKey{Name: contentName}, content); cErr != nil {
		return ctrl.Result{}, cErr
	}
	if parentContent != nil {
		changed, err := controllercommon.EnsureLifecycleOwnerRef(ctx, r.Client, content, ownerRef)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("ensure owner of imported SnapshotContent %s: %w", contentName, err)
		}
		if changed {
			return ctrl.Result{RequeueAfter: controllercommon.RequeueAfterWrite}, nil
		}
	}

	// Manifest leg moved to the SnapshotContentController aggregator (INV-CONTENT-WRITER-1):
	// the aggregator is the single writer of status.manifestCheckpointName
	// (projecting the reconstructed checkpoint name keyed to the VS UID once the per-CR upload endpoint has
	// created it). This controller no longer publishes it; it still waits for the checkpoint to exist and to
	// go Ready below, because it recovers the orphan PVC manifest from the checkpoint chunks for the dataRef.
	mcpName := usecase.ReconstructedManifestCheckpointName(vs.GetUID(), "")
	mcp := &ssv1alpha1.ManifestCheckpoint{}
	if mErr := r.Get(ctx, client.ObjectKey{Name: mcpName}, mcp); mErr != nil {
		if errors.IsNotFound(mErr) {
			return ctrl.Result{RequeueAfter: importPollInterval}, nil
		}
		return ctrl.Result{}, mErr
	}

	// Reverse-lookup the DataImport that materializes this leaf's data leg: the import marker carries no
	// name; DataImport.spec.snapshotRef points back at this VolumeSnapshot. Exactly one is required (>=2 is
	// fail-closed; none means d8 has not created it yet — poll).
	di, treason, tmsg, lErr := controllercommon.FindDataImportForLeaf(ctx, r.Client, vs)
	if lErr != nil {
		return ctrl.Result{}, lErr
	}
	if treason != "" {
		if sErr := r.setVolumeSnapshotError(ctx, req.NamespacedName, tmsg); sErr != nil {
			return ctrl.Result{}, sErr
		}
		return ctrl.Result{}, nil
	}
	if di == nil {
		// "No DataImport" has two opposite meanings and only one of them is "wait". Before the import
		// completes d8 may not have created it yet. But a DataImport is reaped by its own idle TTL once it
		// is done, so "no DataImport, content already carrying its data leg" is the PERMANENT end state of
		// an imported leaf. Returning a requeue here unconditionally (as this branch used to) made that end
		// state cost ~12 reconciles/min per leaf forever, each listing DataImports, while the export mirror
		// — the only thing that carries a later content-side correction onto the VS that d8 reads — never
		// ran again. Which of the two states we are in is decided by the content alone, so hand over to the
		// mirror: it polls while the content has published nothing and settles once it has.
		//
		// Everything skipped in between needs the DataImport only to resolve and bind the VSC. Once the
		// content carries the data leg that binding is done and durable: the VSC Retain policy and its
		// volumeSnapshotRef back-ref are spec fields written at bind time (and the aggregator keeps up the
		// Retain/ownerRef handoff), and status.sourceRef must have been published too, since the aggregator
		// cannot have built content.status.data without it.
		return r.mirrorPublishedContentData(ctx, req.NamespacedName, contentName)
	}

	// Data leg: resolve the DataImport's produced VolumeSnapshotContent and bind it.
	vscName, ready, terminalMsg := r.resolveDataImportArtifact(di)
	if terminalMsg != "" {
		// Non-retryable import fault (e.g. a non-VolumeSnapshotContent artifact). Surface it on the VS
		// status.error (operator-visible; the forked snapshot-controller skips these VS so it is ours to
		// write) and stop polling instead of requeueing forever silently.
		if sErr := r.setVolumeSnapshotError(ctx, req.NamespacedName, terminalMsg); sErr != nil {
			return ctrl.Result{}, sErr
		}
		return ctrl.Result{}, nil
	}
	if !ready {
		// The artifact is not there yet — but the DataImport's own status may already say it never will
		// (its spec.ttl idle window elapsed, or it failed). Surface that cause on the VolumeSnapshot the
		// operator is looking at, instead of leaving it silently pending while the explanation sits on
		// another object. status.error is free-form text, not a reason, so this adds no state.
		//
		// UNLIKE the terminal branches above, keep polling: a stalled import does not close this node —
		// the client may create another DataImport for the same VolumeSnapshot, and nothing here watches
		// DataImport, so stopping would leave the retry unnoticed until an unrelated event arrives.
		//
		// Being recoverable is also what makes this cause the only one here that must be TAKEN BACK, and
		// what bounds when it may be stated at all:
		//   - a leaf whose content already carries its data leg is not waiting for an import at all — its
		//     artifact is durable — so no import may describe it as stuck. Same gate as the aggregator's
		//     (projectContentDataLegFromDataImport reports its cause only while the content has no data);
		//   - with nothing to report, whatever stands there is stale and is removed. Nothing else would remove
		//     it: the path that succeeds does not touch status.error, so a leaf that recovered through a fresh
		//     DataImport would keep advising the operator to create the DataImport they have just created. And
		//     it is not only this controller's own cause that arriving here refutes — the ambiguity and
		//     unsupported-artifact faults are both decided ABOVE, so being here disproves them too. The one
		//     diagnosis kept is the checkpoint-manifest fault, decided below; see clearRefutedImportError.
		//
		// Exactly one of the two writes runs per pass, and each writes only when it changes something, so a
		// steady state — stalled or recovered — is not patched again.
		stalled := ""
		if content.Status.Data == nil {
			stalled = controllercommon.ImportStalledMessage(di)
		}
		if stalled == "" {
			if cErr := r.clearRefutedImportError(ctx, req.NamespacedName); cErr != nil {
				return ctrl.Result{}, cErr
			}
			return ctrl.Result{RequeueAfter: importPollInterval}, nil
		}
		if sErr := r.setVolumeSnapshotError(ctx, req.NamespacedName, stalled); sErr != nil {
			return ctrl.Result{}, sErr
		}
		return ctrl.Result{RequeueAfter: importPollInterval}, nil
	}
	if rErr := r.forceVolumeSnapshotContentRetain(ctx, vscName); rErr != nil {
		return ctrl.Result{}, rErr
	}

	// The dataRef must target the orphan PVC the leaf carries (recovered from the reconstructed
	// ManifestCheckpoint), not the VolumeSnapshot — otherwise the restore compiler cannot bind the PVC
	// to its snapshot and emits a data-less PVC. See importSnapshotSourceRef. The recovered PVC is published
	// as the VS status.sourceRef that the aggregator's native-CSI data-leg projection reads.
	//
	// Resolve the PVC only once the checkpoint is Ready: ReconstructManifestCheckpoint writes its chunks
	// and flips Ready in one status update, so a not-yet-Ready (or cache-stale, empty status.chunks)
	// checkpoint is still materializing — poll like the other pending import legs instead of hard-failing
	// the PVC lookup.
	if !meta.IsStatusConditionTrue(mcp.Status.Conditions, ssv1alpha1.ManifestCheckpointConditionTypeReady) {
		return ctrl.Result{RequeueAfter: importPollInterval}, nil
	}
	pvc, pvcTerminal, pvcErr := r.resolveImportedOrphanPVC(ctx, mcp)
	if pvcErr != nil {
		return ctrl.Result{}, pvcErr
	}
	if pvcTerminal != "" {
		// Deterministic manifest fault (no PVC, multiple PVCs, or unreadable chunk content): retrying
		// will not help. Surface it on the VS status.error (as for non-retryable DataImport artifacts)
		// and stop instead of looping forever.
		if sErr := r.setVolumeSnapshotError(ctx, req.NamespacedName, pvcTerminal); sErr != nil {
			return ctrl.Result{}, sErr
		}
		return ctrl.Result{}, nil
	}

	// Wire the imported VSC's spec.volumeSnapshotRef back to this VS so the pair is a CSI-valid bound
	// snapshot BEFORE announcing readiness on the VS status. Without the back-ref the external-provisioner
	// rejects PVC restores from this VS with "snapshot not bound" (the orphan-PVC restore leg).
	if bErr := r.ensureVolumeSnapshotContentBoundRef(ctx, vscName, req.NamespacedName); bErr != nil {
		return ctrl.Result{}, bErr
	}

	// Legacy CSI binding on the VS so it reads as a bound, ready snapshot pointing at the imported VSC. The
	// aggregator's native-CSI data-leg projection keys off status.boundVolumeSnapshotContentName, so this
	// must be set for it to publish content.status.data.
	if lErr := r.setLegacyVolumeSnapshotBound(ctx, req.NamespacedName, vscName); lErr != nil {
		return ctrl.Result{}, lErr
	}

	// Data-leg CONTENT write moved to the SnapshotContentController aggregator (INV-CONTENT-WRITER-1):
	// the aggregator is the single writer of content.status.data.
	// For a native-CSI VolumeSnapshot it builds the {captured PVC source, bound VSC} binding from
	// status.sourceRef + status.boundVolumeSnapshotContentName and performs the enrich +
	// Retain/ownerRef handoff + publish itself. This controller therefore publishes the recovered orphan PVC
	// as status.sourceRef — the import twin of the foundation domain reconciler's capture-time
	// snapshotSource — instead of writing the content, which fixes the native-CSI branch requeueing forever
	// on an empty snapshotSource for imports.
	if sErr := r.publishVolumeSnapshotSource(ctx, req.NamespacedName, pvc); sErr != nil {
		return ctrl.Result{}, sErr
	}

	return r.mirrorPublishedContentData(ctx, req.NamespacedName, contentName)
}

// mirrorPublishedContentData re-reads the bound SnapshotContent and mirrors its aggregator-published
// status.data onto the extended VS top-level status.data for d8 export/consumption (byte-identical wire
// shape to the domain data-leaf mirror genericbinder.mirrorDataToLeaf), so d8 resolves the imported leaf's
// captured-volume descriptor (source + artifact + volume metadata) from the namespaced VolumeSnapshot
// alone, without touching the cluster-scoped SnapshotContent. The copy is verbatim: the aggregator
// publishes the whole descriptor including storageClassName (which it takes from
// DataImport.spec.storageParams.storageClassName on import), so this controller adds nothing of its own.
//
// It is the single exit of Reconcile for BOTH the just-bound leg and the DataImport-less steady state of a
// finished import, so the two cannot drift apart. A content that has not published its data leg yet is the
// normal converging case: poll, since neither DataImport nor SnapshotContent is watched here.
func (r *Controller) mirrorPublishedContentData(ctx context.Context, key client.ObjectKey, contentName string) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	content := &storagev1alpha1.SnapshotContent{}
	if cErr := r.Get(ctx, client.ObjectKey{Name: contentName}, content); cErr != nil {
		return ctrl.Result{}, cErr
	}
	if content.Status.Data == nil {
		return ctrl.Result{RequeueAfter: importPollInterval}, nil
	}
	// The leaf owns its durable artifact now, so an import complaint standing on it is spent: an idle-TTL
	// message survived the attempt it described, and the attempt that replaced it succeeded. This is the exit
	// the recovering leaf actually takes — a retry that WORKS never comes back through the pending branch
	// that could otherwise take the message back — and it is also where the DataImport-less steady state
	// lands, so a leaf whose stalled import was retried and reaped is cleaned up too. The removal keeps a
	// checkpoint-manifest fault (see clearRefutedImportError) and writes only when there is something to
	// remove, so neither that diagnosis nor the settled leaf below is written again.
	if cErr := r.clearRefutedImportError(ctx, key); cErr != nil {
		return ctrl.Result{}, cErr
	}
	if mErr := r.mirrorDataToImportVolumeSnapshot(ctx, key, *content.Status.Data); mErr != nil {
		// The content was already confirmed present above, so mirrorDataToImportVolumeSnapshot's own
		// NotFound can only be the reconciled VolumeSnapshot itself vanishing mid-reconcile: swallow it
		// (standard "object gone, nothing to do"), don't error-requeue. Any other failure (real Patch/
		// schema rejection) still requeues so a wire-shape drift fails loud, matching the genericbinder path.
		if !errors.IsNotFound(mErr) {
			logger.Error(mErr, "Failed to mirror data binding to import VolumeSnapshot status")
			return ctrl.Result{}, mErr
		}
		logger.V(1).Info("Import VolumeSnapshot not found while mirroring data; skipping", "volumeSnapshot", key)
	}
	return ctrl.Result{}, nil
}

// resolveDataImportArtifact reads the (reverse-looked-up) DataImport's produced VolumeSnapshotContent
// name. The three outcomes are distinguished:
//   - ready=true: a VolumeSnapshotContent artifact has been produced (vscName set);
//   - terminalMessage != "": a non-retryable fault — the DataImport produced a non-VSC artifact (e.g. a
//     PersistentVolume / Detach), which the extended-VS legacy binding cannot represent;
//   - otherwise (pending): the DataImport has not produced its artifact yet — poll.
//
// Pure function (the DataImport is already fetched by the reverse-lookup), so it is unit-testable directly.
func (r *Controller) resolveDataImportArtifact(di *unstructured.Unstructured) (vscName string, ready bool, terminalMessage string) {
	kind, _, _ := unstructured.NestedString(di.Object, "status", "data", "artifactRef", "kind")
	name, _, _ := unstructured.NestedString(di.Object, "status", "data", "artifactRef", "name")
	if name == "" {
		// Artifact not produced yet (kind may be set early, but without a name there is nothing to bind).
		return "", false, ""
	}
	if kind != snapshotpkg.KindVolumeSnapshotContent {
		return "", false, fmt.Sprintf(
			"DataImport %s/%s produced a %q data artifact; extended VolumeSnapshot import binding supports %s only",
			di.GetNamespace(), di.GetName(), kind, snapshotpkg.KindVolumeSnapshotContent)
	}
	return name, true, ""
}

// mirrorDataToImportVolumeSnapshot writes the self-contained data binding onto the extended VolumeSnapshot's
// top-level status.data (source + artifact + volume metadata) under an optimistic-lock merge patch (D4a).
// It mirrors the SAME binding just published onto the backing SnapshotContent, via the shared
// snapshotcontent.SnapshotDataBindingToUnstructuredMap, so the wire shape is byte-identical to the domain
// data-leaf mirror (genericbinder.mirrorDataToLeaf); d8 then resolves the imported leaf's captured-volume
// descriptor from the namespaced VolumeSnapshot alone. The binding is copied verbatim — including
// storageClassName, which the aggregator (the single writer of content.status.data) fills from
// DataImport.spec.storageParams.storageClassName on the import leg, matching the domain import path. The
// forked snapshot-controller skips import VS, so status.data is ours to own. Idempotent: re-reads and
// short-circuits when status.data already equals the desired block.
func (r *Controller) mirrorDataToImportVolumeSnapshot(ctx context.Context, key client.ObjectKey, binding storagev1alpha1.SnapshotDataBinding) error {
	desired := snapshotcontent.SnapshotDataBindingToUnstructuredMap(&binding)
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		vs := &unstructured.Unstructured{}
		vs.SetGroupVersionKind(csiVolumeSnapshotGVK)
		if err := r.Get(ctx, key, vs); err != nil {
			return err
		}
		if cur, found, _ := unstructured.NestedMap(vs.Object, "status", "data"); found && reflect.DeepEqual(cur, desired) {
			return nil
		}
		base := vs.DeepCopy()
		if err := unstructured.SetNestedMap(vs.Object, desired, "status", "data"); err != nil {
			return err
		}
		return r.Status().Patch(ctx, vs, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
	})
}

// setVolumeSnapshotError records an import fault on the VolumeSnapshot status.error (message + time) under
// an optimistic-lock merge patch (D4a). These VS are skipped by the forked snapshot-controller, so
// status.error is ours to own. Most callers report a terminal fault; the stalled-DataImport caller reports a
// cause that can still be retried — status.error is free-form operator-facing text, so it carries either
// without claiming a state.
//
// It writes only when the message actually changes, which is what keeps the timestamp it stamps from turning
// a repeated cause into a status rewrite on every poll.
func (r *Controller) setVolumeSnapshotError(ctx context.Context, key client.ObjectKey, message string) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		vs := &unstructured.Unstructured{}
		vs.SetGroupVersionKind(csiVolumeSnapshotGVK)
		if err := r.Get(ctx, key, vs); err != nil {
			return err
		}
		cur, _, _ := unstructured.NestedString(vs.Object, "status", "error", "message")
		if cur == message {
			return nil
		}
		base := vs.DeepCopy()
		if err := unstructured.SetNestedField(vs.Object, message, "status", "error", "message"); err != nil {
			return err
		}
		if err := unstructured.SetNestedField(vs.Object, time.Now().UTC().Format(time.RFC3339), "status", "error", "time"); err != nil {
			return err
		}
		return r.Status().Patch(ctx, vs, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
	})
}

// clearRefutedImportError removes a status.error message that the state observed on THIS pass has refuted.
// It is what makes the diagnoses this controller writes correctable at all: nothing else ever removed one,
// while status.error is defined as cleared once the error is resolved, and the console shows its text to the
// user — a message outliving its cause has an operator repairing something that already works.
//
// Both callers sit past the point where three of the four causes are decided, so reaching either one is
// itself the refutation:
//   - the ambiguity fault (two DataImports claiming this leaf) is decided above; getting here means exactly
//     one was resolved;
//   - the unsupported-artifact fault (a produced artifact the legacy binding cannot represent) is decided
//     above; getting here means the artifact is absent or bound;
//   - this controller's own stalled-import cause is recomputed by the caller, which calls this only when
//     there is no such cause to state — a replacement import is under way, or the leaf is already published.
//
// The exception is the checkpoint-manifest fault, which is decided BELOW the pending branch: while a
// replacement import converges — the whole length of a transfer — control keeps passing through that branch
// with such a message standing and nothing in scope that could re-derive it. Wiping it there would leave the
// leaf reading healthy-but-waiting and let an operator spend an entire upload to be told the same thing
// again, since a new import cannot mend a checkpoint.
//
// The published-leg caller keeps that same exception rather than clearing unconditionally. A published data
// leg does prove the manifests resolved ONCE — it is built from the recovered PVC this controller publishes
// after the resolve — but the message may describe the checkpoint as it is NOW: chunks can be lost after
// publication, and the restore path still needs those manifests. One rule for both callers, and it errs
// towards keeping a diagnosis that may still be true rather than towards silence.
//
// It is also a no-op when there is nothing to remove, and that is not an optimization: both callers run on
// every polling pass, so patching unconditionally would rewrite the status of a settled leaf forever. A
// VolumeSnapshot that disappeared mid-reconcile is likewise nothing to clean up.
func (r *Controller) clearRefutedImportError(ctx context.Context, key client.ObjectKey) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		vs := &unstructured.Unstructured{}
		vs.SetGroupVersionKind(csiVolumeSnapshotGVK)
		if err := r.Get(ctx, key, vs); err != nil {
			if errors.IsNotFound(err) {
				return nil
			}
			return err
		}
		current, found, _ := unstructured.NestedString(vs.Object, "status", "error", "message")
		if !found || current == "" || isCheckpointManifestFault(current) {
			return nil
		}
		base := vs.DeepCopy()
		unstructured.RemoveNestedField(vs.Object, "status", "error")
		return r.Status().Patch(ctx, vs, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
	})
}

// importSnapshotSourceRef builds the captured-source ref for the imported orphan-PVC leaf. It targets the
// orphan PVC the leaf carries (recovered from the reconstructed ManifestCheckpoint), NOT the VolumeSnapshot
// handle: the restore compiler matches a captured PVC manifest to its dataRef by the PVC identity/UID
// (transform.FindDataBindingForPVC), so a VolumeSnapshot-targeted source would never match and the PVC
// would be emitted data-less (contract violation). It is published as the VS status.sourceRef, from which the
// aggregator's native-CSI data-leg projection (volumeSnapshotOwnerSource) builds the {source PVC, bound VSC}
// binding — mirroring the capture path (the foundation domain reconciler's snapshotSource), keeping both
// paths' dataRef source identical.
func importSnapshotSourceRef(pvc *unstructured.Unstructured) storagev1alpha1.SnapshotSubjectRef {
	return storagev1alpha1.SnapshotSubjectRef{
		APIVersion: pvc.GetAPIVersion(),
		Kind:       pvc.GetKind(),
		Namespace:  pvc.GetNamespace(),
		Name:       pvc.GetName(),
		UID:        pvc.GetUID(),
	}
}

// publishVolumeSnapshotSource writes the recovered orphan-PVC source onto the import VolumeSnapshot's
// status.sourceRef under an optimistic-lock merge patch (D4a). The aggregator's native-CSI data-leg
// projection reads this (with status.boundVolumeSnapshotContentName) to build + publish content.status.data
// — the import twin of the foundation domain reconciler's capture-time snapshotSource. The forked
// snapshot-controller skips import VS, so status.sourceRef is ours to own. Idempotent: re-reads and
// short-circuits when it already matches the desired ref.
func (r *Controller) publishVolumeSnapshotSource(ctx context.Context, key client.ObjectKey, pvc *unstructured.Unstructured) error {
	ref := importSnapshotSourceRef(pvc)
	desired := map[string]interface{}{
		"apiVersion": ref.APIVersion,
		"kind":       ref.Kind,
		"namespace":  ref.Namespace,
		"name":       ref.Name,
		"uid":        string(ref.UID),
	}
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		vs := &unstructured.Unstructured{}
		vs.SetGroupVersionKind(csiVolumeSnapshotGVK)
		if err := r.Get(ctx, key, vs); err != nil {
			return err
		}
		if cur, found, _ := unstructured.NestedMap(vs.Object, "status", "sourceRef"); found && reflect.DeepEqual(cur, desired) {
			return nil
		}
		base := vs.DeepCopy()
		if err := unstructured.SetNestedMap(vs.Object, desired, "status", "sourceRef"); err != nil {
			return err
		}
		return r.Status().Patch(ctx, vs, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
	})
}

// resolveImportedOrphanPVC recovers the single orphan PVC manifest the leaf carries, decoding the
// reconstructed ManifestCheckpoint the import upload produced (the leaf's own manifest leg). The
// published dataRef must target this PVC so the restore compiler can bind it to its VolumeSnapshot
// dataSourceRef; see importDataBinding. APIReader is used (not the cached client): ManifestCheckpoint
// chunks are internal-only and not watched.
//
// The three outcomes mirror resolveDataImportArtifact:
//   - pvc != nil: the single orphan PVC was recovered;
//   - terminalMessage != "": a deterministic, non-retryable manifest fault (no PVC, multiple PVCs, or
//     unreadable/corrupt chunk content) — the caller records it on the VS status.error and stops;
//   - err != nil: a transient API read failure — the caller requeues.
func (r *Controller) resolveImportedOrphanPVC(ctx context.Context, mcp *ssv1alpha1.ManifestCheckpoint) (pvc *unstructured.Unstructured, terminalMessage string, err error) {
	objects, lErr := usecase.CollectReconstructedManifestObjects(ctx, r.APIReader, mcp)
	if lErr != nil {
		if stderrors.Is(lErr, usecase.ErrCorruptManifestChunk) {
			// Bad stored bytes (base64/gzip/JSON/checksum): retrying the same chunk cannot succeed.
			return nil, fmt.Sprintf(checkpointManifestUnreadableFormat, mcp.GetName(), lErr), nil
		}
		// Chunk fetch failure (any API/network error): transient, requeue.
		return nil, "", fmt.Errorf("load imported leaf manifests from %s: %w", mcp.GetName(), lErr)
	}
	for i := range objects {
		if objects[i].GetKind() != kindPersistentVolumeClaim || objects[i].GetAPIVersion() != corePVCAPIVersion {
			continue
		}
		if pvc != nil {
			return nil, fmt.Sprintf(checkpointManifestMultiplePVCFormat, mcp.GetName()), nil
		}
		obj := objects[i]
		pvc = &obj
	}
	if pvc == nil {
		return nil, fmt.Sprintf(checkpointManifestNoPVCFormat, mcp.GetName()), nil
	}
	return pvc, "", nil
}

// The three faults of the reconstructed checkpoint's MANIFESTS, each stated exactly once here so that the
// producer above and the recogniser below cannot describe different sentences. They are the only diagnoses
// this controller writes that reaching a later polling pass does NOT refute — see clearRefutedImportError.
const (
	checkpointManifestUnreadableFormat  = "imported orphan-PVC leaf checkpoint %s is unreadable: %v"
	checkpointManifestMultiplePVCFormat = "imported orphan-PVC leaf checkpoint %s carries more than one PersistentVolumeClaim"
	checkpointManifestNoPVCFormat       = "imported orphan-PVC leaf checkpoint %s carries no PersistentVolumeClaim manifest"
)

// checkpointManifestFaultREs recognise exactly what the three formats above produce.
var checkpointManifestFaultREs = []*regexp.Regexp{
	literalFormatRE(checkpointManifestUnreadableFormat),
	literalFormatRE(checkpointManifestMultiplePVCFormat),
	literalFormatRE(checkpointManifestNoPVCFormat),
}

// isCheckpointManifestFault reports whether a status.error message is one of the checkpoint-manifest faults.
// It is decided from the message because that is the only thing a later pass has: the fault is diagnosed
// further down Reconcile than the branch that revisits status.error, so by the time that branch runs the
// object states the diagnosis and nothing else does.
func isCheckpointManifestFault(message string) bool {
	for _, re := range checkpointManifestFaultREs {
		if re.MatchString(message) {
			return true
		}
	}
	return false
}

// literalFormatRE turns a printf format into a pattern that accepts what that format produces and nothing
// else: every literal segment is required verbatim and each verb becomes a wildcard, because a checkpoint
// name or a wrapped error is whatever the object says it is. Deriving the pattern from the format is the
// point — a hand-written one would be a second copy of the sentence, free to age out of step with the first.
// A format using a verb outside formatVerbRE would leave that verb in the literal text and stop matching;
// add it there rather than writing a pattern by hand.
func literalFormatRE(format string) *regexp.Regexp {
	segments := formatVerbRE.Split(format, -1)
	for i, segment := range segments {
		segments[i] = regexp.QuoteMeta(segment)
	}
	return regexp.MustCompile(`(?s)^` + strings.Join(segments, `.*`) + `$`)
}

// formatVerbRE matches the printf verbs the messages above use.
var formatVerbRE = regexp.MustCompile(`%[svqd]`)

// bindBoundSnapshotContentName writes the extended status.boundSnapshotContentName onto the VS under an
// optimistic-lock merge patch (D4a), then verifies it persisted: on an upstream (non-fork) VolumeSnapshot
// CRD the API server silently prunes this unknown field, so fail loud rather than leaving an unbindable VS.
func (r *Controller) bindBoundSnapshotContentName(ctx context.Context, key client.ObjectKey, contentName string) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		vs := &unstructured.Unstructured{}
		vs.SetGroupVersionKind(csiVolumeSnapshotGVK)
		if err := r.Get(ctx, key, vs); err != nil {
			return err
		}
		cur, _, _ := unstructured.NestedString(vs.Object, "status", "boundSnapshotContentName")
		if cur == contentName {
			return nil
		}
		base := vs.DeepCopy()
		if err := unstructured.SetNestedField(vs.Object, contentName, "status", "boundSnapshotContentName"); err != nil {
			return err
		}
		if err := r.Status().Patch(ctx, vs, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
			return err
		}
		persisted, _, perr := unstructured.NestedString(vs.Object, "status", "boundSnapshotContentName")
		if perr != nil {
			return fmt.Errorf("read back VolumeSnapshot %s boundSnapshotContentName: %w", key, perr)
		}
		if persisted != contentName {
			return fmt.Errorf("VolumeSnapshot %s status.boundSnapshotContentName did not persist (got %q, want %q): install the storage-foundation extended-VS fork (status.boundSnapshotContentName)",
				key, persisted, contentName)
		}
		return nil
	})
}

// setLegacyVolumeSnapshotBound writes the native CSI status (boundVolumeSnapshotContentName + readyToUse)
// so the imported VS behaves like a bound, ready snapshot of the imported VSC. The forked snapshot-controller
// does not reconcile import-marker VolumeSnapshots, so these fields are ours to own (D4a patch).
func (r *Controller) setLegacyVolumeSnapshotBound(ctx context.Context, key client.ObjectKey, vscName string) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		vs := &unstructured.Unstructured{}
		vs.SetGroupVersionKind(csiVolumeSnapshotGVK)
		if err := r.Get(ctx, key, vs); err != nil {
			return err
		}
		curBound, _, _ := unstructured.NestedString(vs.Object, "status", "boundVolumeSnapshotContentName")
		curReady, _, _ := unstructured.NestedBool(vs.Object, "status", "readyToUse")
		if curBound == vscName && curReady {
			return nil
		}
		base := vs.DeepCopy()
		if err := unstructured.SetNestedField(vs.Object, vscName, "status", "boundVolumeSnapshotContentName"); err != nil {
			return err
		}
		if err := unstructured.SetNestedField(vs.Object, true, "status", "readyToUse"); err != nil {
			return err
		}
		return r.Status().Patch(ctx, vs, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
	})
}

// ensureVolumeSnapshotContentBoundRef sets the imported VSC's spec.volumeSnapshotRef back to the importing
// VolumeSnapshot (name/namespace/uid). The CSI external-provisioner only accepts a VolumeSnapshot as a PVC
// restore source when its bound VolumeSnapshotContent points back at it (a valid statically-bound pair);
// DataImport produces the VSC with an empty volumeSnapshotRef, so wiring the back-ref is ours — the spec
// counterpart of the status binding in setLegacyVolumeSnapshotBound. Idempotent under optimistic retry.
func (r *Controller) ensureVolumeSnapshotContentBoundRef(ctx context.Context, vscName string, vsKey client.ObjectKey) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		vs := &unstructured.Unstructured{}
		vs.SetGroupVersionKind(csiVolumeSnapshotGVK)
		if err := r.Get(ctx, vsKey, vs); err != nil {
			return err
		}
		vsUID := string(vs.GetUID())

		vsc := &unstructured.Unstructured{}
		vsc.SetGroupVersionKind(csiVolumeSnapshotContentGVK)
		if err := r.Get(ctx, client.ObjectKey{Name: vscName}, vsc); err != nil {
			return err
		}
		curName, _, _ := unstructured.NestedString(vsc.Object, "spec", "volumeSnapshotRef", "name")
		curNS, _, _ := unstructured.NestedString(vsc.Object, "spec", "volumeSnapshotRef", "namespace")
		curUID, _, _ := unstructured.NestedString(vsc.Object, "spec", "volumeSnapshotRef", "uid")
		if curName == vsKey.Name && curNS == vsKey.Namespace && curUID == vsUID {
			return nil
		}
		base := vsc.DeepCopy()
		ref := map[string]interface{}{
			"apiVersion": csiVolumeSnapshotGVK.GroupVersion().String(),
			"kind":       csiVolumeSnapshotGVK.Kind,
			"name":       vsKey.Name,
			"namespace":  vsKey.Namespace,
			"uid":        vsUID,
		}
		if err := unstructured.SetNestedMap(vsc.Object, ref, "spec", "volumeSnapshotRef"); err != nil {
			return err
		}
		return r.Patch(ctx, vsc, client.MergeFrom(base))
	})
}

// forceVolumeSnapshotContentRetain patches the bound VSC spec.deletionPolicy to Retain so deleting the
// per-run VolumeSnapshot/DataImport cannot drop the durable artifact before SnapshotContent owns it.
func (r *Controller) forceVolumeSnapshotContentRetain(ctx context.Context, vscName string) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		vsc := &unstructured.Unstructured{}
		vsc.SetGroupVersionKind(csiVolumeSnapshotContentGVK)
		if err := r.Get(ctx, client.ObjectKey{Name: vscName}, vsc); err != nil {
			return err
		}
		policy, _, _ := unstructured.NestedString(vsc.Object, "spec", "deletionPolicy")
		if policy == vscRetainPolicy {
			return nil
		}
		base := vsc.DeepCopy()
		if err := unstructured.SetNestedField(vsc.Object, vscRetainPolicy, "spec", "deletionPolicy"); err != nil {
			return err
		}
		return r.Patch(ctx, vsc, client.MergeFrom(base))
	})
}
