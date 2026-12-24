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
	stderrors "errors"
	"fmt"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	storagev1alpha1 "github.com/deckhouse/state-snapshotter/api/storage/v1alpha1"
	"github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/internal/usecase"
	volumecaptureuc "github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/internal/usecase/volumecapture"
	"github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/pkg/csdregistry"
	"github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/pkg/namespacemanifest"
	snapshotpkg "github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/pkg/snapshot"
	"github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/pkg/snapshotgraphregistry"
	vcpkg "github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/pkg/volumecapture"
	"github.com/deckhouse/state-snapshotter/pkg/snapshotsdk"
)

// captureSDK constructs the in-process capture SDK the namespace root drives — the SAME SDK external/demo
// domains use ("dogfooding"). Mirrors the demo controllers' capture() helper
// (snapshotsdk.New(client, apiReader, NewStorageFoundationProvider(client))). The root is an aggregator
// whose manifest leg spans objects its children also capture, so it wires the subresource REST client
// (WithSubresourceREST) the ManifestExclude capability needs: reconcileNamespaceManifestLeg computes the
// subtree exclude set via sdk.SubtreeManifestIdentities (the fail-closed subtree-manifest-identities
// endpoint) instead of an in-reconciler archive read.
func (r *SnapshotReconciler) captureSDK() snapshotsdk.CaptureSDK {
	return snapshotsdk.New(r.Client, r.APIReader, snapshotsdk.NewStorageFoundationProvider(r.Client), snapshotsdk.WithSubresourceREST(r.SubresourceREST))
}

// reconcileNamespaceCapture drives the namespace-root capture through the snapshotsdk recipe
// (content-free flip). It replaces the bespoke create-content + parent_graph + reconcileCaptureN2a path:
// the generic binder (which now watches the root — see unifiedbootstrap.DomainCaptureSnapshotKinds) is the
// SOLE SnapshotContent creator/binder/Ready-mirror, while the root only PLANS via the SDK and drives its
// own residual/orphan + manifest legs.
//
// Recipe (mirrors demo/virtualmachinesnapshot_controller.go, adapted for the aggregator root whose
// manifest leg is subtree-gated and therefore runs AFTER the content is bound):
//  1. PublishSnapshotSource (the captured Namespace) — d8-cli import-mode recreation.
//  2. planNamespaceChildren -> EnsureChildren (create/adopt + ADDITIVE publish of childrenSnapshotRefs).
//  3. Residual/orphan PVC wave (root-owned), CONTENT-FREE and BEFORE barrier 1 ("late Planned"): create
//     CSI VolumeSnapshots for uncovered PVCs and publish their leaves onto childrenSnapshotRefs, so the
//     FULL child set (domain + orphan) is enumerated before its membership is frozen. The excluded record
//     is completed here too: the PVCs and namespace objects left out for the exclude label.
//  4. DomainCaptureStatus Planned (barrier 1) — freezes that full child set and enables main-side
//     leg/edge/status projection. The claim-gated binder may already have created and bound the eager
//     SnapshotContent shell while the planning waves were running.
//  5. Resolve the eagerly owned content (requeue if binding has not landed yet).
//  6. Orphan child-content linking (post-bind): materialize + link each orphan PVC's child volume node.
//  7. Manifest-exclude leg: EnsureManifestCapture(base namespace allowlist − subtree already captured).
//  8. DomainCaptureStatus Finished (barrier 2) once the manifest leg is captured
//     (CoreCaptureOutcome==Captured).
//
// PIT freeze ("Late Planned"): once a node is Planned, the plan is frozen and the set is not recomputed.
// steps 1-5 (plan + enumerate + freeze the declared child set) run ONLY before barrier 1
// (namespaceDomainPrePlanned — phase absent/Planning). Once the node is past Planned the composition is
// frozen, so this reconciler stops re-planning entirely and drives only the post-bind legs (6-8); a
// top-level source object added after Planned is deliberately NOT enumerated. This removes the accidental
// re-plan self-heal — a declared child CR deleted after Planned is NOT recreated and instead surfaces as
// terminal ChildSnapshotLost (see lost_children.go / detectLostDomainChildrenPrePlanned). Post-Planned
// convergence is driven by the self-requeuing manifest leg and the child/content watches, not by re-planning.
func (r *SnapshotReconciler) reconcileNamespaceCapture(
	ctx context.Context,
	nsSnap *storagev1alpha1.Snapshot,
	ns *corev1.Namespace,
) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	key := types.NamespacedName{Namespace: nsSnap.Namespace, Name: nsSnap.Name}
	adapter := NewNamespaceSnapshotAdapter(nsSnap)
	sdk := r.captureSDK()

	// Steps 1-5 plan and freeze the child set: run them only before barrier 1. Past Planned the set is
	// frozen (PIT cycle) and re-planning is skipped — see the method doc. On the first pass the node is
	// still pre-Planned, so this block runs, ends at DomainCaptureStatus Planned, and falls through to the post-bind legs
	// below in the same reconcile.
	if namespaceDomainPrePlanned(nsSnap) {
		// 1. Publish the captured live source (the Namespace) into status.sourceRef.
		if err := sdk.PublishSnapshotSource(ctx, adapter, snapshotsdk.SnapshotSource{
			APIVersion: "v1",
			Kind:       "Namespace",
			Name:       nsSnap.Namespace,
			UID:        ns.UID,
		}); err != nil {
			return ctrl.Result{}, err
		}

		// 2. Plan the domain child graph (pure planner: builds ChildSpecs, no creation, no status writes).
		mappings, err := csdregistry.EligibleResourceSnapshotMappings(ctx, r.snapshotReader(), r.Mgr.GetRESTMapper())
		if err != nil {
			return ctrl.Result{}, err
		}
		plan, err := r.planNamespaceChildren(ctx, nsSnap, mappings)
		if err != nil {
			// A hard planning error (e.g. source list, coverage read): degrade Ready and requeue.
			// The eager binder may already have created/bound the SnapshotContent shell, but status projection
			// and steady-state Ready remain gated on phase>=Planned here — no dual-writer. (A source-list
			// Forbidden is not an error here: planNamespaceChildren folds it into the non-terminal Forbidden
			// outcome, handled below via the not-AllPlanned requeue.)
			if perr := r.patchSnapshotNotReadyLocal(ctx, key, snapshotpkg.ReasonGraphPlanningFailed, err.Error()); perr != nil {
				return ctrl.Result{}, perr
			}
			return ctrl.Result{}, err
		}
		if plan.outcome == namespaceChildrenTerminal {
			// Terminal child-graph failure: route it through DomainCaptureStatus Failed (terminal SINK), not a
			// bare Ready patch. The root content is created + bound EAGERLY (pre-Planned, genericbinder), so
			// the content->Snapshot Ready mirror is already live for the root; a Ready-only write would
			// ping-pong with the mirror's non-terminal content view (mirror overwrites, this gate re-asserts).
			// With phase=Failed the mirror bubbles the SAME reason/message (ownerDomainCaptureFailed), so both
			// writers agree and the terminal is stable at any timing. The local Ready patch below only
			// fast-surfaces the value the mirror converges to in the same pass.
			if ferr := sdk.DomainCaptureStatus(adapter).
				Phase(snapshotsdk.PhaseFailed).
				Reason(snapshotsdk.Reason(plan.reason)).
				Message(plan.message).
				Apply(ctx); ferr != nil {
				return ctrl.Result{}, ferr
			}
			if perr := r.patchSnapshotNotReadyLocal(ctx, key, plan.reason, plan.message); perr != nil {
				return ctrl.Result{}, perr
			}
			return ctrl.Result{}, nil
		}

		// 3. Create/adopt the planned children and publish their refs. Publication is ADDITIVE (union): the
		//   residual/orphan VolumeSnapshot wave co-writes childrenSnapshotRefs and must be preserved.
		if err := sdk.EnsureChildren(ctx, adapter, plan.desired, plan.excluded); err != nil {
			return ctrl.Result{}, err
		}
		// A weight layer is still pending (or a mapped source kind is RBAC-forbidden): the graph is not fully
		// planned. Requeue on the child-graph poll cadence (child watches are the primary wake-up). Unbounded
		// by design — a child may stay pending for hours; never a deadline.
		if plan.outcome != namespaceChildrenAllPlanned {
			logger.V(1).Info("namespace child graph not fully planned; requeue", "reason", plan.reason, "message", plan.message)
			return ctrl.Result{RequeueAfter: snapshotChildGraphPollInterval}, nil
		}

		// 4. Residual/orphan PVC wave (root-owned), CONTENT-FREE and BEFORE barrier 1 ("late Planned"): create
		//    the CSI VolumeSnapshots for uncovered PVCs and declare them as REGULAR domain children via the SDK
		//   EnsureChildren. Each orphan VolumeSnapshot is a standard
		//   domain snapshot now (adopted + planned by the storage-foundation VolumeSnapshot domain
		//   controller): its content shell is created + bound by the generic binder and ALL its content status
		//    (data, manifestCheckpointName, childrenSnapshotContentRefs, Ready) is projected by the aggregator —
		//    the namespace domain writes NO SnapshotContent (INV-CONTENT-WRITER-1 STRICT). Running the
		//    enumeration before Planned means the FULL child set (domain children + orphan VolumeSnapshots)
		//    is present when main projects the root's immutable child-edge set, so no orphan child is missed.
		//    The same pass completes the excluded record with the label drops of the PVC and manifest legs,
		//    so barrier 1 freezes it together with the child set.
		if res, err := r.ensureOrphanVolumeSnapshotsPrePlanned(ctx, nsSnap, adapter, sdk, plan.excluded); err != nil {
			return ctrl.Result{}, err
		} else if res.Requeue || res.RequeueAfter > 0 {
			return res, nil
		}
		// Re-read so the orphan leaves just published on childrenSnapshotRefs are observed downstream.
		if err := r.snapshotReader().Get(ctx, key, nsSnap); err != nil {
			return ctrl.Result{}, err
		}

		// 5. Barrier 1 (phase=Planned): freezes the full child set and enables main-side leg/edge/status
		//    projection into the root SnapshotContent shell, which may already be created and bound.
		if err := sdk.DomainCaptureStatus(adapter).Phase(snapshotsdk.PhasePlanned).Apply(ctx); err != nil {
			return ctrl.Result{}, err
		}
	}

	// A Failed root is a terminal SINK (phaseCanAdvance never leaves Failed): planning never resumes and
	// the post-bind legs below must not start/continue capture work (namespace MCR, barrier-2 outcome) for
	// a failed point-in-time capture. The content->Snapshot mirror keeps Ready in sync off the bubbled
	// phase=Failed reason/message; there is nothing left to drive, so stop without a requeue.
	if adapter.GetDomainCaptureState().Phase == storagev1alpha1.SnapshotCapturePhaseFailed {
		return ctrl.Result{}, nil
	}

	// 6. Resolve the generic binder's eagerly owned SnapshotContent shell; if create/bind has not been
	//    observed yet, wait before the linking/manifest legs that read it.
	if nsSnap.Status.BoundSnapshotContentName == "" {
		return ctrl.Result{RequeueAfter: 500 * time.Millisecond}, nil
	}
	content := &storagev1alpha1.SnapshotContent{}
	if err := r.Client.Get(ctx, client.ObjectKey{Name: nsSnap.Status.BoundSnapshotContentName}, content); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{RequeueAfter: 500 * time.Millisecond}, nil
		}
		return ctrl.Result{}, err
	}

	// The root's commonController.manifestCaptured leg latch (the signal the per-namespace capture-RBAC hook
	// (040) reads to drop the transient wide-read RoleBinding) is owned solely by main: the aggregator's
	// capture-leg lifecycle eager-inits it to false and latches it true after the root MCP handoff is durable,
	// then reaps the root MCR — the namespace-root Snapshot is a domain-capture kind (main.go dogfooding), so
	// reconcileOwnerCaptureLegs runs for its bound content (main-owned commonController). The
	// root reconciler no longer stamps the latch itself (single-writer per sub-structure).

	// Refresh the root so main's commonController latch and any concurrent SDK status writes are observed by
	// the manifest-leg gate and the barrier-2 outcome switch below. The orphan VolumeSnapshots are ordinary
	// domain children now: the binder creates + binds their content and the aggregator projects their status
	// (data from the bound VSC, manifestCheckpointName from the VS domain's MCR, Ready mirror), and their
	// content edges are linked into the root's childrenSnapshotContentRefs by the aggregator — no snapshot-side
	// orphan content-materialization step remains.
	if err := r.snapshotReader().Get(ctx, key, nsSnap); err != nil {
		return ctrl.Result{}, err
	}

	// The manifest leg has failed for good, or waits for the manifests of a child that never come: there is
	// nothing to poll for, and a change of Ready starts a new reconcile. Ready and its reason are written by the
	// core and are not copied into the domain phase. Other terminal reasons can be left from the planning above.
	if !manifestLegCaptured(nsSnap) {
		switch adapter.ReadyReason() {
		case snapshotpkg.ReasonManifestCheckpointFailed, snapshotpkg.ReasonChildrenFailed, storagev1alpha1.ReasonChildSnapshotLost:
			return ctrl.Result{}, nil
		}
	}

	// 7. Manifest-exclude leg: base namespace allowlist minus the subtree already captured by descendants,
	//    published via the SDK MCR. Main chases the published manifestCaptureRequestName -> MCP -> handoff and
	//    latches commonController.manifestCaptured.
	if res, err := r.reconcileNamespaceManifestLeg(ctx, nsSnap, content, adapter, sdk); err != nil {
		return ctrl.Result{}, err
	} else if res.Requeue || res.RequeueAfter > 0 {
		return res, nil
	}

	// 8. Barrier 2: the manifest leg is captured. Confirm consistency (phase=Finished) or surface a
	//    terminal capture failure the core latches produced (mirrors the demo VM aggregator switch).
	switch outcome := snapshotsdk.CoreCaptureOutcome(adapter); outcome.Outcome {
	case snapshotsdk.CaptureOutcomeFailed:
		return ctrl.Result{}, sdk.DomainCaptureStatus(adapter).
			Phase(snapshotsdk.PhaseFailed).
			Reason(snapshotsdk.Reason(outcome.Reason)).
			Message(outcome.Message).
			Apply(ctx)
	case snapshotsdk.CaptureOutcomeCaptured:
		return ctrl.Result{}, sdk.DomainCaptureStatus(adapter).Phase(snapshotsdk.PhaseFinished).Apply(ctx)
	default:
		return ctrl.Result{RequeueAfter: 500 * time.Millisecond}, nil
	}
}

// ensureOrphanVolumeSnapshotsPrePlanned runs the root residual/orphan PVC volume wave BEFORE barrier 1
// (Planned), without writing the root SnapshotContent. The claim-gated generic binder may already have
// eagerly created and bound the root content shell, but capture legs and the immutable child-edge set are
// not projected until Planned. This wave creates CSI VolumeSnapshots for uncovered PVCs and declares them
// as REGULAR domain children (via the SDK EnsureChildren), so the full child set is enumerated before that
// projection freezes it ("late Planned"). The orphan VolumeSnapshot is a standard domain snapshot from here
// on: it is adopted + planned by the storage-foundation VolumeSnapshot domain controller, its content is
// created + bound by the generic binder, and its content status is projected by the aggregator
// — the namespace domain writes no SnapshotContent.
//
// The wave also completes the root's excluded record, which barrier 1 freezes with the child set: to the
// domain planning pass's drops (excluded) it adds the uncovered PVCs this wave leaves out for the exclude
// label, and the namespace objects the manifest leg will leave out for it (rootLabelExcludedManifestRefs).
// The manifest leg itself is planned only after barrier 1, so its label drops are determined here, from a
// sweep of the namespace, and then subtracted from its targets.
//
// The wave is gated on all declared domain children being Ready so the subtree-covered PVC UID set (read
// from each descendant's bound content) is complete — a PVC a domain child covers is never momentarily
// treated as orphan. While the gate is closed, or while coverage is transiently unavailable (a child not
// created/bound yet), it requeues on the child-graph poll cadence. A duplicate covered PVC UID is a
// terminal invalid-plan failure; with no bound root content yet to carry it, it is surfaced on the
// Snapshot's own Ready. The namespace sweep runs only past that gate, so it is done once per capture rather
// than on every pending pass.
func (r *SnapshotReconciler) ensureOrphanVolumeSnapshotsPrePlanned(
	ctx context.Context,
	nsSnap *storagev1alpha1.Snapshot,
	adapter NamespaceSnapshotAdapter,
	sdk snapshotsdk.CaptureSDK,
	excluded []storagev1alpha1.ExcludedObjectRef,
) (ctrl.Result, error) {
	var targets []vcpkg.Target
	var pvcExcluded []storagev1alpha1.ExcludedObjectRef
	if volumecaptureuc.IsResidualRootPVCCaptureScope(nsSnap, nil) {
		// The gate exists to guarantee the subtree-covered PVC UID set is COMPLETE before residual
		// enumeration, so a PVC a domain child subtree covers is never momentarily mis-classified as orphan.
		// That set is derived only from the COVERAGE-PROVIDING domain children — NOT from the orphan wave's
		// own CSI VolumeSnapshot output (each orphan VS covers only its own already-residual PVC and is
		// re-adopted idempotently). Gating on the orphan VS children too would (a) needlessly serialize
		// Planned behind every orphan becoming fully Ready and (b) let a single stuck orphan VS wedge the
		// whole root capture pre-Planned. So exclude CSI VolumeSnapshot refs from the readiness gate (they are
		// still enumerated into coverage by CollectSubtreeCoveredPVCUIDs, which self-heals via re-adoption).
		coverageChildren := nonOrphanCSIVolumeSnapshotChildRefs(nsSnap.Status.ChildrenSnapshotRefs)
		ready, pending, err := r.allDeclaredDomainChildSnapshotsReady(ctx, nsSnap.Namespace, coverageChildren)
		if err != nil {
			return ctrl.Result{}, err
		}
		if !ready {
			log.FromContext(ctx).V(1).Info("deferring orphan PVC volume wave until domain children are Ready", "pending", summarizePendingChildren(pending))
			return ctrl.Result{RequeueAfter: snapshotChildGraphPollInterval}, nil
		}
		dataBearing, dbErr := r.dataBearingKindFunc()
		if dbErr != nil {
			// Registry not built yet: requeue (fail-closed, never enumerate residuals with an empty coverage set).
			return ctrl.Result{RequeueAfter: snapshotChildGraphPollInterval}, nil
		}
		targets, pvcExcluded, err = volumecaptureuc.ListResidualRootPVCTargets(ctx, r.Client, nsSnap, dataBearing)
		if err != nil {
			key := types.NamespacedName{Namespace: nsSnap.Namespace, Name: nsSnap.Name}
			if stderrors.Is(err, volumecaptureuc.ErrDuplicateCoveredPVCUID) {
				return ctrl.Result{}, r.patchSnapshotNotReadyLocal(ctx, key, "DuplicateCoveredPVCUID", err.Error())
			}
			// Transient (a child not created/bound yet, PVC list): requeue on the child-graph poll cadence.
			return ctrl.Result{RequeueAfter: snapshotChildGraphPollInterval}, nil
		}
	}
	manifestExcluded, res, err := r.rootLabelExcludedManifestRefs(ctx, nsSnap, adapter, sdk)
	if err != nil {
		return ctrl.Result{}, err
	}
	if res.Requeue || res.RequeueAfter > 0 {
		return res, nil
	}
	all := make([]storagev1alpha1.ExcludedObjectRef, 0, len(excluded)+len(pvcExcluded)+len(manifestExcluded))
	all = append(all, excluded...)
	all = append(all, pvcExcluded...)
	all = append(all, manifestExcluded...)
	// ensureOrphanPVCVolumeSnapshots creates the CSI VolumeSnapshots and declares them as regular domain
	// children (EnsureChildren) together with the complete excluded record, routing any terminal
	// VolumeSnapshotClass failure onto the Snapshot's own Ready (failOrphanCaptureTerminal) — pre-Planned
	// there is no bound root content to carry it.
	if err := r.ensureOrphanPVCVolumeSnapshots(ctx, nsSnap, adapter, sdk, all, targets); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// rootLabelExcludedManifestRefs sweeps the root's target namespace once, at planning time, for the objects
// the manifest leg will leave out because they carry the exclude label (usecase.RootLabelExcludedManifestRefs).
// It holds the same preconditions as the manifest leg's own sweep and requeues while one is not met: the
// snapshot-kind registry (otherwise our own machinery would be taken for user objects), the per-namespace
// capture RBAC, and a complete listing. An unreadable type fails closed like the manifest leg does — a
// frozen record missing its objects could not be completed later — and is reported through the same
// domain message and Warning Event, in phase Planning.
func (r *SnapshotReconciler) rootLabelExcludedManifestRefs(
	ctx context.Context,
	nsSnap *storagev1alpha1.Snapshot,
	adapter NamespaceSnapshotAdapter,
	sdk snapshotsdk.CaptureSDK,
) ([]storagev1alpha1.ExcludedObjectRef, ctrl.Result, error) {
	if r.Dynamic == nil || r.Discovery == nil {
		return nil, ctrl.Result{}, fmt.Errorf("snapshot reconciler: Dynamic/Discovery client is nil")
	}
	snapshotKinds, skErr := r.buildSnapshotMachineryGVKs()
	if skErr != nil {
		return nil, ctrl.Result{RequeueAfter: 2 * time.Second}, nil
	}
	if allowed, sarErr := r.namespaceCaptureRBACReady(ctx, nsSnap.Namespace); sarErr != nil {
		return nil, ctrl.Result{}, sarErr
	} else if !allowed {
		return nil, ctrl.Result{RequeueAfter: 500 * time.Millisecond}, nil
	}
	refs, unreadable, err := usecase.RootLabelExcludedManifestRefs(ctx, r.Dynamic, r.Discovery, nsSnap, snapshotKinds)
	if err != nil {
		if isTransientCaptureTargetError(err) {
			return nil, ctrl.Result{RequeueAfter: 500 * time.Millisecond}, nil
		}
		return nil, ctrl.Result{}, err
	}
	if len(unreadable) > 0 {
		if err := r.reportUnreadableNamespacePlanAt(ctx, nsSnap, adapter, sdk, snapshotsdk.PhasePlanning, unreadable); err != nil {
			return nil, ctrl.Result{}, err
		}
		return nil, ctrl.Result{RequeueAfter: 500 * time.Millisecond}, nil
	}
	return refs, ctrl.Result{}, nil
}

// nonOrphanCSIVolumeSnapshotChildRefs drops the root's own orphan-wave output (CSI VolumeSnapshot children)
// from a child-ref slice, leaving only the coverage-providing domain children. Used to gate the residual
// wave on coverage completeness WITHOUT waiting on (or wedging behind) the orphan VolumeSnapshots the wave
// itself produces (see ensureOrphanVolumeSnapshotsPrePlanned).
func nonOrphanCSIVolumeSnapshotChildRefs(refs []storagev1alpha1.SnapshotChildRef) []storagev1alpha1.SnapshotChildRef {
	out := make([]storagev1alpha1.SnapshotChildRef, 0, len(refs))
	for _, ref := range refs {
		if ref.APIVersion == snapshotpkg.CSISnapshotAPIVersion && ref.Kind == snapshotpkg.KindVolumeSnapshot {
			continue
		}
		out = append(out, ref)
	}
	return out
}

// reconcileNamespaceManifestLeg ensures the root namespace manifest MCR via the SDK, using the
// base-minus-subtree exclude computation: the subtree exclude set comes from the fail-closed
// subtree-manifest-identities endpoint (sdk.SubtreeManifestIdentities, which enforces the subtree-persisted
// wave barrier server-side), and BuildRootNamespaceManifestCaptureTargets subtracts it (plus the root's own
// residual PVCs) from the namespace allowlist base. It returns a non-requeuing result ONLY once the
// manifest leg is captured (commonController.manifestCaptured latched by main), so the caller proceeds to
// barrier 2.
func (r *SnapshotReconciler) reconcileNamespaceManifestLeg(
	ctx context.Context,
	nsSnap *storagev1alpha1.Snapshot,
	content *storagev1alpha1.SnapshotContent,
	adapter NamespaceSnapshotAdapter,
	sdk snapshotsdk.CaptureSDK,
) (ctrl.Result, error) {
	// Manifest leg already captured: nothing to plan (skip the costly namespace list). The SDK's
	// EnsureManifestCapture is itself suppressed by the same latch, but short-circuiting here avoids the
	// full-namespace discovery listing on every steady-state reconcile.
	if manifestLegCaptured(nsSnap) {
		return ctrl.Result{}, nil
	}
	// Two reasons not to plan, and they are not the same fact — hence the three-valued decision rather than
	// !ManifestCaptureNeeded, which collapses them:
	//
	//   - Suppressed: the leg is planned (its MCR name is published) so the point-in-time plan is frozen —
	//     do NOT re-list the live namespace or recompute spec.targets. This (not just the captured latch
	//     above) is what keeps the root off the API server between MCR creation and the captured latch, and
	//     it means the root never re-declares a shifted set to EnsureManifestCapture (so it never trips the
	//     drift signal). The idempotent name-publish inside EnsureManifestCapture already made it durable.
	//   - WaitDeclaration: the core has not declared the leg yet (it declares it once this root is bound and
	//     past Planned), or this root's captureState was replaced and the core is restoring it from the
	//     published checkpoint. Planning now would be wasted work at best; the SDK would refuse to create
	//     the request anyway.
	//
	// Both requeue, but the log line says which one, because "the plan is frozen" and "the core has not
	// spoken yet" look identical in a status and lead to very different debugging.
	switch snapshotsdk.ManifestCaptureDecision(adapter) {
	case snapshotsdk.CaptureLegSuppressed:
		return ctrl.Result{RequeueAfter: 500 * time.Millisecond}, nil
	case snapshotsdk.CaptureLegWaitDeclaration:
		log.FromContext(ctx).V(1).Info("manifest leg not declared by the core yet; not planning the namespace manifest capture",
			"snapshot", nsSnap.Namespace+"/"+nsSnap.Name)
		return ctrl.Result{RequeueAfter: 500 * time.Millisecond}, nil
	case snapshotsdk.CaptureLegPlan:
	}
	if r.Dynamic == nil || r.Discovery == nil {
		return ctrl.Result{}, fmt.Errorf("snapshot reconciler: Dynamic/Discovery client is nil")
	}
	snapshotKinds, skErr := r.buildSnapshotMachineryGVKs()
	if skErr != nil {
		// Fail-closed: the live snapshot-kind registry (mechanism-1 dedup) is not built yet. Planning now
		// would risk capturing our own snapshot machinery, so requeue without building targets.
		return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
	}
	// RBAC gate before the (single) full namespace list: the per-namespace capture RoleBinding propagates
	// asynchronously, so a SelfSubjectAccessReview (same authorizer as the list) confirms readability first.
	if allowed, sarErr := r.namespaceCaptureRBACReady(ctx, nsSnap.Namespace); sarErr != nil {
		return ctrl.Result{}, sarErr
	} else if !allowed {
		return ctrl.Result{RequeueAfter: 500 * time.Millisecond}, nil
	}
	dataBearing, dbErr := r.dataBearingKindFunc()
	if dbErr != nil {
		// Registry not built yet (same fail-closed contract as buildSnapshotMachineryGVKs above): requeue.
		return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
	}
	// Subtree manifest-exclude set: the union of object identities already captured across the DIRECT
	// children's bound-content subtrees, computed by the fail-closed subtree-manifest-identities service
	// endpoint (SDK self-call). While the subtree is not fully persisted (a child has not bound its content,
	// or a descendant ManifestCheckpoint is not Ready -> 409) it returns ErrSubtreeIdentitiesPending:
	// requeue, never build a partial exclude — this is the wave barrier the in-reconciler archive read used
	// to enforce, now owned server-side. A childless root short-circuits to an empty set with no self-call.
	subtreeExclude, err := sdk.SubtreeManifestIdentities(ctx, adapter)
	if err != nil {
		if stderrors.Is(err, snapshotsdk.ErrSubtreeIdentitiesPending) {
			return ctrl.Result{RequeueAfter: 500 * time.Millisecond}, nil
		}
		return ctrl.Result{}, err
	}
	targets, unreadable, err := usecase.BuildRootNamespaceManifestCaptureTargets(ctx, r.Dynamic, r.Discovery, r.Client, nsSnap, content.Name, snapshotKinds, dataBearing, subtreeExclude)
	if err != nil {
		// Transient child-graph state (children still binding, orphan coverage not computable yet): requeue
		// like ChildrenPending, do NOT fail capture. The subtree readiness barrier is enforced by the
		// endpoint above; what remains here is the root's own residual/orphan coverage walk.
		if stderrors.Is(err, volumecaptureuc.ErrSubtreeDataRefsPending) ||
			stderrors.Is(err, usecase.ErrRunGraphChildNotBound) ||
			stderrors.Is(err, usecase.ErrRunGraphChildSnapshotNotFound) ||
			stderrors.Is(err, snapshotgraphregistry.ErrGraphRegistryNotReady) ||
			isTransientCaptureTargetError(err) {
			return ctrl.Result{RequeueAfter: 500 * time.Millisecond}, nil
		}
		// Terminal capture failures. Surfaced via the same failCapture bridge the bespoke path used (the
		// root content has no manifestCheckpointName yet, so it cannot express the failure itself).
		if stderrors.Is(err, volumecaptureuc.ErrDuplicateCoveredPVCUID) {
			return r.failCapture(ctx, nsSnap, content, "DuplicateCoveredPVCUID", err.Error())
		}
		return r.failCapture(ctx, nsSnap, content, "ListFailed", fmt.Sprintf("build capture targets: %v", err))
	}
	if len(unreadable) > 0 {
		// Incomplete plan (Forbidden/partial discovery): fail-closed — do NOT build a partial MCR. The
		// binder mirrors the bound content's (still-pending) Ready; requeue until the types become readable.
		// Publish WHICH types are unreadable through observable channels OUTSIDE the Ready writer discipline
		// (the ns domain must not co-write the core-owned Ready), so the stuck reason is not buried in logs.
		if err := r.reportUnreadableNamespacePlan(ctx, nsSnap, adapter, sdk, unreadable); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: 500 * time.Millisecond}, nil
	}
	// Plan is readable: clear any stale unreadable diagnostic this leg published on a prior pass so the
	// domain message does not keep claiming "incomplete" while capture progresses.
	if err := r.clearUnreadableNamespacePlanDiagnostic(ctx, nsSnap, adapter, sdk); err != nil {
		return ctrl.Result{}, err
	}
	if err := sdk.EnsureManifestCapture(ctx, adapter, snapshotsdk.ManifestCaptureSpec{Targets: namespaceSDKManifestTargets(targets)}); err != nil {
		// A namespace snapshot is point-in-time: if the MCR was created on a prior pass whose name-publish
		// failed and the live namespace shifted before this retry, EnsureManifestCapture adopts the frozen MCR
		// (republishes its name) and signals ErrManifestTargetsDrift. For the root that is expected — the first
		// plan wins — so ignore it and requeue; the name is now published, so the gate above short-circuits
		// the next pass. (Non-drift errors still propagate.)
		if stderrors.Is(err, snapshotsdk.ErrManifestTargetsDrift) {
			return ctrl.Result{RequeueAfter: 500 * time.Millisecond}, nil
		}
		return ctrl.Result{}, err
	}
	// MCR published: the binder chases manifestCaptureRequestName -> MCP -> content ManifestsReady, and main's
	// capture-leg lifecycle latches commonController.manifestCaptured after the MCP handoff is durable (then
	// reaps the root MCR). Requeue until that latch flips (which short-circuits above).
	return ctrl.Result{RequeueAfter: 500 * time.Millisecond}, nil
}

// eventReasonNamespacePlanUnreadable is the Warning Event reason emitted on the root Snapshot when the
// namespace manifest plan is fail-closed on unreadable resource types (Forbidden / partial discovery).
const eventReasonNamespacePlanUnreadable = "NamespacePlanUnreadable"

// maxReportedUnreadableGVRs caps how many unreadable resource types are listed verbatim in the diagnostic
// message/Event (the rest are summarized as a count) so a broad discovery/RBAC gap cannot produce an
// unbounded status message or Event body.
const maxReportedUnreadableGVRs = 10

// unreadableNamespacePlanMessagePrefix opens every unreadable-plan diagnostic. It is a stable sentinel so
// the manifest leg can recognize (and clear) its OWN prior diagnostic once the plan recovers, without
// clobbering a domain message written by anything else.
const unreadableNamespacePlanMessagePrefix = "namespace manifest plan is incomplete:"

// reportUnreadableNamespacePlan publishes the fail-closed "namespace manifest plan is incomplete"
// diagnosis when BuildRootNamespaceManifestCaptureTargets reports unreadable resource types. It is
// observability ONLY: it never builds a partial MCR (the caller already returned before EnsureManifestCapture)
// and never writes the core-owned Ready condition (writer discipline — the ns domain must not
// co-write Ready; the binder still mirrors the bound content's pending Ready). The diagnosis flows through
// two channels that sit OUTSIDE that discipline:
//
//   - the DOMAIN-owned status field captureState.domainSpecificController.message (via the SDK
//     DomainCaptureStatus same-phase Planned path, which preserves the phase), so the stuck reason is visible in
//     `kubectl get snapshot -o yaml` and survives across reconciles;
//   - a Warning Event (reason NamespacePlanUnreadable) on the root Snapshot.
//
// Both fire only when the unreadable set CHANGES versus the already-published domain message, so the 500ms
// fail-closed requeue does not flood Events or churn the status. (The former Ready=False/NamespaceCaptureIncomplete
// surface was intentionally removed from the reason catalog; this restores the observability without
// resurrecting a domain-authored Ready reason.)
func (r *SnapshotReconciler) reportUnreadableNamespacePlan(
	ctx context.Context,
	nsSnap *storagev1alpha1.Snapshot,
	adapter NamespaceSnapshotAdapter,
	sdk snapshotsdk.CaptureSDK,
	unreadable []schema.GroupVersionResource,
) error {
	return r.reportUnreadableNamespacePlanAt(ctx, nsSnap, adapter, sdk, snapshotsdk.PhasePlanned, unreadable)
}

// reportUnreadableNamespacePlanAt is reportUnreadableNamespacePlan in a given phase: Planned for the
// manifest leg, Planning for the planning-time sweep of the label-excluded objects
// (rootLabelExcludedManifestRefs), which runs before barrier 1. Barrier 1 clears the message.
func (r *SnapshotReconciler) reportUnreadableNamespacePlanAt(
	ctx context.Context,
	nsSnap *storagev1alpha1.Snapshot,
	adapter NamespaceSnapshotAdapter,
	sdk snapshotsdk.CaptureSDK,
	phase snapshotsdk.Phase,
	unreadable []schema.GroupVersionResource,
) error {
	message := formatUnreadableNamespacePlan(unreadable)
	previous := ""
	if cs := nsSnap.Status.CaptureState; cs != nil && cs.DomainSpecificController != nil {
		previous = cs.DomainSpecificController.Message
	}
	if previous == message {
		// Same unreadable set already published: neither re-emit the Event nor re-patch the status.
		return nil
	}
	// Persist to the domain-owned status FIRST, then emit the Event only on success. If the status patch
	// fails the reconcile errors out with the message still unpublished, so the retry re-enters this path
	// and re-attempts the patch — but no premature Event was emitted. Once the message is durable the
	// unchanged-message gate above suppresses any re-emission on subsequent reconciles.
	// Keep the caller's phase and only refresh the message (same-phase DomainCaptureStatus Apply): the
	// manifest-leg diagnostic runs after barrier 1 and must never regress to Planning.
	if err := sdk.DomainCaptureStatus(adapter).
		Phase(phase).
		Message(message).
		Apply(ctx); err != nil {
		return err
	}
	if r.Recorder != nil {
		r.Recorder.Eventf(nsSnap, nil, corev1.EventTypeWarning, eventReasonNamespacePlanUnreadable, "CaptureNamespace", "%s", message)
	}
	return nil
}

// clearUnreadableNamespacePlanDiagnostic clears the domain message IFF it currently carries this leg's own
// unreadable-plan diagnostic (matched by the sentinel prefix). It runs on the readable path so a recovered
// plan (the previously-unreadable types became readable) does not leave a stale "incomplete" message in
// captureState.domainSpecificController.message while capture actively progresses. It is a no-op when the
// message is empty or was authored by something else, and is idempotent (DomainCaptureStatus does not
// write when the triple is unchanged).
func (r *SnapshotReconciler) clearUnreadableNamespacePlanDiagnostic(
	ctx context.Context,
	nsSnap *storagev1alpha1.Snapshot,
	adapter NamespaceSnapshotAdapter,
	sdk snapshotsdk.CaptureSDK,
) error {
	cs := nsSnap.Status.CaptureState
	if cs == nil || cs.DomainSpecificController == nil {
		return nil
	}
	if !strings.HasPrefix(cs.DomainSpecificController.Message, unreadableNamespacePlanMessagePrefix) {
		return nil
	}
	return sdk.DomainCaptureStatus(adapter).
		Phase(snapshotsdk.PhasePlanned).
		Message("").
		Apply(ctx)
}

// formatUnreadableNamespacePlan renders the unreadable resource types into a stable, capped human message
// ("group/version/resource" each, sorted; first maxReportedUnreadableGVRs verbatim, then a "(+N more)" tail).
func formatUnreadableNamespacePlan(unreadable []schema.GroupVersionResource) string {
	names := make([]string, 0, len(unreadable))
	for _, gvr := range unreadable {
		names = append(names, gvr.String())
	}
	sort.Strings(names)
	shown := names
	suffix := ""
	if len(names) > maxReportedUnreadableGVRs {
		shown = names[:maxReportedUnreadableGVRs]
		suffix = fmt.Sprintf(" (+%d more)", len(names)-maxReportedUnreadableGVRs)
	}
	return fmt.Sprintf("%s %d resource type(s) are not readable (fail-closed, no partial capture): %s%s",
		unreadableNamespacePlanMessagePrefix, len(unreadable), strings.Join(shown, ", "), suffix)
}

// manifestLegCaptured reports whether the root's core-owned manifest leg latch
// (captureState.commonController.manifestCaptured) is true.
func manifestLegCaptured(nsSnap *storagev1alpha1.Snapshot) bool {
	cs := nsSnap.Status.CaptureState
	return cs != nil && cs.CommonController != nil &&
		cs.CommonController.ManifestCaptured != nil && *cs.CommonController.ManifestCaptured
}

// namespaceSDKManifestTargets converts the in-reconciler manifest targets (namespacemanifest.ManifestTarget)
// to the SDK's base target set (snapshotsdk.ManifestTarget == ssv1alpha1.ManifestTarget). Namespace is
// implicit (the MCR's own namespace), so only apiVersion/kind/name are carried.
func namespaceSDKManifestTargets(targets []namespacemanifest.ManifestTarget) []snapshotsdk.ManifestTarget {
	out := make([]snapshotsdk.ManifestTarget, 0, len(targets))
	for _, t := range targets {
		out = append(out, snapshotsdk.ManifestTarget{
			APIVersion: t.APIVersion,
			Kind:       t.Kind,
			Name:       t.Name,
		})
	}
	return out
}
