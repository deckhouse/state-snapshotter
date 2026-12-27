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
	stderrors "errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/retry"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	storagev1alpha1 "github.com/deckhouse/state-snapshotter/api/storage/v1alpha1"
	ssv1alpha1 "github.com/deckhouse/state-snapshotter/api/v1alpha1"
	"github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/internal/controllers/manifestcapture"
	controllercommon "github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/internal/controllers/snaphelpers"
	"github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/internal/usecase"
	"github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/pkg/config"
	"github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/pkg/snapshot"
	"github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/pkg/unifiedbootstrap"
	vcpkg "github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/pkg/volumecapture"
)

// SnapshotContentController reconciles generic XxxxSnapshotContent resources.
//
// Architectural boundary: SnapshotContentController is a result aggregator and
// lifecycle controller, not a domain planner/executor. It does not decide what
// must be captured and does not create domain execution requests such as MCR,
// VCR, DataExport, or VolumeSnapshot requests. Snapshot/domain controllers own
// planning and request creation because only they know the domain model.
//
// This controller manages the lifecycle and aggregate result of SnapshotContent:
// - Manages finalizers (protection from manual deletion)
// - Reads existing manifest/data result objects and aggregates Ready
// - Publishes SnapshotContent.status fields (MCP/data refs and child content refs)
// - Handles deletion (cascade finalizers removal)
// - Does NOT create SnapshotContent (that's GenericSnapshotBinderController's responsibility)
//
// Architecture:
// - Uses dynamic client for low-level get/list operations
// - Converts to typed SnapshotContentLike interface for business logic
// - Centralized conditions management through pkg/snapshot/conditions
// - Manages finalizers through pkg/snapshot/finalizers (to be implemented)
type SnapshotContentController struct {
	client.Client
	APIReader      client.Reader // Required: for reading resources directly from API server
	Recorder       events.EventRecorder
	Scheme         *runtime.Scheme
	Config         *config.Options
	RESTMapper     meta.RESTMapper
	clusterGVKs    []schema.GroupVersionKind
	namespacedGVKs []schema.GroupVersionKind

	// GVKRegistry provides centralized GVK resolution
	GVKRegistry *snapshot.GVKRegistry

	// SnapshotContentGVKs is a list of GVKs that this controller should watch
	// This allows domain modules to register their snapshot content types
	SnapshotContentGVKs []schema.GroupVersionKind

	watchMu                sync.RWMutex
	activeContentWatchSet  map[string]struct{}              // SnapshotContent GVK String()
	activeSnapshotWatchSet map[string]struct{}              // Snapshot GVK String() -> status watch registered with manager
	contentControllers     map[string]controller.Controller // SnapshotContent GVK String() -> built controller handle (for dynamic Watch add)
	vcrWatchAdded          bool                             // idempotent guard for AddVolumeCaptureRequestWatch

	// domainCaptureGVKs holds snapshot GVKs (String()) whose domain controller plans capture out-of-band
	// (creates MCR/VCR/children, publishes captureState.domainSpecificController incl. phase). For these
	// owners main runs the capture-leg lifecycle (main-owned commonController): eager-init +
	// manifestCaptured/dataCaptured latches + childSubtreesManifestsPersisted latch, written sideways onto the
	// xxxSnapshot, and the MCR/VCR reap after a durable handoff (latch-before-reap). Marked by the same
	// callers that mark the binder (unifiedruntime.Syncer, main.go). Guarded by domainCaptureMu.
	domainCaptureMu   sync.RWMutex
	domainCaptureGVKs map[string]struct{}

	// heldNotes keeps the PublishedIdentityHeld Event to one per refusal; see notePublishedIdentityHeld.
	heldNotes heldIdentityNotes
}

// MarkDomainCaptureKind records that snapshot GVK is reconciled by a dedicated domain controller for
// planning, so main runs the capture-leg lifecycle for its contents (see domainCaptureGVKs). Idempotent.
func (r *SnapshotContentController) MarkDomainCaptureKind(gvk schema.GroupVersionKind) {
	r.domainCaptureMu.Lock()
	defer r.domainCaptureMu.Unlock()
	if r.domainCaptureGVKs == nil {
		r.domainCaptureGVKs = make(map[string]struct{})
	}
	r.domainCaptureGVKs[gvk.String()] = struct{}{}
}

func (r *SnapshotContentController) isDomainCaptureKind(gvk schema.GroupVersionKind) bool {
	r.domainCaptureMu.RLock()
	defer r.domainCaptureMu.RUnlock()
	_, ok := r.domainCaptureGVKs[gvk.String()]
	return ok
}

// MarkRequiresDataArtifact records whether a snapshot Kind carries a volume data leg (CSD
// spec.requiresDataArtifact) on this controller's GVK registry, so the capture-leg eager-init knows
// whether to declare commonController.dataCaptured. Mirrors the binder's method (the two controllers
// hold separate registries); marked by the same callers. Guarded by watchMu (the lock that serializes
// registry mutations in AddSnapshotStatusWatch).
func (r *SnapshotContentController) MarkRequiresDataArtifact(snapshotKind string, requiresDataArtifact bool) {
	r.watchMu.Lock()
	defer r.watchMu.Unlock()
	r.GVKRegistry.MarkRequiresDataArtifact(snapshotKind, requiresDataArtifact)
}

const defaultSnapshotContentRequeueAfter = 500 * time.Millisecond

// snapshotContentControllerOptions tunes every controller instance that drives this reconciler (the
// per-GVK content controllers and the Snapshot-status wake-up controllers all share r). With the default
// MaxConcurrentReconciles=1 a single worker per instance starved individual content nodes during the
// capture wave: Ready now gates on the whole-subtree ManifestsArchived latch, so every not-ready node
// self-requeues every defaultSnapshotContentRequeueAfter, and one node could wait tens of seconds before
// the lone worker reached it — which in turn stalls the MCR ownerRef handoff that node performs
// (ensureManifestCheckpointOwnedByContent runs inside the same reconcile). Parallelize across distinct
// objects (controller-runtime still serializes reconciles of the same object key, so per-node invariants
// hold) and bound the error backoff like the Snapshot/manifestcapture controllers (200ms floor -> 10s
// ceiling) so transient failures re-run promptly instead of backing off to the ~16min default.
func snapshotContentControllerOptions() controller.Options {
	return controller.Options{
		MaxConcurrentReconciles: 8,
		RateLimiter:             workqueue.NewTypedItemExponentialFailureRateLimiter[ctrl.Request](200*time.Millisecond, 10*time.Second),
	}
}

// NewSnapshotContentController creates a new SnapshotContentController with validated dependencies
func NewSnapshotContentController(
	client client.Client,
	apiReader client.Reader,
	scheme *runtime.Scheme,
	restMapper meta.RESTMapper,
	cfg *config.Options,
	snapshotContentGVKs []schema.GroupVersionKind,
) (*SnapshotContentController, error) {
	if client == nil {
		return nil, fmt.Errorf("Client must not be nil")
	}
	if apiReader == nil {
		return nil, fmt.Errorf("APIReader must not be nil: controllers require APIReader for direct API reads")
	}
	if scheme == nil {
		return nil, fmt.Errorf("Scheme must not be nil")
	}
	if restMapper == nil {
		return nil, fmt.Errorf("RESTMapper must not be nil")
	}
	if cfg == nil {
		return nil, fmt.Errorf("Config must not be nil")
	}

	var clusterGVKs []schema.GroupVersionKind
	var namespacedGVKs []schema.GroupVersionKind
	for _, gvk := range snapshotContentGVKs {
		mapping, mapErr := restMapper.RESTMapping(gvk.GroupKind(), gvk.Version)
		if mapErr != nil {
			return nil, fmt.Errorf("failed to resolve GVK mapping for %s: %w", gvk.String(), mapErr)
		}
		if mapping.Scope.Name() == meta.RESTScopeNameNamespace {
			namespacedGVKs = append(namespacedGVKs, gvk)
		} else {
			clusterGVKs = append(clusterGVKs, gvk)
		}
	}

	// Initialize GVK Registry and register known GVKs
	registry := snapshot.NewGVKRegistry()
	for _, gvk := range snapshotContentGVKs {
		// Extract Snapshot Kind from Content Kind (remove "Content" suffix)
		snapshotKind := strings.TrimSuffix(gvk.Kind, "Content")
		if snapshotKind == gvk.Kind {
			// Content Kind doesn't end with "Content" - skip or handle differently
			continue
		}
		// Register Content GVK
		if err := registry.RegisterSnapshotContentGVK(gvk.Kind, gvk.GroupVersion().String()); err != nil {
			return nil, fmt.Errorf("failed to register SnapshotContent GVK %s: %w", gvk.String(), err)
		}
		// Register Snapshot GVK (derived from Content Kind)
		if err := registry.RegisterSnapshotGVK(snapshotKind, gvk.GroupVersion().String()); err != nil {
			return nil, fmt.Errorf("failed to register Snapshot GVK %s: %w", snapshotKind, err)
		}
	}

	registerSnapshotContentMetrics()
	return &SnapshotContentController{
		Client:                 client,
		APIReader:              apiReader,
		Scheme:                 scheme,
		RESTMapper:             restMapper,
		clusterGVKs:            clusterGVKs,
		namespacedGVKs:         namespacedGVKs,
		Config:                 cfg,
		GVKRegistry:            registry,
		SnapshotContentGVKs:    snapshotContentGVKs,
		activeContentWatchSet:  make(map[string]struct{}),
		activeSnapshotWatchSet: make(map[string]struct{}),
	}, nil
}

// Reconcile processes a SnapshotContent resource
//
// Step 1 (Skeleton): Basic structure - no finalizers, no deletion, no consistency checks
func (r *SnapshotContentController) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx).WithValues("snapshotcontent", req.Name, "reqNamespace", req.Namespace)
	if req.Name == "" {
		logger.V(1).Info("Skipping reconcile: empty name")
		return ctrl.Result{}, nil
	}

	// Get the unstructured object
	// ARCHITECTURAL NOTE: SnapshotContentController is instantiated per-GVK
	// and registered with exact GVK in SetupWithManager.
	// Each controller instance handles only one specific GVK (e.g., VirtualMachineSnapshotContent).
	// Get the unstructured object
	// We need to try each registered GVK to find the correct one
	// SnapshotContent is cluster-scoped; use Name only (no namespace).
	contentKey := client.ObjectKey{Name: req.Name, Namespace: req.Namespace}
	logger.Info("Reconciling SnapshotContent", "contentKeyNamespace", contentKey.Namespace)

	obj := &unstructured.Unstructured{}
	var found bool
	var err error
	gvksToCheck := r.clusterGVKsSnapshot()
	if contentKey.Namespace != "" {
		gvksToCheck = r.namespacedGVKsSnapshot()
	}
	for _, gvk := range gvksToCheck {
		obj.SetGroupVersionKind(gvk)
		// Read the own object from the cache: gvksToCheck only holds content GVKs that already have a
		// started For-informer (AddWatchForContent registers the GVK and its watch transactionally), so
		// this never forces a new informer and a non-match returns a clean NotFound, same as the uncached
		// reader did. Spec is immutable and conditions are written under a changed-gate, so the cached
		// (eventually consistent) read cannot add reconcile churn.
		err = r.Get(ctx, contentKey, obj)
		if err != nil {
			if errors.IsNotFound(err) {
				continue
			}
			logger.Error(err, "failed to get SnapshotContent")
			return ctrl.Result{}, err
		}
		found = true
		break
	}

	if !found {
		// SnapshotContent not found in any registered GVK - object was deleted or doesn't exist
		// This is normal after finalizer removal when GC deletes the object
		logger.V(1).Info("SnapshotContent not found in any registered GVK, skipping")
		r.heldNotes.forget(req.NamespacedName)
		return ctrl.Result{}, nil
	}

	// If we reach here, found == true, which means err == nil (we successfully got the object)
	// The duplicate error check below is unreachable code, but kept for safety
	if err != nil {
		// This should never happen if found == true, but handle it gracefully
		if errors.IsNotFound(err) {
			logger.V(1).Info("SnapshotContent not found (race condition: deleted between Get calls), skipping")
			return ctrl.Result{}, nil
		}
		logger.Error(err, "failed to get SnapshotContent")
		return ctrl.Result{}, err
	}

	// Convert to typed interface
	contentLike, err := snapshot.ExtractSnapshotContentLike(obj)
	if err != nil {
		logger.Error(err, "failed to extract SnapshotContentLike interface")
		return ctrl.Result{}, err
	}

	// Step 1: Ensure the parent-protect finalizer (durable-node teardown barrier).
	//
	// parent-protect holds every SnapshotContent until its OWN deletion handler completes its reclaim; it is
	// NOT released when the logical bound Snapshot is deleted. The binder normally latches
	// status.boundSnapshotDeleted; this controller also self-heals the latch when a snapshot kind without a
	// deletion finalizer disappears before the binder can observe a deletionTimestamp. Ensure the finalizer
	// FIRST, even when boundSnapshotDeleted=true: this also self-heals a content left finalizer-less by the
	// old code, which stripped parent-protect on bound-Snapshot deletion. Only AFTER the finalizer is
	// confirmed present do we honor the bound-deleted early return, which skips status aggregation against a
	// gone owner while the durable node stays protected until its own teardown runs.
	if obj.GetDeletionTimestamp().IsZero() {
		if snapshot.AddFinalizer(obj, snapshot.FinalizerParentProtect) {
			logger.Info("Added finalizer to SnapshotContent", "finalizer", snapshot.FinalizerParentProtect)
			if err := r.Update(ctx, obj); err != nil {
				logger.Error(err, "Failed to add finalizer")
				return ctrl.Result{}, err
			}
			return ctrl.Result{RequeueAfter: controllercommon.RequeueAfterWrite}, nil
		}
		if boundSnapshotDeleted, _, _ := unstructured.NestedBool(obj.Object, "status", "boundSnapshotDeleted"); boundSnapshotDeleted {
			// Bound Snapshot is gone; the finalizer is confirmed present above. Skip status aggregation
			// against a gone owner — the durable node stays protected until its own teardown handler runs.
			return ctrl.Result{}, nil
		}
	} else {
		// Object is being deleted - handle deletion (Phase 2: Cascade)
		// Invariant Phase 2: SnapshotContent with DeletionTimestamp →
		// first cascade finalizers → then GC via ownerRef

		// Step 2.1: Ensure parent-protect on every live direct child BEFORE finalizing this node.
		// We do NOT reclaim a child or strip its finalizer here: each child is a durable node that must run
		// its OWN deletion handler (which recursively finalizes its subtree and reclaims its artifacts) once
		// ownerRef GC deletes it after this parent is gone. Ensuring the finalizer makes that deletion a
		// durable deletionTimestamp window rather than an immediate GC that could skip the handler. HARD GATE:
		// any non-NotFound failure keeps this parent's finalizer and requeues, so the parent is never GC'd
		// (and the subtree never orphaned) before every live child is confirmed protected.
		if err := r.ensureFinalizersOnChildrenForCascade(ctx, contentLike, obj); err != nil {
			logger.Error(err, "Ensuring child parent-protect finalizers incomplete; keeping finalizer and requeueing")
			return ctrl.Result{}, err
		}

		// Step 2.1.1: Remove our artifact-protect finalizer from linked artifacts (MCP/VSC). HARD GATE:
		// this content is the LAST writer able to strip artifact-protect — once its own parent-protect is
		// removed below and GC deletes the content, no reconcile ever visits these artifacts again, so a
		// swallowed failure here would leave the artifact wedged forever as a tombstone (deletionTimestamp
		// set, a finalizer nobody removes). On any failure keep this content's finalizer and requeue;
		// removal is idempotent (NotFound is success), so retries converge.
		if mcpName := contentLike.GetStatusManifestCheckpointName(); mcpName != "" {
			if err := r.removeArtifactFinalizer(ctx, "ManifestCheckpoint", mcpName, "state-snapshotter.deckhouse.io/v1alpha1"); err != nil {
				logger.Error(err, "Failed to remove ManifestCheckpoint finalizer; keeping finalizer and requeueing", "mcp", mcpName)
				return ctrl.Result{}, err
			}
		}
		// Physical data reclaim (C5, unified import + capture teardown): the VSC was pinned to Retain for
		// its whole life; now that the owning SnapshotContent is going away, flip it Retain->Delete and
		// delete it so the CSI external-snapshotter reclaims the physical snapshot instead of orphaning it.
		// This is a HARD GATE: an import VSC carries a second (DataImport-keeper) ownerRef, so removing the
		// parent-protect/artifact-protect finalizers does NOT GC it — the explicit reclaim below is the only
		// deterministic path. On any reclaim error, requeue and KEEP the finalizers so the physical snapshot
		// is never orphaned; finalizer removal only proceeds once reclaim has succeeded.
		if err := r.reclaimDataArtifactsFromContentObj(ctx, obj); err != nil {
			logger.Error(err, "Failed to reclaim data artifacts on SnapshotContent teardown; keeping finalizer and requeueing")
			return ctrl.Result{}, err
		}
		for _, binding := range contentLike.GetStatusDataRefs() {
			if binding.Artifact.Kind != "VolumeSnapshotContent" || binding.Artifact.Name == "" {
				continue
			}
			// Same HARD GATE as the MCP leg above: a VSC left carrying artifact-protect after this content
			// is GC'd is a permanent tombstone — the CSI sidecar reclaims the physical snapshot and removes
			// its own bound-protection finalizer, but OUR finalizer has no writer left. Keep parent-protect
			// and requeue until the removal succeeds.
			if err := r.removeArtifactFinalizer(ctx, "VolumeSnapshotContent", binding.Artifact.Name, "snapshot.storage.k8s.io/v1"); err != nil {
				logger.Error(err, "Failed to remove VolumeSnapshotContent finalizer; keeping finalizer and requeueing", "vsc", binding.Artifact.Name)
				return ctrl.Result{}, err
			}
		}

		// Step 2.2: Remove finalizer from this SnapshotContent
		// This unlocks GC for this object and its artifacts
		if snapshot.RemoveFinalizer(obj, snapshot.FinalizerParentProtect) {
			logger.Info(
				"Removing finalizer from SnapshotContent, GC will handle deletion",
				"finalizer", snapshot.FinalizerParentProtect,
				"snapshotContent", req.Name,
			)
			if err := r.Update(ctx, obj); err != nil {
				logger.Error(err, "Failed to remove finalizer")
				return ctrl.Result{}, err
			}
			// After finalizer is removed, GC will handle deletion through ownerRef
			return ctrl.Result{}, nil
		}

		// Finalizer already removed - GC is handling deletion
		logger.V(1).Info("Finalizer already removed, GC is handling deletion")
		return ctrl.Result{}, nil
	}

	// Step 3: Content status aggregation and Ready condition.
	// The common state-snapshotter.deckhouse.io/SnapshotContent is the ONLY content carrier in the unified
	// runtime (every snapshot kind maps to CommonSnapshotContentGVK), and it owns the aggregate
	// condition model: ManifestsReady + DataReady + ChildrenReady + derived Ready
	// (INV-COND2). No non-common SnapshotContent GVK is registered, so there is no other writer.
	if !isCommonSnapshotContentGVK(obj.GroupVersionKind()) {
		logger.V(1).Info("non-common SnapshotContent GVK is not managed by the unified runtime; skipping",
			"gvk", obj.GroupVersionKind().String())
		return ctrl.Result{}, nil
	}

	// Resolve the owning snapshot ONCE per pass and share it across the single-writer projections below
	// (child edges + manifest pointer + data leg). All read the same owner status legs (childrenSnapshotRefs
	// and captureState...manifestCaptureRequestName / boundVolumeSnapshotContentName), so a single
	// APIReader.Get keeps the aggregator's per-pass owner reads down to one. A second, redundant Get
	// (one per projection) perturbed the eager-shell ObjectKeeper create race enough to wedge the
	// orphan wave.
	//
	// Orphan/standalone VolumeSnapshot children are ordinary domain contents now: their owner
	// (the VolumeSnapshot) carries captureState + boundVolumeSnapshotContentName,
	// so they drive the same projections as every other content — there is no visibility-leaf owner-resolve
	// carve-out.
	owner, ownerNamespace, ownerFound, ownerErr := r.ownerSnapshot(ctx, obj)
	if ownerErr != nil {
		logger.Error(ownerErr, "Failed to resolve owning snapshot")
		return ctrl.Result{}, ownerErr
	}
	if !ownerFound {
		// Domain snapshot CRs need not carry a deletion finalizer. Their delete event still wakes the bound
		// content through mapSnapshotStatusToBoundCommonContent, but by reconcile time the CR may already be
		// gone, so the binder cannot observe deletionTimestamp and publish boundSnapshotDeleted. Latch it
		// here from the same authoritative NotFound result. The status update is also the event that wakes
		// the parent content through mapSnapshotContentToParentContent, closing the steady Ready=True
		// liveness gap without polling or another owner API read.
		latched, changed, latchErr := r.latchBoundSnapshotDeletedForMissingOwner(ctx, obj)
		if latchErr != nil {
			logger.Error(latchErr, "Failed to latch boundSnapshotDeleted for missing owner")
			return ctrl.Result{}, latchErr
		}
		if changed {
			logger.Info("Latched boundSnapshotDeleted after the bound Snapshot disappeared")
		}
		if latched {
			return ctrl.Result{}, nil
		}
	}

	// Single-writer child edges (INV-CONTENT-CHILDREN-1): the
	// aggregator is the ONLY writer of status.childrenSnapshotContentRefs. Project them from the owning
	// snapshot's childrenSnapshotRefs before aggregating status. The edge write is a separate
	// optimistic-locked status patch (not folded into the condition MergeFrom below); a freshly written
	// edge set is observed on the next pass, driven by the child-content watch and the 500 ms self-requeue
	// while !ready.
	edgesRequeue, err := r.reconcileChildContentEdges(ctx, obj, owner, ownerNamespace, ownerFound)
	if err != nil {
		logger.Error(err, "Failed to project child content edges")
		return ctrl.Result{}, err
	}

	// Single-writer manifest pointer (INV-CONTENT-WRITER-1): the
	// aggregator is the ONLY writer of status.manifestCheckpointName. Project it from the owning snapshot's
	// ManifestCaptureRequest BEFORE fillOwnLegs (in reconcileCommonSnapshotContentStatus below) reads it.
	// Like the child edges above, this is a separate optimistic-locked status patch observed on the next
	// pass; the 500 ms self-requeue while !ready drives convergence.
	mcpRequeue, err := r.reconcileManifestCheckpointNameProjection(ctx, obj, owner, ownerNamespace, ownerFound)
	if err != nil {
		logger.Error(err, "Failed to project manifest checkpoint name")
		return ctrl.Result{}, err
	}

	// Single-writer data leg (INV-CONTENT-WRITER-1): the
	// aggregator is the ONLY writer of status.data for domain owners. Project it from the owning snapshot's
	// VolumeCaptureRequest (VCR domains) or its bound VolumeSnapshotContent (native-CSI VolumeSnapshot)
	// BEFORE fillOwnLegs (in reconcileCommonSnapshotContentStatus below) reads status.dataRefs. Like the
	// child edges + manifest pointer above, this is a separate optimistic-locked status patch observed on
	// the next pass; the 500 ms self-requeue while !ready drives convergence.
	dataRequeue, dataTermReason, dataTermMessage, dataPendingDetail, err := r.reconcileDataLegProjection(ctx, obj, owner, ownerNamespace, ownerFound)
	if err != nil {
		logger.Error(err, "Failed to project data leg")
		return ctrl.Result{}, err
	}

	// Pass dataRequeue as dataLegPending so the aggregation does NOT compute a premature Ready=True on a
	// stale-empty status.data for a content whose data leg is still converging (the aggregator published
	// it via a separate patch this pass, or the VCR/VSC is not ready yet). dataTermReason/Message carry a
	// core-owned terminal data-leg failure (failed VCR / Variant-A fault, decision D2): the aggregation
	// makes the CONTENT itself terminal (DataReady=VolumeCaptureFailed) so it propagates up the
	// content-aggregation tree as ChildrenFailed. dataPendingDetail is the non-terminal counterpart: a cause
	// for a leg that is only pending (today: an import whose DataImport will not deliver), which replaces the
	// generic waiting text so the reason is readable on the leaf and, through the child aggregation, on its
	// ancestors. See reconcileCommonSnapshotContentStatus.
	ready, err := r.reconcileCommonSnapshotContentStatus(ctx, obj, dataRequeue, dataPendingDetail, dataTermReason, dataTermMessage, owner)
	if err != nil {
		logger.Error(err, "Failed to reconcile common SnapshotContent status")
		return ctrl.Result{}, err
	}
	// Main-owned capture legs: eager-init + latch the owner's commonController legs and
	// reap the domain MCR/VCR after a durable handoff — latch strictly before the delete, same pass, so
	// the domain SDK's uncached latch read never observes a reaped request with a false latch (no
	// re-creation churn). A failed data-leg VCR (or Variant-A fault) is no longer folded here: core makes
	// the CONTENT terminal (DataReady=VolumeCaptureFailed) in reconcileDataLegProjection above, so the
	// mirror below reflects it verbatim onto the owning Snapshot and it also propagates up the content tree.
	legsRequeue, err := r.reconcileOwnerCaptureLegs(ctx, obj)
	if err != nil {
		logger.Error(err, "Failed to reconcile owner capture legs")
		return ctrl.Result{}, err
	}
	// w7-main-split: mirror the just-computed content.Ready onto the owning Snapshot in the SAME pass
	// (owner resolved from spec.snapshotRef; post-bind writer switch on status.boundSnapshotContentName).
	// Runs regardless of `ready` so a content.Ready=False (e.g. ManifestCapturePending or the now
	// content-terminal VolumeCaptureFailed) is reflected on the Snapshot too. Removing the cross-controller
	// hop is what closes the staleness window where the binder re-derived a stale Ready. On a transient API
	// error, requeue and retry.
	if err := r.mirrorReadyToOwnerSnapshotWithOwner(ctx, obj, owner, ownerFound); err != nil {
		logger.Error(err, "Failed to mirror content Ready onto owner Snapshot")
		return ctrl.Result{}, err
	}
	// Keep actively requeuing until Ready is True OR Ready=False is terminal. Ready includes the
	// ManifestsArchived subtree latch as a (monotonic) gate, so while any descendant is still archiving this
	// node's non-terminal Ready=False self-requeues and drives the child->parent archive wave to converge
	// instead of stalling on a droppable wake-up event (declared-but-unlinked child, or a same-binary
	// artifact event seen before its ownerRef handoff) or the next informer resync (~minutes). A terminal
	// Ready=False cannot converge through polling: stop ALL active requeue triggers (including stale
	// projection/leg flags) and rely on the existing watches for any external recovery event.
	//
	// dataRequeue is deliberately NOT a requeue trigger anymore (vcr-watch-core-terminal Phase 3): a
	// pending data leg keeps Ready=False, so the general !ready self-requeue already covers it, and the VCR
	// is now event-driven (AddVolumeCaptureRequestWatch) — a VCR status flip enqueues this content directly
	// instead of being polled. dataRequeue still feeds the aggregation as dataLegPending above. edges/mcp
	// (separate optimistic patches observed next pass) and legs (subtreePlanned/subtree-manifests waves,
	// only partially data-leg) stay as triggers.
	if snapshotContentNeedsActiveRequeue(obj, ready, edgesRequeue || mcpRequeue || legsRequeue) {
		return ctrl.Result{RequeueAfter: defaultSnapshotContentRequeueAfter}, nil
	}

	logger.Info("SnapshotContent reconciliation completed")
	return ctrl.Result{}, nil
}

// snapshotContentNeedsActiveRequeue classifies the settled aggregation result. Pending Ready=False keeps
// the coarse 500 ms safety poll; Ready=True stops it after any same-pass projection has converged; terminal
// Ready=False always stops it, even when a projection/leg helper asked to requeue. Terminal state cannot
// make progress without an external object change, and all such inputs already have watches.
//
// SnapshotContent has a few core-internal terminal reasons (DomainCaptureFailed, ArtifactMissing, ...)
// beyond the user-facing Snapshot TerminalReadyReasons catalog, so both canonical classifiers are used.
func snapshotContentNeedsActiveRequeue(contentObj *unstructured.Unstructured, ready, projectionRequeue bool) bool {
	contentLike, err := snapshot.ExtractSnapshotContentLike(contentObj)
	if err == nil {
		readyCond := snapshot.GetCondition(contentLike, snapshot.ConditionReady)
		if readyCond != nil && readyCond.Status == metav1.ConditionFalse &&
			(snapshot.IsReasonTerminal(readyCond.Reason) || isTerminalChildContentFailure(readyCond.Reason)) {
			return false
		}
	}
	return !ready || projectionRequeue
}

func isCommonSnapshotContentGVK(gvk schema.GroupVersionKind) bool {
	return gvk == unifiedbootstrap.CommonSnapshotContentGVK()
}

// commonContentStatusPlan is the SnapshotContent aggregation outcome. It carries the own-node legs
// (ManifestsReady = own MCP; DataReady = own data refs; ChildrenReady = child SnapshotContents) and
// the derived Ready. Ready is the single aggregate on SnapshotContent:
// Ready = ManifestsReady && DataReady && ChildrenReady (INV-COND2).
type commonContentStatusPlan struct {
	manifestsReady   metav1.ConditionStatus
	manifestsReason  string
	manifestsMessage string
	manifestsFailed  bool // terminal (vs pending) when manifestsReady != True

	volumeReady   metav1.ConditionStatus
	volumeReason  string
	volumeMessage string
	volumeFailed  bool // terminal (vs pending) when volumeReady != True

	childrenReady   metav1.ConditionStatus
	childrenReason  string
	childrenMessage string
	childrenFailed  bool // terminal (vs pending) when childrenReady != True

	readyStatus  metav1.ConditionStatus
	readyReason  string
	readyMessage string

	// subtreeManifestsPersisted is the core-internal monotonic recursive latch AND the lowest-priority
	// Ready leg: it gates the first Ready=True; true once this node's own manifest leg reached readiness
	// AND every declared child content has subtreeManifestsPersisted=true; it never re-opens. It is
	// success-only (no Failed value): a terminal subtree failure surfaces on the Ready reason
	// (manifestsFailed/childrenFailed), not here. Persisted to status.subtreeManifestsPersisted (a bool
	// field), not a condition. subtreeManifestsPersistedMessage carries the pending gate message.
	subtreeManifestsPersisted        bool
	subtreeManifestsPersistedMessage string
}

// reconcileCommonSnapshotContentStatus aggregates and publishes the SnapshotContent conditions and
// reports whether the derived Ready condition is True. Ready includes the ManifestsArchived subtree latch
// as a (monotonic) gate, so while any descendant is still archiving Ready stays False; the caller keeps
// requeuing on !ready, which is what drives the child->parent archive wave to converge via active
// re-evaluation instead of stalling on a droppable wake-up event (e.g. a not-yet-linked declared child, or
// a same-binary artifact event observed before its ownerRef handoff) or the next informer resync.
func (r *SnapshotContentController) reconcileCommonSnapshotContentStatus(ctx context.Context, obj *unstructured.Unstructured, dataLegPending bool, dataLegPendingDetail, dataLegTermReason, dataLegTermMessage string, owner *unstructured.Unstructured) (ready bool, err error) {
	// Self-heal data-artifact ownerRefs from the published truth (status.dataRefs[]) so the
	// ownerRef-based VSC wake-up stays robust. Best-effort: never writes status, never fails
	// reconcile (INV-RECONCILE-TRUTH: correctness comes from revalidation below, watches are
	// only a liveness optimization).
	r.selfHealDataArtifactOwnerRefs(ctx, obj)

	plan, err := r.buildCommonSnapshotContentStatusPlan(ctx, obj, owner)
	if err != nil {
		return false, err
	}

	// Data-leg-pending downgrade (INV-CONTENT-WRITER-1).
	// reconcileDataLegProjection is the single writer of status.data and it publishes via a SEPARATE
	// status patch, so on this pass `obj` is stale-empty for a data leg it just published or is still
	// capturing. resolveDataReadiness reads an empty status.dataRefs as volume N/A (DataReady=True),
	// which — for a content that HAS an expected data leg — would let Ready escalate to True (and
	// mirrorReadyToOwnerSnapshot propagate it) BEFORE the bound VolumeSnapshotContent's readyToUse is ever
	// validated. `dataLegPending` (from reconcileDataLegProjection: the owner declares a VCR/native-CSI
	// data leg that is not yet durably published+covered) forces the volume leg back to a non-terminal
	// DataCapturePending for this pass and re-derives Ready. It ONLY downgrades a would-be-ready leg — a
	// manifest-only content (no data leg -> dataLegPending=false) keeps DataReady=True (N/A), and a leg
	// the aggregation already sees as not-ready is left as computed. The next pass re-reads the fresh
	// status.data and validates readyToUse for real, so this delays the FIRST Ready=True by exactly one
	// pass instead of racing it.
	//
	// dataLegPendingDetail, when the projection knows WHY the leg is not arriving, replaces the generic text.
	// The reason stays the non-terminal DataCapturePending either way: the cause it describes (today an
	// import whose DataImport reached Expired or Failed) does not close the node — a client may create
	// another DataImport for it — so a machine reader must keep treating this as "still waiting", while a
	// human reader gets the actual cause here and, through the child aggregation, on the ancestors. The
	// detail is built from facts that do not change while the situation lasts, so re-deriving it every pass
	// writes no status (a detail carrying a timestamp would rewrite the status of a settled object forever).
	if dataLegPending && plan.volumeReady == metav1.ConditionTrue {
		plan.volumeReady = metav1.ConditionFalse
		plan.volumeReason = snapshot.ReasonDataCapturePending
		plan.volumeMessage = "waiting for the data leg to be published and the volume snapshot artifact to be ready"
		if dataLegPendingDetail != "" {
			plan.volumeMessage = dataLegPendingDetail
		}
		plan.volumeFailed = false
		deriveReadyStatus(&plan)
	}

	// Core-owned terminal data-leg failure (vcr-watch-core-terminal, decision D2): a failed VCR (or the
	// Variant-A >1-artifact fault) surfaced by reconcileDataLegProjection makes the CONTENT itself terminal
	// (DataReady=False/VolumeCaptureFailed, terminal wins over the pending downgrade above). Because the
	// content is now terminal on its own Ready, validateCommonContentChildren treats it as ChildrenFailed on
	// the parent content, so the failure propagates up the whole content-aggregation tree — the former hack
	// folded the leg terminal only into the owning snapshot's Ready and never reached the parent contents.
	if dataLegTermReason != "" {
		plan.volumeReady = metav1.ConditionFalse
		plan.volumeReason = dataLegTermReason
		plan.volumeMessage = dataLegTermMessage
		plan.volumeFailed = true
		deriveReadyStatus(&plan)
	}

	// Post-capture ManifestCheckpoint integrity: a published manifest artifact that DISAPPEARS after this
	// node's manifest was captured is a terminal loss, symmetric with a missing chunk (which is already
	// terminal via validateCommonContentManifestCheckpoint). buildCommonSnapshotContentStatusPlan reads the
	// MCP from the CACHE and, by design, keeps a NotFound as the non-terminal ManifestCapturePending — the
	// legitimate publish-before-create window (manifestCheckpointName is published before the MCP object
	// exists). Once the owning snapshot's monotonic commonController.manifestCaptured latch is set that
	// window is closed, so a manifest leg still pending here is confirmed UNCACHED (APIReader): a
	// genuinely-absent published MCP is escalated to the terminal ManifestCheckpointFailed (which propagates
	// up the content tree as ChildrenFailed), while a mere stale-cache miss (MCP still in the API) is left
	// pending to converge next pass. Gated on (latch AND pending-and-not-already-failed manifest leg) so the
	// happy path adds no extra GET, and confirmed uncached so a stale cache never terminally fails the tree.
	if ownerManifestCaptured(owner) && plan.manifestsReady != metav1.ConditionTrue && !plan.manifestsFailed {
		if mcpName, _, _ := unstructured.NestedString(obj.Object, "status", "manifestCheckpointName"); mcpName != "" {
			gone, goneErr := r.publishedManifestCheckpointGone(ctx, mcpName)
			if goneErr != nil {
				return false, goneErr
			}
			if gone {
				plan.manifestsReady = metav1.ConditionFalse
				plan.manifestsFailed = true
				plan.manifestsReason = snapshot.ReasonManifestCheckpointFailed
				plan.manifestsMessage = fmt.Sprintf("published ManifestCheckpoint %s was deleted after manifest capture", mcpName)
				deriveReadyStatus(&plan)
			}
		}
	}

	// Barrier 2 on the CONTENT's OWN Ready: fold the owning Snapshot's domain capture phase into
	// this content's derived Ready. A domain phase=Failed becomes the canonical terminal
	// ReasonDomainCaptureFailed and a not-yet-Finished domain holds Ready=False/ChildrenPending, so the
	// domain outcome propagates up the CONTENT-aggregation tree (a not-Ready child content holds/fails its
	// parent) — not only onto the owning Snapshot via mirrorReadyToOwnerSnapshot. The SAME shared fold backs
	// both post-bind writers so they always agree. owner==nil (ownerless/bucket content, or the exported
	// test entry) and a non-domain owner (phase="") are no-ops. Applied AFTER the data-leg downgrades so a
	// more specific own-leg terminal is already settled; the fold only ever downgrades Ready.
	plan.readyStatus, plan.readyReason, plan.readyMessage = applyDomainPhaseFold(owner, true, plan.readyStatus, plan.readyReason, plan.readyMessage)

	contentLike, err := snapshot.ExtractSnapshotContentLike(obj)
	if err != nil {
		return false, fmt.Errorf("extract common SnapshotContentLike: %w", err)
	}
	statusMap, _ := obj.Object["status"].(map[string]interface{})
	if statusMap == nil {
		statusMap = map[string]interface{}{}
	}

	// base for the condition-only MergeFrom patch below, captured as-read BEFORE any condition mutation.
	// upsertContentCondition writes conditions straight into obj.status.conditions (the SnapshotContentLike
	// wrapper is a view over obj), so capturing base here - rather than just before the write - keeps the
	// MergeFrom diff limited to status.conditions. selfHealDataArtifactOwnerRefs already ran above, so its
	// effects are folded into base and never enter the patch.
	base := obj.DeepCopy()

	gen := obj.GetGeneration()
	desired := []metav1.Condition{
		{Type: snapshot.ConditionManifestsReady, Status: plan.manifestsReady, Reason: plan.manifestsReason, Message: plan.manifestsMessage, ObservedGeneration: gen},
		{Type: snapshot.ConditionDataReady, Status: plan.volumeReady, Reason: plan.volumeReason, Message: plan.volumeMessage, ObservedGeneration: gen},
		{Type: snapshot.ConditionChildrenReady, Status: plan.childrenReady, Reason: plan.childrenReason, Message: plan.childrenMessage, ObservedGeneration: gen},
		{Type: snapshot.ConditionReady, Status: plan.readyStatus, Reason: plan.readyReason, Message: plan.readyMessage, ObservedGeneration: gen},
	}

	ready = plan.readyStatus == metav1.ConditionTrue

	changed := false
	for _, d := range desired {
		if upsertContentCondition(contentLike, d) {
			changed = true
		}
	}

	// Persist the core-internal subtreeManifestsPersisted latch (monotonic bool status field, not a
	// condition). Written into obj.status so the MergeFrom diff below includes it alongside conditions.
	curPersisted, _, _ := unstructured.NestedBool(obj.Object, "status", "subtreeManifestsPersisted")
	if plan.subtreeManifestsPersisted != curPersisted {
		statusMap["subtreeManifestsPersisted"] = plan.subtreeManifestsPersisted
		changed = true
	}

	// Publish the durable excludedRefs aggregate (this node's own vetoes UNION every descendant's
	// aggregate). SnapshotContent is the single writer and the cluster-scoped source of truth; the
	// namespaced Snapshot/domain CRs only mirror it. The set is +listType=atomic, so the MergeFrom below
	// replaces it wholesale (matching set semantics).
	newExcluded, err := r.computeExcludedRefsAggregate(ctx, obj)
	if err != nil {
		return false, err
	}
	if !excludedObjectRefsEqualIgnoreOrder(parseExcludedRefs(obj, "status", "excludedRefs"), newExcluded) {
		if len(newExcluded) == 0 {
			delete(statusMap, "excludedRefs")
		} else {
			statusMap["excludedRefs"] = excludedRefsToUnstructured(newExcluded)
		}
		changed = true
	}

	if !changed {
		return ready, nil
	}
	obj.Object["status"] = statusMap
	snapshot.SyncConditionsToUnstructured(obj, contentLike.GetStatusConditions())
	// Condition-only MergeFrom patch (not a full Status().Update). base vs obj differ only in
	// status.conditions, so the JSON merge patch is {"status":{"conditions":[...]}} and leaves sibling
	// status fields written by the snapshot reconciler (data, boundSnapshotDeleted, ...) untouched.
	// conditions are the aggregator's exclusive domain (INV-COND2, single writer) and reconcile of one
	// object is serialized, so no optimistic lock is needed: MergeFrom sends no resourceVersion, so a
	// concurrent sibling-field write does not turn into a 409 (which the previous Status().Update would
	// convert into an extra requeue). Staleness is still safe because the changed-gate above only fires when
	// the monotonic-cache-derived desired conditions actually differ.
	if err := r.Status().Patch(ctx, obj, client.MergeFrom(base)); err != nil {
		return false, err
	}
	return ready, nil
}

// upsertContentCondition sets desired (type/status/reason/message + observedGeneration) on contentLike
// and reports whether anything changed. SetCondition owns LastTransitionTime idempotency but does not
// set observedGeneration, so gen-gating (INV-COND3) is applied here.
func upsertContentCondition(contentLike snapshot.SnapshotContentLike, desired metav1.Condition) bool {
	cur := snapshot.GetCondition(contentLike, desired.Type)
	if cur != nil && cur.Status == desired.Status && cur.Reason == desired.Reason &&
		cur.Message == desired.Message && cur.ObservedGeneration == desired.ObservedGeneration {
		return false
	}
	snapshot.SetCondition(contentLike, desired.Type, desired.Status, desired.Reason, desired.Message)
	conds := contentLike.GetStatusConditions()
	for i := range conds {
		if conds[i].Type == desired.Type {
			conds[i].ObservedGeneration = desired.ObservedGeneration
		}
	}
	contentLike.SetStatusConditions(conds)
	return true
}

// ReconcileCommonSnapshotContentStatus is the exported aggregation entry (tests/utility). It passes
// dataLegPending=false, no pending detail, no terminal data-leg reason, and a nil owner: callers that do not
// run the data-leg projection this pass get the plain N/A treatment for an empty status.data, and the
// domain-phase fold (applyDomainPhaseFold) is skipped (owner==nil is a no-op). The aggregator's own Reconcile
// threads the real pending/terminal signal and the resolved owning Snapshot.
func (r *SnapshotContentController) ReconcileCommonSnapshotContentStatus(ctx context.Context, obj *unstructured.Unstructured) (ready bool, err error) {
	return r.reconcileCommonSnapshotContentStatus(ctx, obj, false, "", "", "", nil)
}

// buildCommonSnapshotContentStatusPlan computes ManifestsReady, DataReady, ChildrenReady, the
// ManifestsArchived subtree latch, and the derived Ready. Ready priority (single reason when several
// legs are not satisfied):
//
//	manifestsFailed > volumeFailed > childrenFailed > manifestsPending > volumesPending > childrenPending > archivePending > Completed
//
// Terminal failures win over pending (actionable first); own-node legs win over children, and the
// manifest leg wins over the volume leg at equal severity. ManifestsArchived is the LOWEST-priority gate:
// it blocks the FIRST Ready=True until the whole subtree's manifests are archived. It is monotonic, so it
// never drags Ready back down after the first Ready=True. The former residual/orphan-PVC capture latch
// gate is gone: the orphan wave is now gated through ChildrenReady (ChildrenLinkPending, fail-closed
// against declared-but-unlinked orphan volume child content — see validateCommonContentChildren).
// PlanningReady is NOT part of this formula; it is only a gate/barrier upstream.
func (r *SnapshotContentController) buildCommonSnapshotContentStatusPlan(ctx context.Context, obj *unstructured.Unstructured, owner *unstructured.Unstructured) (commonContentStatusPlan, error) {
	plan := commonContentStatusPlan{
		manifestsReady:   metav1.ConditionFalse,
		manifestsReason:  snapshot.ReasonManifestCapturePending,
		manifestsMessage: "waiting for manifest capture",
		// Volume leg is not evaluated until the manifest leg is Ready (kept sequencing, v1): Unknown,
		// not False, so it does not look like a volume failure.
		volumeReady:     metav1.ConditionUnknown,
		volumeReason:    snapshot.ReasonManifestCapturePending,
		volumeMessage:   "data leg not evaluated until manifest capture is ready",
		childrenReady:   metav1.ConditionTrue,
		childrenReason:  snapshot.ReasonCompleted,
		childrenMessage: "no child content",
	}

	if err := r.fillOwnLegs(ctx, obj, owner, &plan); err != nil {
		return plan, err
	}

	childrenReady, childReason, childMessage, err := r.validateCommonContentChildren(ctx, obj)
	if err != nil {
		return plan, err
	}
	if !childrenReady {
		plan.childrenReady = metav1.ConditionFalse
		plan.childrenReason = childReason
		plan.childrenMessage = childMessage
		plan.childrenFailed = childReason == snapshot.ReasonChildrenFailed
	} else if childMessage != "" {
		plan.childrenMessage = childMessage
	}

	// subtreeManifestsPersisted gates Ready: a node cannot reach its FIRST Ready=True until its own and all
	// descendant manifests are persisted. The latch is monotonic (computeSubtreeManifestsPersisted holds
	// true once true), so after the first Ready=True the gate stays satisfied and Ready is free to flap on
	// the live legs. Computed before the switch so it can participate as the lowest-priority Ready leg.
	if err := r.computeSubtreeManifestsPersisted(ctx, obj, &plan); err != nil {
		return plan, err
	}

	deriveReadyStatus(&plan)
	return plan, nil
}

// deriveReadyStatus computes the aggregate Ready condition (readyStatus/readyReason/readyMessage) from the
// already-populated legs, applying the single-reason priority order (see buildCommonSnapshotContentStatusPlan
// doc). It is factored out of buildCommonSnapshotContentStatusPlan so a post-build leg adjustment (e.g. the
// data-leg-pending downgrade in reconcileCommonSnapshotContentStatus) can
// re-derive Ready without duplicating the priority ladder.
func deriveReadyStatus(plan *commonContentStatusPlan) {
	switch {
	case plan.manifestsReady != metav1.ConditionTrue && plan.manifestsFailed:
		plan.readyStatus = metav1.ConditionFalse
		plan.readyReason = plan.manifestsReason
		plan.readyMessage = plan.manifestsMessage
	case plan.volumeReady != metav1.ConditionTrue && plan.volumeFailed:
		plan.readyStatus = metav1.ConditionFalse
		plan.readyReason = plan.volumeReason
		plan.readyMessage = plan.volumeMessage
	case plan.childrenReady != metav1.ConditionTrue && plan.childrenFailed:
		plan.readyStatus = metav1.ConditionFalse
		plan.readyReason = plan.childrenReason
		plan.readyMessage = plan.childrenMessage
	case plan.manifestsReady != metav1.ConditionTrue:
		plan.readyStatus = metav1.ConditionFalse
		plan.readyReason = plan.manifestsReason
		plan.readyMessage = plan.manifestsMessage
	case plan.volumeReady != metav1.ConditionTrue:
		plan.readyStatus = metav1.ConditionFalse
		plan.readyReason = plan.volumeReason
		plan.readyMessage = plan.volumeMessage
	case plan.childrenReady != metav1.ConditionTrue:
		plan.readyStatus = metav1.ConditionFalse
		plan.readyReason = plan.childrenReason
		plan.readyMessage = plan.childrenMessage
	case !plan.subtreeManifestsPersisted:
		// Subtree persist gate (lowest priority): blocks the first Ready=True until own + all-descendant
		// manifests are persisted. Reached only when every live leg is already satisfied (the cases above did
		// not fire), so in practice this is the transient fail-closed declared-but-unlinked-child wait. A
		// terminal subtree failure cannot reach this case: it implies a not-Ready linked child, which trips
		// ChildrenFailed/ChildrenPending above, and the underlying manifest failure independently surfaces as
		// ManifestCheckpointFailed/ChildrenFailed.
		plan.readyStatus = metav1.ConditionFalse
		plan.readyReason = snapshot.ReasonSubtreeManifestCapturePending
		plan.readyMessage = plan.subtreeManifestsPersistedMessage
	default:
		plan.readyStatus = metav1.ConditionTrue
		plan.readyReason = snapshot.ReasonCompleted
		plan.readyMessage = "manifests (archived), data, and child content are ready"
	}
}

// computeSubtreeManifestsPersisted fills the subtreeManifestsPersisted latch on plan. It is a lifelong
// latch (never re-opens) that records the irreversible fact that this node and its whole subtree
// persisted their manifests. It also acts as the lowest-priority Ready leg (see
// buildCommonSnapshotContentStatusPlan): because it is monotonic, it gates the FIRST Ready=True but
// never drags Ready back down afterwards.
//
//   - If the persisted latch (status.subtreeManifestsPersisted) is already true, it is held true
//     (immune to later ManifestsReady/Ready degradation or to a child disappearing). Snapshot.spec is
//     immutable, so there is no recapture and no generation bookkeeping is needed.
//   - Otherwise it is derived from the current subtree state: own ManifestsReady=True AND all declared
//     children persisted -> true; else false with a pending message. It is success-only: a terminal
//     subtree failure surfaces on the Ready reason (manifestsFailed/childrenFailed), never here.
func (r *SnapshotContentController) computeSubtreeManifestsPersisted(ctx context.Context, obj *unstructured.Unstructured, plan *commonContentStatusPlan) error {
	if cur, _, _ := unstructured.NestedBool(obj.Object, "status", "subtreeManifestsPersisted"); cur {
		plan.subtreeManifestsPersisted = true
		return nil
	}

	childrenPersisted, childMessage, err := r.aggregateChildrenSubtreeManifestsPersisted(ctx, obj)
	if err != nil {
		return err
	}
	if plan.manifestsReady == metav1.ConditionTrue && childrenPersisted {
		plan.subtreeManifestsPersisted = true
		return nil
	}
	plan.subtreeManifestsPersisted = false
	if childMessage != "" {
		plan.subtreeManifestsPersistedMessage = childMessage
	} else {
		plan.subtreeManifestsPersistedMessage = "manifests are being captured: " + plan.manifestsMessage
	}
	return nil
}

// aggregateChildrenSubtreeManifestsPersisted reports whether every child content has
// subtreeManifestsPersisted=true (allPersisted) plus a progress message. A NotFound or not-yet-persisted
// child is pending (not a failure): the subtree is simply not persisted yet. A terminal child failure is
// NOT reported here — it surfaces via the child Ready terminal reason (handled by validateCommonContentChildren
// as ChildrenFailed). This mirrors the child walk in validateCommonContentChildren but keys on the
// subtreeManifestsPersisted bool rather than Ready.
//
// Reliability (fail-closed against declared-but-unlinked children): a published-edges-only view
// (status.childrenSnapshotContentRefs) can momentarily see FEWER (or zero) children than the owning
// snapshot declares, because child content edges are published atomically only AFTER every declared
// child snapshot binds (PublishSnapshotContentChildrenFromSnapshotRefs). Latching persisted=true on that
// partial view is the root cause of duplicate root captures: a not-yet-linked descendant subtree is not
// reached by the root subtree walk and so its manifests are not excluded. Therefore allPersisted also
// requires every DECLARED non-leaf child of the owning snapshot (spec.snapshotRef ->
// status.childrenSnapshotRefs) to be resolved, bound, linked into childrenSnapshotContentRefs, AND
// persisted; any unresolved/unbound/unlinked declared child is pending. Because the latch is one-way
// (never re-opens), this declared-vs-linked check is the only way to guarantee true implies a complete,
// fully linked subtree.
func (r *SnapshotContentController) aggregateChildrenSubtreeManifestsPersisted(ctx context.Context, parentContentObj *unstructured.Unstructured) (bool, string, error) {
	rawRefs, _, err := unstructured.NestedSlice(parentContentObj.Object, "status", "childrenSnapshotContentRefs")
	if err != nil {
		return false, "", err
	}
	// linked tracks every published child content edge so the declared-vs-linked check below can detect a
	// declared child that is not yet present in childrenSnapshotContentRefs.
	linked := make(map[string]struct{}, len(rawRefs))
	total := 0
	persistedCount := 0
	var pendingNames []string
	for _, raw := range rawRefs {
		refMap, ok := raw.(map[string]interface{})
		if !ok {
			continue
		}
		name, _ := refMap["name"].(string)
		if name == "" {
			continue
		}
		linked[name] = struct{}{}
		total++
		childContent := &unstructured.Unstructured{}
		childContent.SetGroupVersionKind(unifiedbootstrap.CommonSnapshotContentGVK())
		// Cached read of the child content (same For-informer GVK). A just-created/not-yet-synced child
		// missing from the cache is treated as pending (fail-closed), and the latch is one-way, so a stale
		// read can only delay it, never falsely latch it true.
		if err := r.Get(ctx, client.ObjectKey{Name: name}, childContent); err != nil {
			if errors.IsNotFound(err) {
				pendingNames = append(pendingNames, name)
				continue
			}
			return false, "", err
		}
		if persisted, _, _ := unstructured.NestedBool(childContent.Object, "status", "subtreeManifestsPersisted"); persisted {
			persistedCount++
			continue
		}
		pendingNames = append(pendingNames, name)
	}

	// Fail-closed: every declared non-leaf child must be linked into the published edge set before the
	// subtree can be considered persisted.
	declaredNames, declaredComplete, err := r.declaredNonLeafChildContentNames(ctx, parentContentObj)
	if err != nil {
		return false, "", err
	}
	if !declaredComplete {
		return false, "waiting for declared child snapshot graph to bind and link", nil
	}
	var unlinked []string
	for _, dn := range declaredNames {
		if _, ok := linked[dn]; !ok {
			unlinked = append(unlinked, dn)
		}
	}
	if len(unlinked) > 0 {
		return false, "waiting for declared child content to be linked: " + strings.Join(unlinked, ", "), nil
	}

	if len(pendingNames) > 0 {
		return false, "waiting for child manifests to persist: " + formatReadyProgress(persistedCount, total, pendingNames), nil
	}
	return true, "", nil
}

// declaredNonLeafChildContentNames resolves, from this content's owning snapshot (spec.snapshotRef ->
// status.childrenSnapshotRefs), the bound child SnapshotContent name of every declared non-leaf child.
// It is the authoritative "expected children" set used to fail-close ManifestsArchived against
// declared-but-unlinked children.
//
// Returns (names, complete, err):
//   - complete=true with names: every declared non-leaf child is resolved+bound (names may be empty for a
//     leaf node with no declared children).
//   - complete=false: a child is not yet resolvable/bound, or the owning snapshot is not observable yet
//     (pending, fail-closed; never treat an unverifiable set as archived).
//   - err: only for unexpected API errors.
//
// When spec.snapshotRef is entirely absent (Required by the CRD and set at every creation site; absence
// only occurs for synthetic/legacy objects) the declared set cannot be verified and the function falls
// back to the published-edges-only view (complete=true, no declared names).
func (r *SnapshotContentController) declaredNonLeafChildContentNames(ctx context.Context, contentObj *unstructured.Unstructured) ([]string, bool, error) {
	apiVersion, _, _ := unstructured.NestedString(contentObj.Object, "spec", "snapshotRef", "apiVersion")
	kind, _, _ := unstructured.NestedString(contentObj.Object, "spec", "snapshotRef", "kind")
	name, _, _ := unstructured.NestedString(contentObj.Object, "spec", "snapshotRef", "name")
	namespace, _, _ := unstructured.NestedString(contentObj.Object, "spec", "snapshotRef", "namespace")
	if apiVersion == "" || kind == "" || name == "" {
		return nil, true, nil
	}

	owner := &unstructured.Unstructured{}
	owner.SetGroupVersionKind(schema.FromAPIVersionAndKind(apiVersion, kind))
	// Deliberately uncached (APIReader): this owning Snapshot's status.childrenSnapshotRefs is the
	// AUTHORITATIVE declared-child set that fail-closes the one-way ManifestsArchived latch (see
	// aggregateChildrenManifestsArchived). Unlike the cache-missing child CONTENT reads above - which only
	// ever read as pending and therefore merely DELAY the latch - a stale owner can return a SMALLER
	// declared set that omits a just-declared child while declaredComplete still reports true, letting the
	// latch close True over an unlinked descendant subtree. Because the latch never re-opens, that is a
	// permanent duplicate-root-capture. The declared set must be read fresh from the API server.
	if err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, owner); err != nil {
		if errors.IsNotFound(err) {
			return nil, false, nil
		}
		return nil, false, err
	}

	rawRefs, _, err := unstructured.NestedSlice(owner.Object, "status", "childrenSnapshotRefs")
	if err != nil {
		return nil, false, err
	}
	names := make([]string, 0, len(rawRefs))
	for _, raw := range rawRefs {
		m, ok := raw.(map[string]interface{})
		if !ok {
			continue
		}
		ref := storagev1alpha1.SnapshotChildRef{}
		ref.APIVersion, _ = m["apiVersion"].(string)
		ref.Kind, _ = m["kind"].(string)
		ref.Name, _ = m["name"].(string)
		// Uncached (APIReader) for the same reason as the owner GET above: resolving each declared child
		// snapshot to its bound content name is part of building the authoritative declared set; a stale
		// resolution would weaken the fail-closed declared-vs-linked guard on the one-way archive latch.
		bound, rerr := usecase.ResolveChildSnapshotRefToBoundContentName(ctx, r.APIReader, ref, namespace)
		if rerr != nil {
			if stderrors.Is(rerr, usecase.ErrRunGraphChildNotBound) ||
				stderrors.Is(rerr, usecase.ErrRunGraphChildSnapshotNotFound) {
				return nil, false, nil
			}
			return nil, false, rerr
		}
		if bound == "" {
			return nil, false, nil
		}
		names = append(names, bound)
	}
	return names, true, nil
}

// terminalDataFailureReasons lists data/volume-leg Ready=False reasons treated as terminal (vs pending).
// ArtifactNotReady (VSC not yet readyToUse) is pending; the rest are terminal. The manifest leg sets its
// own terminal flag directly (ManifestCheckpointFailed) and does not go through this set.
var terminalDataFailureReasons = map[string]struct{}{
	snapshot.ReasonDataArtifactInvalid:      {},
	snapshot.ReasonDataArtifactNotSupported: {},
	snapshot.ReasonArtifactMissing:          {},
}

// neverRepeatsCaptureRequest reports whether snapshots of this kind are known not to create a deleted
// ManifestCaptureRequest again: the namespace Snapshot and the VolumeSnapshot, planned by storage-foundation.
func neverRepeatsCaptureRequest(gvk schema.GroupVersionKind) bool {
	return gvk == storagev1alpha1.SchemeGroupVersion.WithKind("Snapshot") ||
		gvk == schema.FromAPIVersionAndKind(snapshot.CSISnapshotAPIVersion, snapshot.KindVolumeSnapshot)
}

// captureRequestLost returns a failure message if the ManifestCaptureRequest of a snapshot was deleted before its
// checkpoint was published, and "" otherwise. Earlier versions deleted a failed request by TTL together with the reason
// of the failure. The name of the request is published after the request is created, and with the name published the
// controllers of these two kinds never create it again, so nothing would end the wait. A controller of another kind may
// do that, and a failure in between could not be taken back: the parent latches childrenSettled on it.
//
// The absence is confirmed past the cache. The content is read after the request: a request deleted because its
// checkpoint was handed over leaves the name of that checkpoint there.
func (r *SnapshotContentController) captureRequestLost(ctx context.Context, obj, owner *unstructured.Unstructured) (string, error) {
	if owner == nil || !neverRepeatsCaptureRequest(owner.GroupVersionKind()) ||
		!owner.GetDeletionTimestamp().IsZero() || usecase.IsUnstructuredImportMode(owner) {
		return "", nil
	}
	name := ownerDomainCaptureStateString(owner, "manifestCaptureRequestName")
	if name == "" {
		return "", nil
	}
	key := client.ObjectKey{Namespace: owner.GetNamespace(), Name: name}
	for _, reader := range []client.Reader{r.Client, r.APIReader} {
		if err := reader.Get(ctx, key, &ssv1alpha1.ManifestCaptureRequest{}); !errors.IsNotFound(err) {
			return "", err
		}
	}
	content := &storagev1alpha1.SnapshotContent{}
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(obj), content); err != nil {
		return "", client.IgnoreNotFound(err)
	}
	if content.Status.ManifestCheckpointName != "" {
		return "", nil
	}
	return manifestcapture.WithRecreateHint(fmt.Sprintf("ManifestCaptureRequest %s was deleted before its manifests were stored", key)), nil
}

// manifestPendingMessage tells the two waits apart while ManifestsReady is pending with the single reason
// ManifestCapturePending (no new reason is introduced: the reason set is a contract, the message is not).
//
// Waiting for the DECLARATION is not waiting for a capture: the leg latch is absent, so either the owning
// snapshot has not reached the planning barrier yet, or its capture state was replaced by a writer without
// the field and the core is restoring it from the published artifact. The domain SDK creates no request in
// that window, so "waiting for the checkpoint to be published" would send a reader looking for a capture
// that has not been asked for. Only domain-capture owners declare the latch — for an import or generic
// owner its absence means nothing, so those keep the plain wait.
func (r *SnapshotContentController) manifestPendingMessage(owner *unstructured.Unstructured) string {
	const waitingForCapture = "waiting for manifest capture checkpoint to be published"
	if owner == nil {
		return waitingForCapture
	}
	if !r.isDomainCaptureKind(owner.GetObjectKind().GroupVersionKind()) {
		return waitingForCapture
	}
	if _, found, _ := unstructured.NestedBool(owner.Object, "status", "captureState", "commonController", "manifestCaptured"); found {
		return waitingForCapture
	}
	return "waiting for the manifest capture leg to be declared on " + owner.GetKind() + " " + owner.GetNamespace() + "/" + owner.GetName() +
		" (not past the planning barrier, or its capture state was replaced and is being restored)"
}

func isTerminalDataFailure(reason string) bool {
	_, ok := terminalDataFailureReasons[reason]
	return ok
}

// fillOwnLegs evaluates this node's own legs into plan: ManifestsReady from the ManifestCheckpoint and
// DataReady from data artifacts. Children are not considered here. Sequencing (v1): the volume leg is
// only evaluated once the manifest leg is Ready; until then DataReady stays at its initial
// Unknown/ManifestCapturePending (not evaluated yet — not a volume failure). Independent leg evaluation
// is a future follow-up.
func (r *SnapshotContentController) fillOwnLegs(ctx context.Context, obj, owner *unstructured.Unstructured, plan *commonContentStatusPlan) error {
	mcpName, _, err := unstructured.NestedString(obj.Object, "status", "manifestCheckpointName")
	if err != nil {
		return err
	}
	if mcpName == "" {
		plan.manifestsReady = metav1.ConditionFalse
		lost, err := r.captureRequestLost(ctx, obj, owner)
		if err != nil {
			return err
		}
		if lost != "" {
			plan.manifestsFailed = true
			plan.manifestsReason = snapshot.ReasonManifestCheckpointFailed
			plan.manifestsMessage = lost
			return nil
		}
		plan.manifestsReason = snapshot.ReasonManifestCapturePending
		plan.manifestsMessage = r.manifestPendingMessage(owner)
		return nil
	}

	mcpReady, mcpFailed, mcpMessage, err := r.validateCommonContentManifestCheckpoint(ctx, obj, mcpName)
	if err != nil {
		return err
	}
	if mcpFailed {
		plan.manifestsReady = metav1.ConditionFalse
		plan.manifestsFailed = true
		plan.manifestsReason = snapshot.ReasonManifestCheckpointFailed
		plan.manifestsMessage = mcpMessage
		return nil
	}
	if !mcpReady {
		plan.manifestsReady = metav1.ConditionFalse
		plan.manifestsReason = snapshot.ReasonManifestCapturePending
		plan.manifestsMessage = mcpMessage
		return nil
	}

	// Manifest leg satisfied.
	plan.manifestsReady = metav1.ConditionTrue
	plan.manifestsReason = snapshot.ReasonCompleted
	plan.manifestsMessage = "manifest is ready"

	// Volume leg: evaluated only after the manifest leg is Ready (kept sequencing, v1).
	dataReady, dataReason, dataMessage, err := r.resolveDataReadiness(ctx, obj)
	if err != nil {
		return err
	}
	if !dataReady {
		plan.volumeReady = metav1.ConditionFalse
		plan.volumeReason = dataReason
		plan.volumeMessage = dataMessage
		plan.volumeFailed = isTerminalDataFailure(dataReason)
		return nil
	}

	plan.volumeReady = metav1.ConditionTrue
	plan.volumeReason = snapshot.ReasonCompleted
	plan.volumeMessage = "data is ready"
	return nil
}

// terminalChildContentFailureReasons lists child SnapshotContent Ready=False reasons treated as a
// terminal failure that must propagate up the ancestor chain as ChildrenFailed (INV-FAIL1).
// Any other Ready=False (e.g.
// ArtifactNotReady, ManifestCapturePending, ChildrenPending, or no Ready condition yet) is
// non-terminal and propagates as ChildrenPending so a transient child does not fail the tree.
var terminalChildContentFailureReasons = map[string]struct{}{
	snapshot.ReasonManifestCheckpointFailed: {},
	snapshot.ReasonDataArtifactInvalid:      {},
	snapshot.ReasonDataArtifactNotSupported: {},
	snapshot.ReasonArtifactMissing:          {},
	snapshot.ReasonVolumeCaptureFailed:      {},
	snapshot.ReasonDomainCaptureFailed:      {},
	snapshot.ReasonChildrenFailed:           {},
}

func isTerminalChildContentFailure(reason string) bool {
	_, ok := terminalChildContentFailureReasons[reason]
	return ok
}

// validateCommonContentChildren aggregates child SnapshotContent readiness for the parent Ready plan.
//
// Classification (INV-FAIL1): a child Ready=False with a terminal reason makes the parent
// ChildrenFailed immediately (terminal wins over pending regardless of ref order); any other
// not-Ready child (NotFound, no Ready condition, or non-terminal Ready=False) is collected as pending
// and surfaces as ChildrenPending only when no terminal failure exists. In both branches the
// message names the failed/pending child and carries its original Ready reason/message so a deeper
// leaf failure is not lost as the failure climbs the ancestor chain.
//
// Declared-vs-linked read barrier: orphan/residual-PVC children are ordinary domain children now,
// so they are covered by the generalized declared-non-leaf gate
// below (holds ChildrenReady=False/ChildrenLinkPending until every DECLARED child is linked into the
// frozen edge set) — there is no orphan-specific link gate anymore.
func (r *SnapshotContentController) validateCommonContentChildren(ctx context.Context, parentContentObj *unstructured.Unstructured) (bool, string, string, error) {
	rawRefs, _, err := unstructured.NestedSlice(parentContentObj.Object, "status", "childrenSnapshotContentRefs")
	if err != nil {
		return false, "", "", err
	}
	total := 0
	readyCount := 0
	var pendingNames []string
	// The pending child QUOTED in the aggregate message: the first ref, in the order the frozen edge set
	// lists them, whose Ready condition carries a reason. Selection is first-with-a-reason rather than
	// simply first because a child whose Ready has not been written yet states nothing, and quoting it
	// would replace a sibling's real cause with silence (a child missing from the cache is skipped even
	// earlier — it has no condition to read at all). The rest stay named in the progress list, as before:
	// one cause is actionable, five nested ones are not.
	var quotedChild, quotedLeaf, quotedLeafReason, quotedLeafMessage string
	linked := make(map[string]struct{}, len(rawRefs))
	for _, raw := range rawRefs {
		refMap, ok := raw.(map[string]interface{})
		if !ok {
			continue
		}
		name, _ := refMap["name"].(string)
		if name == "" {
			continue
		}
		linked[name] = struct{}{}
		total++
		childContent := &unstructured.Unstructured{}
		childContent.SetGroupVersionKind(unifiedbootstrap.CommonSnapshotContentGVK())
		// Cached read of the child content (same For-informer GVK). A cache-missing child is collected as
		// pending (fail-closed -> ChildrenPending), so a stale read delays the parent's Ready rather than
		// asserting it.
		if err := r.Get(ctx, client.ObjectKey{Name: name}, childContent); err != nil {
			if errors.IsNotFound(err) {
				pendingNames = append(pendingNames, name)
				continue
			}
			return false, "", "", err
		}
		childLike, err := snapshot.ExtractSnapshotContentLike(childContent)
		if err != nil {
			return false, "", "", err
		}
		if snapshot.IsReady(childLike) {
			readyCount++
			continue
		}
		readyCond := snapshot.GetCondition(childLike, snapshot.ConditionReady)
		if readyCond != nil && readyCond.Status == metav1.ConditionFalse && isTerminalChildContentFailure(readyCond.Reason) {
			// Terminal wins over pending regardless of ref order: build the canonical leaf-chain message
			// (direct child = this child; leaf/reason/message pinned to the original failed leaf below).
			leaf, leafReason, leafMessage := childTerminalLeafInfo(name, readyCond)
			return false, snapshot.ReasonChildrenFailed,
				buildChildrenFailedMessage(name, leaf, leafReason, leafMessage), nil
		}
		pendingNames = append(pendingNames, name)
		if quotedChild == "" && readyCond != nil && readyCond.Reason != "" {
			quotedChild = name
			quotedLeaf, quotedLeafReason, quotedLeafMessage = childPendingLeafInfo(name, readyCond)
		}
	}
	if len(pendingNames) > 0 {
		message := "waiting for child snapshot contents: " + formatReadyProgress(readyCount, total, pendingNames)
		if quotedChild != "" {
			// Carry the waiting child's OWN reason and message up the tree. Without it an ancestor reports
			// only which node it is waiting for, and the cause — which the leaf already knows, e.g. an import
			// whose DataImport will not deliver — is reachable nowhere on the path a reader starts from.
			// Appended after the progress fragment so everything that read this message before still finds
			// what it read; the quote is the last clause, which is also what lets an ancestor re-quote the
			// pinned leaf instead of nesting this whole message (parseChildrenPendingLeaf).
			message += "; " + buildChildrenPendingMessage(quotedChild, quotedLeaf, quotedLeafReason, quotedLeafMessage)
		}
		return false, snapshot.ReasonChildrenPending, message, nil
	}

	// Read barrier (eager shells): with eager content creation a parent
	// shell can exist with DECLARED non-leaf children but an empty/partial childrenSnapshotContentRefs edge
	// set, so total==0 must NOT read as ChildrenReady=True for such a node — that would flip a subtree Ready
	// before its children are linked. Hold ChildrenReady=False (ChildrenLinkPending, fail-closed) until every
	// DECLARED non-leaf child is linked into the frozen edge set. This generalizes the orphan-only gate below
	// to ALL declared children.
	//
	// Skip once status.subtreeManifestsPersisted is latched true: that monotonic latch is set only after the
	// SAME declared-vs-linked check (aggregateChildrenSubtreeManifestsPersisted, on the same
	// declaredNonLeafChildContentNames source) already proved every declared non-leaf child is linked, so the
	// read barrier is redundant then. Using the latch as the guard also prevents re-gating a completed subtree
	// whose owning Snapshot is later gone (recycle-bin): the owner becomes unobservable
	// (declaredComplete=false), which would otherwise fail-close a content that is already complete. (Ready=True
	// implies the latch is true, so this subsumes an alreadyReady guard.)
	if subtreeLatched, _, _ := unstructured.NestedBool(parentContentObj.Object, "status", "subtreeManifestsPersisted"); !subtreeLatched {
		declared, declaredComplete, derr := r.declaredNonLeafChildContentNames(ctx, parentContentObj)
		if derr != nil {
			return false, "", "", derr
		}
		if !declaredComplete {
			return false, snapshot.ReasonChildrenLinkPending,
				"waiting for declared child snapshot contents to resolve and link", nil
		}
		var unlinkedDeclared []string
		for _, n := range declared {
			if _, ok := linked[n]; !ok {
				unlinkedDeclared = append(unlinkedDeclared, n)
			}
		}
		if len(unlinkedDeclared) > 0 {
			return false, snapshot.ReasonChildrenLinkPending,
				"waiting for declared child content to be linked: " + strings.Join(unlinkedDeclared, ", "), nil
		}
	}

	if total == 0 {
		return true, "", "no child content", nil
	}
	return true, "", fmt.Sprintf("%d/%d child content ready", readyCount, total), nil
}

// reconcileChildContentEdges is the aggregator's writer of the DOMAIN/generic/import child edges in
// status.childrenSnapshotContentRefs (INV-CONTENT-CHILDREN-1). It
// projects this content's child edges from its owning snapshot's status.childrenSnapshotRefs: each declared
// child (domain/generic/import, incl. orphan/residual-PVC VolumeSnapshot children — all ordinary domain
// children now) -> its bound child SnapshotContent name (all-or-nothing per pass, requeue until
// every declared child is bound).
//
// The write is the ATOMIC FROZEN-SET write (INV-CONTENT-CHILDREN-2): the field transitions
// empty -> complete in one transition and is immutable thereafter (frozen-set CEL). Because that transition
// is irreversible, it MUST NOT run until the owner's DECLARED child set is itself frozen: a Capture owner
// publishes childrenSnapshotRefs INCREMENTALLY while planning (domain children first, then the residual/
// orphan VolumeSnapshot wave) and only freezes the declared set at barrier 1 (phase >= Planned). Freezing
// the edge set on that partial view would permanently strand a later-declared child (e.g. the orphan
// VolumeSnapshot) as unlinked -> ChildrenLinkPending forever. The ownerChildSetFrozen gate enforces this:
// a Capture owner is projected only once its phase is Planned/Finished (or terminal Failed), mirroring the
// SDK childrenSetFrozen semantics; Import owners have no capture phase and write childrenSnapshotRefs
// atomically, so they are frozen from the start and always project. Past the gate the
// all-or-nothing publish still waits until every declared child snapshot has bound its content — which,
// because the declared set is frozen, is exactly the complete set. It runs decoupled from the condition
// MergeFrom in reconcileCommonSnapshotContentStatus (a separate optimistic-locked status patch), matching
// the previous external publishers; the 500 ms self-requeue while !ready plus the child-content watch drive
// convergence.
func (r *SnapshotContentController) reconcileChildContentEdges(ctx context.Context, contentObj, owner *unstructured.Unstructured, ownerNamespace string, ownerFound bool) (requeue bool, err error) {
	if !ownerFound {
		// spec.snapshotRef absent (synthetic/legacy) or the owner is not observable yet: nothing to
		// project this pass (fail-soft, same as the removed publishers' pending path).
		return false, nil
	}
	rawRefs, _, err := unstructured.NestedSlice(owner.Object, "status", "childrenSnapshotRefs")
	if err != nil {
		return false, err
	}
	childRefs := snapshotChildRefsFromRaw(rawRefs)
	namespace := ownerNamespace

	// Gate the atomic frozen-set write on the owner's DECLARED child set being frozen (see the doc comment).
	// A Capture owner publishes childrenSnapshotRefs incrementally while planning and only freezes the set at
	// Planned; projecting before then would freeze an INCOMPLETE edge set (the frozen-set CEL makes it immutable
	// once non-empty), permanently stranding a later-declared child (e.g. the orphan/residual VolumeSnapshot)
	// as unlinked -> ChildrenLinkPending forever. Requeue until the owner freezes; Import owners have no
	// capture phase, so ownerChildSetFrozen returns true for them and preserves today's behavior.
	if !ownerChildSetFrozen(owner) {
		return true, nil
	}

	// Steady-state short-circuit (perf, INV-CONTENT-CHILDREN-1/2). Edges are 1:1 with the
	// owner's declared children (each declared child -> its bound child-content edge, deduped by name), and
	// the owner's childrenSnapshotRefs is set-once at Planned, so the published set can never exceed the
	// declared set. Once it reaches the declared count the edge set is COMPLETE, frozen, and stable — there
	// is nothing left to add (and the frozen-set CEL would reject any change). Returning here (using only
	// the in-memory content, no API reads) avoids the per-child uncached resolution
	// (ResolveChildSnapshotRefToBoundContentName) on every 500 ms readiness self-requeue, which a node keeps
	// issuing for its whole not-ready lifetime while it waits on the subtree archive latch. Without this an
	// otherwise-idle steady state hammered the apiserver and starved unrelated reconciles (observed as
	// envtest client-rate-limiter timeouts under the parallel integration suite).
	currentEdges, _, _ := unstructured.NestedSlice(contentObj.Object, "status", "childrenSnapshotContentRefs")
	if len(currentEdges) >= len(childRefs) {
		return false, nil
	}

	contentName := contentObj.GetName()

	// All declared children (domain/generic/import, incl. orphan/residual-PVC VolumeSnapshot children):
	// resolves each to its bound child content, ensures the parent->child lifecycle ownerRef, all-or-nothing
	// publish.
	published, err := PublishSnapshotContentChildrenFromSnapshotRefs(ctx, r.Client, r.APIReader, namespace, contentName, childRefs)
	if err != nil {
		return false, err
	}
	if !published {
		requeue = true
	}
	return requeue, nil
}

// ownerChildSetFrozen reports whether the owning snapshot's declared child set (status.childrenSnapshotRefs)
// is complete and immutable, so the aggregator may perform the ATOMIC frozen-set write of
// status.childrenSnapshotContentRefs (reconcileChildContentEdges).
//
// Capture owners publish childrenSnapshotRefs INCREMENTALLY while planning (domain children first, then the
// residual/orphan VolumeSnapshot wave) and only freeze the declared set at barrier 1 (phase >= Planned);
// Failed is terminal (a failed snapshot never re-plans). This mirrors the SDK childrenSetFrozen semantics
// (pkg/snapshotsdk: Planned/Finished/Failed are frozen). Import owners have no capture phase —
// their childrenSnapshotRefs is written atomically (import upload) — so their set is frozen
// from the start and they always project.
func ownerChildSetFrozen(owner *unstructured.Unstructured) bool {
	if usecase.IsUnstructuredImportMode(owner) {
		return true
	}
	phase, _, _ := unstructured.NestedString(owner.Object, "status", "captureState", "domainSpecificController", "phase")
	switch storagev1alpha1.SnapshotCapturePhase(phase) {
	case storagev1alpha1.SnapshotCapturePhasePlanned,
		storagev1alpha1.SnapshotCapturePhaseFinished,
		storagev1alpha1.SnapshotCapturePhaseFailed:
		return true
	default:
		return false
	}
}

// reconcileManifestCheckpointNameProjection is the aggregator's writer of status.manifestCheckpointName
// (INV-CONTENT-WRITER-1). It projects the manifest leg
// pointer from the owning snapshot's ManifestCaptureRequest so the aggregator — not the binder — is the
// sole writer of the field that fillOwnLegs then validates (MCP Ready + ownership handoff onto the content).
//
// Root and domain capture owners are one code path: the manifest SDK (EnsureManifestCapture) publishes BOTH
// the root-namespace MCR name and every domain MCR name into the owner's
// status.captureState.domainSpecificController.manifestCaptureRequestName, which is read here. Orphan/
// residual-PVC VolumeSnapshot children are ordinary domain owners now:
// their storage-foundation VS domain controller requests the manifest MCR and publishes its name the same
// way, so this one projection path covers them too — there is no orphan carve-out.
//
// Latch semantics (mirrors the guard the binder documented at ensureSnapshotContentLinks): once published,
// the name is a durable pointer that is never re-derived by chasing a now-deleted MCR. The MCR is a
// core-internal execution handle the binder deletes only AFTER the content durably owns a Ready MCP
// (ManifestCaptureRequestSafeToDelete gates on content.status.manifestCheckpointName + a Ready MCP owned by
// the content), so the MCR is guaranteed to still exist when this projection first needs it — there is no
// publish-vs-delete race. A post-handoff NotFound therefore means "already published, MCR reaped": keep the
// pointer, do not requeue. A pre-publish NotFound (or an MCR whose CheckpointName the checkpoint controller
// has not claimed yet) means "not captured yet": requeue (also covered by the !ready self-requeue).
func (r *SnapshotContentController) reconcileManifestCheckpointNameProjection(ctx context.Context, contentObj, owner *unstructured.Unstructured, ownerNamespace string, ownerFound bool) (requeue bool, err error) {
	if !ownerFound {
		// spec.snapshotRef absent (synthetic/legacy) or owner not observable yet: nothing to project.
		return false, nil
	}
	if usecase.IsUnstructuredImportMode(owner) {
		// Import owners have no MCR: the manifest leg is UPLOADED (a reconstructed ManifestCheckpoint keyed
		// to the owner UID), not captured. The aggregator is the single writer here too,
		// projecting the deterministic reconstructed name once the upload endpoint has created
		// the checkpoint — the import controllers (root snapshot / generic leaf / VolumeSnapshot) no longer
		// publish it.
		return r.projectImportManifestCheckpointName(ctx, contentObj, owner)
	}
	namespace := ownerNamespace
	mcrName, _, err := unstructured.NestedString(owner.Object, "status", "captureState", "domainSpecificController", "manifestCaptureRequestName")
	if err != nil {
		return false, err
	}
	if mcrName == "" {
		// Owner has not requested manifest capture yet (pre-Planned, or an import owner whose manifest is
		// uploaded rather than captured): nothing to project this pass.
		return false, nil
	}
	published, _, err := unstructured.NestedString(contentObj.Object, "status", "manifestCheckpointName")
	if err != nil {
		return false, err
	}
	mcr := &ssv1alpha1.ManifestCaptureRequest{}
	if getErr := r.Get(ctx, client.ObjectKey{Namespace: namespace, Name: mcrName}, mcr); getErr != nil {
		if errors.IsNotFound(getErr) {
			// Post-publish: MCR reaped after a durable handoff -> keep the latched pointer, no requeue.
			// Pre-publish: MCR not created yet -> requeue until it appears.
			return published == "", nil
		}
		return false, getErr
	}
	if mcr.Status.CheckpointName == "" {
		// MCR exists but the checkpoint controller has not claimed the deterministic name yet.
		return published == "", nil
	}
	if published == mcr.Status.CheckpointName {
		return false, nil
	}
	if published != "" {
		// Once published the name is a durable pointer: a later ManifestCaptureRequest (a recapture
		// attempt after the owner's captureState was wiped) must not move it. Divergence is diagnostic
		// only — returning an error here would abort the whole content status reconcile.
		r.notePublishedIdentityHeld(ctx, contentObj, heldLegManifests,
			fmt.Sprintf("status.manifestCheckpointName stays %q, not %q", published, mcr.Status.CheckpointName))
		return false, nil
	}
	if pubErr := PublishSnapshotContentManifestCheckpointName(ctx, r.Client, contentObj.GetName(), mcr.Status.CheckpointName); pubErr != nil {
		return false, pubErr
	}
	return false, nil
}

// projectImportManifestCheckpointName is the import twin of the MCR-based capture projection: it publishes
// status.manifestCheckpointName from the deterministic reconstructed ManifestCheckpoint name
// (usecase.ReconstructedManifestCheckpointName keyed to the owner UID) that the manifests-and-children-refs
// -upload endpoint creates out-of-band. It is the sole writer of the import manifest leg.
// Until the checkpoint exists there is nothing to publish: requeue while
// unpublished (the 500 ms self-requeue also covers it), and once published the pointer is a durable latch —
// a later NotFound (the checkpoint reaped after the SnapshotContent handoff) keeps the pointer.
func (r *SnapshotContentController) projectImportManifestCheckpointName(ctx context.Context, contentObj, owner *unstructured.Unstructured) (requeue bool, err error) {
	published, _, err := unstructured.NestedString(contentObj.Object, "status", "manifestCheckpointName")
	if err != nil {
		return false, err
	}
	mcpName := usecase.ReconstructedManifestCheckpointName(owner.GetUID(), "")
	mcp := &ssv1alpha1.ManifestCheckpoint{}
	if getErr := r.Get(ctx, client.ObjectKey{Name: mcpName}, mcp); getErr != nil {
		if errors.IsNotFound(getErr) {
			// Pre-publish: the upload endpoint has not reconstructed the checkpoint yet -> requeue until it
			// appears. Post-publish: reaped after the content handoff -> keep the latched pointer, no requeue.
			return published == "", nil
		}
		return false, getErr
	}
	if published == mcpName {
		return false, nil
	}
	if published != "" {
		r.notePublishedIdentityHeld(ctx, contentObj, heldLegManifests,
			fmt.Sprintf("status.manifestCheckpointName stays %q, not %q", published, mcpName))
		return false, nil
	}
	if pubErr := PublishSnapshotContentManifestCheckpointName(ctx, r.Client, contentObj.GetName(), mcpName); pubErr != nil {
		return false, pubErr
	}
	return false, nil
}

// ownerSnapshot resolves this content's owning snapshot via spec.snapshotRef and returns the owner object
// plus its namespace. found=false when spec.snapshotRef is absent (synthetic/legacy content) or the owner
// is not observable yet (NotFound, fail-soft). The owner is read fresh from the API server (APIReader) so a
// just-published status field (childrenSnapshotRefs / manifestCaptureRequestName) is never missed.
func (r *SnapshotContentController) ownerSnapshot(ctx context.Context, contentObj *unstructured.Unstructured) (*unstructured.Unstructured, string, bool, error) {
	apiVersion, _, _ := unstructured.NestedString(contentObj.Object, "spec", "snapshotRef", "apiVersion")
	kind, _, _ := unstructured.NestedString(contentObj.Object, "spec", "snapshotRef", "kind")
	name, _, _ := unstructured.NestedString(contentObj.Object, "spec", "snapshotRef", "name")
	namespace, _, _ := unstructured.NestedString(contentObj.Object, "spec", "snapshotRef", "namespace")
	if apiVersion == "" || kind == "" || name == "" {
		return nil, "", false, nil
	}
	owner := &unstructured.Unstructured{}
	owner.SetGroupVersionKind(schema.FromAPIVersionAndKind(apiVersion, kind))
	if err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, owner); err != nil {
		if errors.IsNotFound(err) {
			return nil, "", false, nil
		}
		return nil, "", false, err
	}
	return owner, namespace, true, nil
}

// latchBoundSnapshotDeletedForMissingOwner is the deletion-event fallback for snapshot kinds that do not
// hold their CR in Terminating with a finalizer. ownerSnapshot has already established an authoritative
// NotFound before this helper is called. A complete snapshotRef including UID proves that the content was
// bound to a concrete snapshot instance; synthetic/legacy contents without that identity keep the previous
// fail-soft behavior.
//
// The latch is monotonic and patched from a fresh APIReader object with optimistic locking. Besides opening
// the recycle-bin re-point gate, this status write wakes the parent SnapshotContent through the existing
// child-content watch, so lost-child detection runs immediately even when the parent was already Ready=True
// and had stopped self-requeueing.
func (r *SnapshotContentController) latchBoundSnapshotDeletedForMissingOwner(
	ctx context.Context,
	contentObj *unstructured.Unstructured,
) (latched, changed bool, err error) {
	apiVersion, _, _ := unstructured.NestedString(contentObj.Object, "spec", "snapshotRef", "apiVersion")
	kind, _, _ := unstructured.NestedString(contentObj.Object, "spec", "snapshotRef", "kind")
	name, _, _ := unstructured.NestedString(contentObj.Object, "spec", "snapshotRef", "name")
	uid, _, _ := unstructured.NestedString(contentObj.Object, "spec", "snapshotRef", "uid")
	if apiVersion == "" || kind == "" || name == "" || uid == "" {
		return false, false, nil
	}

	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := &storagev1alpha1.SnapshotContent{}
		if getErr := r.APIReader.Get(ctx, client.ObjectKey{Name: contentObj.GetName()}, current); getErr != nil {
			return getErr
		}
		if current.Status.BoundSnapshotDeleted {
			latched = true
			return nil
		}

		base := current.DeepCopy()
		current.Status.BoundSnapshotDeleted = true
		if patchErr := r.Status().Patch(
			ctx,
			current,
			client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}),
		); patchErr != nil {
			return patchErr
		}
		latched = true
		changed = true
		return nil
	})
	return latched, changed, err
}

// snapshotChildRefsFromRaw converts the unstructured status.childrenSnapshotRefs slice into typed
// SnapshotChildRef values (apiVersion/kind/name). Non-map entries are skipped; missing string fields
// default to empty. Shared by the edge-write projection (reconcileChildContentEdges) and the orphan-link
// read barrier (unlinkedOrphanChildContents) so the parse stays in one place.
func snapshotChildRefsFromRaw(rawRefs []interface{}) []storagev1alpha1.SnapshotChildRef {
	refs := make([]storagev1alpha1.SnapshotChildRef, 0, len(rawRefs))
	for _, raw := range rawRefs {
		m, ok := raw.(map[string]interface{})
		if !ok {
			continue
		}
		ref := storagev1alpha1.SnapshotChildRef{}
		ref.APIVersion, _ = m["apiVersion"].(string)
		ref.Kind, _ = m["kind"].(string)
		ref.Name, _ = m["name"].(string)
		refs = append(refs, ref)
	}
	return refs
}

// childTerminalLeafInfo distills a terminal child's Ready condition into the original failed leaf's
// (leaf, reason, message). If the child itself failed on ChildrenFailed (intermediate node), the leaf
// info is parsed from the child's canonical message; otherwise the child is the failed leaf.
func childTerminalLeafInfo(childName string, readyCond *metav1.Condition) (leaf, reason, message string) {
	if readyCond.Reason == snapshot.ReasonChildrenFailed {
		if l, r, m, ok := parseChildrenFailedLeaf(readyCond.Message); ok {
			return l, r, m
		}
	}
	return childName, readyCond.Reason, readyCond.Message
}

// childPendingLeafInfo is childTerminalLeafInfo for a child that is merely WAITING: it distills the child's
// Ready condition into the (leaf, reason, message) an ancestor quotes. An intermediate child that is itself
// waiting on its children (ChildrenPending) already quotes the deepest waiting leaf, so parsing that quote
// out keeps the ancestor's message the same size instead of wrapping one whole message per tree level; any
// other child is the waiting leaf itself.
func childPendingLeafInfo(childName string, readyCond *metav1.Condition) (leaf, reason, message string) {
	if readyCond.Reason == snapshot.ReasonChildrenPending {
		if l, r, m, ok := parseChildrenPendingLeaf(readyCond.Message); ok {
			return l, r, m
		}
	}
	return childName, readyCond.Reason, readyCond.Message
}

func (r *SnapshotContentController) ensureChildSnapshotContentOwnedByParent(ctx context.Context, childName string, parentContentObj *unstructured.Unstructured) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		child := &storagev1alpha1.SnapshotContent{}
		if err := r.Get(ctx, client.ObjectKey{Name: childName}, child); err != nil {
			return err
		}
		parent := &storagev1alpha1.SnapshotContent{}
		parent.Name = parentContentObj.GetName()
		parent.UID = parentContentObj.GetUID()
		_, err := controllercommon.EnsureLifecycleOwnerRef(ctx, r.Client, child, controllercommon.SnapshotContentOwnerReference(parent))
		return err
	})
}

func (r *SnapshotContentController) validateCommonContentManifestCheckpoint(ctx context.Context, contentObj *unstructured.Unstructured, mcpName string) (bool, bool, string, error) {
	resolvedMCPName, ready, failed, msg, err := r.resolveManifestCheckpointReady(ctx, mcpName)
	if err != nil {
		return false, false, "", err
	}
	if !ready {
		return ready, failed, msg, nil
	}
	if err := r.ensureManifestCheckpointOwnedByContent(ctx, resolvedMCPName, contentObj); err != nil {
		return false, false, "", err
	}
	// Phase 2a chunk integrity by exact ref (no list/watch, get-only): every chunk named in
	// MCP.status.chunks[] must still exist. A missing chunk is a terminal integrity loss of the
	// published checkpoint -> ManifestCheckpointFailed (propagates as ChildrenFailed). Chunk deletion
	// does NOT wake reconcile (no chunk watch by design); correctness is produced here on every
	// reconcile, and the read/download/archive path fails immediately on use regardless.
	missingChunk, chunkErr := r.firstMissingManifestCheckpointChunk(ctx, resolvedMCPName)
	if chunkErr != nil {
		return false, false, "", chunkErr
	}
	if missingChunk != "" {
		return false, true, fmt.Sprintf("ManifestCheckpoint %s references missing chunk %s", resolvedMCPName, missingChunk), nil
	}
	return true, false, msg, nil
}

// firstMissingManifestCheckpointChunk validates chunk EXISTENCE by exact ref from MCP.status.chunks[].
// It deliberately does NOT read/decode chunk content (.spec.data) or verify checksums — content/integrity
// validation belongs to the explicit read/download/archive path, not to every reconcile. The MCP itself is
// read from the cache (its informer is already running: ensureManifestCheckpointOwnedByContent does a
// cached Get on it). Each chunk, however, is fetched metadata-only (PartialObjectMetadata) via the
// APIReader (direct, uncached) on purpose: a cached chunk Get would force the controller cache to start a
// ManifestCheckpointContentChunk informer (implicit list/watch), which Phase 2a avoids (chunks keep
// get-only RBAC). It stops at the first chunk that is NotFound and returns its name; transient
// (non-NotFound) errors are returned so reconcile requeues instead of falsely failing the tree.
func (r *SnapshotContentController) firstMissingManifestCheckpointChunk(ctx context.Context, mcpName string) (string, error) {
	mcp := &ssv1alpha1.ManifestCheckpoint{}
	if err := r.Get(ctx, client.ObjectKey{Name: mcpName}, mcp); err != nil {
		if errors.IsNotFound(err) {
			// MCP vanished between checks; resolveManifestCheckpointReady reclassifies on the next reconcile.
			return "", nil
		}
		return "", err
	}
	chunkGVK := schema.GroupVersionKind{
		Group:   ssv1alpha1.SchemeGroupVersion.Group,
		Version: ssv1alpha1.SchemeGroupVersion.Version,
		Kind:    "ManifestCheckpointContentChunk",
	}
	for _, ch := range mcp.Status.Chunks {
		if ch.Name == "" {
			continue
		}
		meta := &metav1.PartialObjectMetadata{}
		meta.SetGroupVersionKind(chunkGVK)
		if err := r.APIReader.Get(ctx, client.ObjectKey{Name: ch.Name}, meta); err != nil {
			if errors.IsNotFound(err) {
				return ch.Name, nil
			}
			return "", err
		}
	}
	return "", nil
}

// ensureManifestCheckpointOwnedByContent makes the published ManifestCheckpoint controller-owned by this
// SnapshotContent. On the CAPTURE path this is the handoff from the MCR execution ObjectKeeper; on the
// IMPORT path the reconstructed MCP is already born owned by this content (bind-first — no ObjectKeeper
// backstop), so the handoff degenerates to a no-op verification (changed=false). A conflicting existing
// SnapshotContent owner fails closed.
func (r *SnapshotContentController) ensureManifestCheckpointOwnedByContent(ctx context.Context, mcpName string, contentObj *unstructured.Unstructured) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		mcp := &ssv1alpha1.ManifestCheckpoint{}
		if err := r.Get(ctx, client.ObjectKey{Name: mcpName}, mcp); err != nil {
			return err
		}
		ownerRef := metav1.OwnerReference{
			APIVersion: storagev1alpha1.SchemeGroupVersion.String(),
			Kind:       "SnapshotContent",
			Name:       contentObj.GetName(),
			UID:        contentObj.GetUID(),
			Controller: func() *bool { b := true; return &b }(),
		}
		refs, changed, err := snapshotContentControllerOwnerRefsForHandoff(mcp.OwnerReferences, ownerRef)
		if err != nil {
			return fmt.Errorf("ManifestCheckpoint %s: %w", mcpName, err)
		}
		if !changed {
			// Already controller-owned by this SnapshotContent (import: from birth; capture: prior handoff).
			return nil
		}
		base := mcp.DeepCopy()
		mcp.OwnerReferences = refs
		return r.Patch(ctx, mcp, client.MergeFrom(base))
	})
}

// selfHealDataArtifactOwnerRefs re-asserts the handoff state — SnapshotContent ownerRef, durable
// deletionPolicy and delete protection — on every VolumeSnapshotContent referenced by status.dataRefs[]
// (truth). This keeps ownerRef-only wake-up reliable without using
// dataRefs as a wake-up routing index (INV-OWNCHAIN). It reuses the same handoff owner-ref shape as the
// snapshot-side publisher (Controller=true, kind SnapshotContent) so the two writers converge and never
// flip-flop. It is best-effort: missing VSC is left to data readiness (ArtifactMissing), a deleting VSC
// is not patched, and any error is logged but does not fail reconcile or touch status.
func (r *SnapshotContentController) selfHealDataArtifactOwnerRefs(ctx context.Context, obj *unstructured.Unstructured) {
	logger := log.FromContext(ctx)
	contentLike, err := snapshot.ExtractSnapshotContentLike(obj)
	if err != nil {
		return
	}
	content := &storagev1alpha1.SnapshotContent{}
	content.Name = obj.GetName()
	content.UID = obj.GetUID()
	// The owner references travel with it: they are how the handoff recognises the content that merely
	// wraps somebody else's artifact and must leave that artifact alone. Dropping them here would make
	// this path re-parent an artifact the publish path deliberately did not touch.
	content.OwnerReferences = obj.GetOwnerReferences()
	for _, binding := range contentLike.GetStatusDataRefs() {
		art := binding.Artifact
		if art.Kind != kindVolumeSnapshotContent || art.Name == "" {
			continue
		}
		vsc := &unstructured.Unstructured{}
		vsc.SetGroupVersionKind(volumeSnapshotContentGVK())
		if getErr := r.Get(ctx, client.ObjectKey{Name: art.Name}, vsc); getErr != nil {
			if !errors.IsNotFound(getErr) {
				logger.V(1).Info("self-heal: failed to get VolumeSnapshotContent; revalidation will backstop",
					"vsc", art.Name, "err", getErr.Error())
			}
			continue
		}
		if !vsc.GetDeletionTimestamp().IsZero() {
			// Deleting artifact: do not repair ownerRef; data readiness handles it.
			continue
		}
		if healErr := ensureVolumeSnapshotContentOwnedByContent(ctx, r.Client, art.Name, content); healErr != nil {
			logger.V(1).Info("self-heal: failed to ensure VolumeSnapshotContent ownerRef; wake-up may be degraded until next reconcile",
				"vsc", art.Name, "err", healErr.Error())
		}
	}
}

func snapshotContentControllerOwnerRefsForHandoff(existing []metav1.OwnerReference, desired metav1.OwnerReference) ([]metav1.OwnerReference, bool, error) {
	out := make([]metav1.OwnerReference, 0, len(existing)+1)
	desiredSet := false
	for _, ref := range existing {
		if ref.APIVersion == storagev1alpha1.SchemeGroupVersion.String() && ref.Kind == "SnapshotContent" {
			if ref.Name != desired.Name || (ref.UID != "" && desired.UID != "" && ref.UID != desired.UID) {
				return nil, false, fmt.Errorf("already owned by SnapshotContent %s", ref.Name)
			}
			if !desiredSet {
				out = append(out, desired)
				desiredSet = true
			}
			continue
		}
		if ref.Controller != nil && *ref.Controller {
			// Handoff replaces the old controller owner (for example ObjectKeeper or child Snapshot)
			// with SnapshotContent while preserving non-controller references.
			continue
		}
		out = append(out, ref)
	}
	if !desiredSet {
		out = append(out, desired)
	}
	return out, !controllercommon.OwnerReferencesEqual(existing, out), nil
}

// resolveManifestCheckpointReady reads the published ManifestCheckpoint (truth = status.manifestCheckpointName)
// and classifies it for the requests leg. Phase 2a uses only the current MCP state (no Ready-watermark):
//   - NotFound / no Ready condition / Ready=False non-terminal -> pending (ManifestCapturePending). NotFound is
//     a legitimate initial window because manifestCheckpointName is published before the MCP is created.
//   - Ready=False with terminal Failed reason -> failed (ManifestCheckpointFailed), original MCP message kept.
//   - Ready=True -> ready.
//
// Returns (resolvedName, ready, failed, message, error).
func (r *SnapshotContentController) resolveManifestCheckpointReady(ctx context.Context, mcpName string) (string, bool, bool, string, error) {
	mcp := &ssv1alpha1.ManifestCheckpoint{}
	// Cached read: the MCP informer is already started (ensureManifestCheckpointOwnedByContent reads it
	// via the cache), so this forces no new watch. A stale/absent MCP keeps the manifest leg pending
	// (fail-closed), which the self-requeue resolves once the cache catches up.
	if err := r.Get(ctx, client.ObjectKey{Name: mcpName}, mcp); err != nil {
		if errors.IsNotFound(err) {
			return mcpName, false, false, fmt.Sprintf("waiting for ManifestCheckpoint %s to become Ready", mcpName), nil
		}
		return "", false, false, "", err
	}
	cond := meta.FindStatusCondition(mcp.Status.Conditions, ssv1alpha1.ManifestCheckpointConditionTypeReady)
	if cond == nil {
		return mcp.Name, false, false, fmt.Sprintf("waiting for ManifestCheckpoint %s to become Ready", mcp.Name), nil
	}
	if cond.Status == metav1.ConditionTrue {
		return mcp.Name, true, false, cond.Message, nil
	}
	if cond.Status == metav1.ConditionFalse && cond.Reason == ssv1alpha1.ManifestCheckpointConditionReasonFailed {
		return mcp.Name, false, true, cond.Message, nil
	}
	return mcp.Name, false, false, fmt.Sprintf("waiting for ManifestCheckpoint %s to become Ready", mcp.Name), nil
}

// ownerManifestCaptured reports the owning snapshot's monotonic commonController.manifestCaptured latch
// (status.captureState.commonController.manifestCaptured). Once true, this node's manifest artifact was
// produced and its content's manifestCheckpointName published, so the publish-before-create window is
// closed. A nil owner (ownerless/bucket content or the exported test entry) reports false — i.e. behaves as
// pre-capture, where a missing MCP stays the non-terminal ManifestCapturePending.
func ownerManifestCaptured(owner *unstructured.Unstructured) bool {
	if owner == nil {
		return false
	}
	v, _, _ := unstructured.NestedBool(owner.Object, "status", "captureState", "commonController", "manifestCaptured")
	return v
}

// publishedManifestCheckpointGone confirms via an UNCACHED APIReader read that the named ManifestCheckpoint
// is genuinely absent from the API server (not merely missing from the controller cache). It is called only
// after a cached read already found the manifest leg not-ready AND the owner's manifest-capture latch is
// set (see reconcileCommonSnapshotContentStatus), so it adds no GET on the happy path and never terminally
// fails the tree on cache staleness. The uncached read mirrors firstMissingManifestCheckpointChunk's
// APIReader chunk existence check (Phase 2a keeps get-only, no MCP list/watch beyond the existing informer).
func (r *SnapshotContentController) publishedManifestCheckpointGone(ctx context.Context, mcpName string) (bool, error) {
	mcp := &ssv1alpha1.ManifestCheckpoint{}
	if err := r.APIReader.Get(ctx, client.ObjectKey{Name: mcpName}, mcp); err != nil {
		if errors.IsNotFound(err) {
			return true, nil
		}
		return false, err
	}
	return false, nil
}

// ensureFinalizersOnChildrenForCascade ensures the parent-protect finalizer on every existing, non-deleting
// direct child SnapshotContent BEFORE this parent node finalizes itself. It NEVER removes a child finalizer
// and NEVER reclaims a child's data on the child's behalf: each child is a durable tree node whose
// Kubernetes GC owner is this parent content, so once this parent is gone ownerRef GC requests deletion of
// the child, the child's own parent-protect makes that a durable deletionTimestamp window, and the child's
// own deletion handler runs the same sequence recursively over its subtree and artifacts. Reclaiming or
// stripping a child here would let GC delete a deeper descendant without ever running its handler (the
// depth-N teardown race this change fixes).
//
// HARD GATE: any non-NotFound failure (get or update) is returned so the caller keeps this parent's
// finalizer and requeues — the parent must not be GC'd until every live child is confirmed protected. This
// is stricter than the old all-children-failed gate. Children that are NotFound (already GC'd) or already
// carry a deletionTimestamp (their own handler is already running) are skipped.
func (r *SnapshotContentController) ensureFinalizersOnChildrenForCascade(
	ctx context.Context,
	contentLike snapshot.SnapshotContentLike,
	obj *unstructured.Unstructured,
) error {
	logger := log.FromContext(ctx)
	childrenRefs := contentLike.GetStatusChildrenSnapshotContentRefs()

	if len(childrenRefs) == 0 {
		// No children - nothing to protect
		return nil
	}

	logger.Info("Ensuring parent-protect finalizer on children before parent teardown", "childrenCount", len(childrenRefs))

	// Get Content GVK to derive child Content GVK
	contentGVK := obj.GetObjectKind().GroupVersionKind()

	var childErrors []error
	for _, childRef := range childrenRefs {
		childContentGVK := contentGVK
		if childRef.Kind != "" && !isCommonSnapshotContentGVK(contentGVK) {
			// Resolve child Content GVK through registry for legacy generic content shapes.
			resolvedGVK, err := r.GVKRegistry.ResolveSnapshotContentGVK(childRef.Kind)
			if err != nil {
				// Fallback: derive from parent Content GVK if registry doesn't know
				resolvedGVK = schema.GroupVersionKind{
					Group:   contentGVK.Group,
					Version: contentGVK.Version,
					Kind:    childRef.Kind,
				}
				logger.V(1).Info("Child Content GVK not found in registry, using fallback", "kind", childRef.Kind)
			}
			childContentGVK = resolvedGVK
		}

		childKey := client.ObjectKey{Name: childRef.Name}

		// Add/confirm parent-protect on the live child. Do NOT reclaim it and do NOT remove any finalizer.
		// The finalizer write retries optimistic-lock conflicts with a fresh re-read: child metadata/status
		// is written concurrently (the aggregator patches child conditions, the child's own reconcile
		// ensures its finalizer), and the caller HARD-GATES on any returned error, so a transient conflict
		// must not escalate into a full parent requeue.
		ensured := false
		ensureErr := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			childObj := &unstructured.Unstructured{}
			childObj.SetGroupVersionKind(childContentGVK)
			if err := r.Get(ctx, childKey, childObj); err != nil {
				return err
			}
			if !childObj.GetDeletionTimestamp().IsZero() {
				// Child is already deleting: its own deletion handler is running with a durable window; do
				// not touch its finalizer (adding a finalizer to a deleting object is rejected by the API
				// server).
				logger.V(1).Info("Child SnapshotContent already deleting, skipping finalizer ensure", "child", childRef.Name)
				return nil
			}
			if !snapshot.AddFinalizer(childObj, snapshot.FinalizerParentProtect) {
				return nil
			}
			if err := r.Update(ctx, childObj); err != nil {
				return err
			}
			ensured = true
			return nil
		})
		if ensureErr != nil {
			if errors.IsNotFound(ensureErr) {
				// Child already GC'd (or deleted between read and write) - its own handler owns teardown;
				// nothing to protect (broken link, not an error).
				logger.V(1).Info("Child SnapshotContent not found, skipping", "child", childRef.Name)
				continue
			}
			logger.Error(ensureErr, "Failed to ensure finalizer on child", "child", childRef.Name)
			childErrors = append(childErrors, fmt.Errorf("failed to ensure finalizer on child %s: %w", childRef.Name, ensureErr))
			continue
		}
		if ensured {
			logger.Info("Ensured parent-protect finalizer on child SnapshotContent", "child", childRef.Name)
		}
	}

	// HARD GATE: ANY non-NotFound failure blocks this parent's finalization so no live child is left
	// unprotected before the parent is GC'd (the subtree would otherwise be at risk of a handler-skipping GC).
	if len(childErrors) > 0 {
		return fmt.Errorf("failed to ensure finalizers on children: %v", childErrors)
	}

	return nil
}

// removeArtifactFinalizer removes our artifact-protect finalizer from a linked artifact (MCP/VSC).
// Idempotent: an artifact that is gone (NotFound on read, or deleted between read and write) is success.
// The finalizer write retries optimistic-lock conflicts with a fresh re-read: artifact metadata is written
// concurrently by other controllers (the CSI sidecar stamps finalizers/annotations on VSCs), and the
// deletion-path caller HARD-GATES on the returned error, so a transient conflict must not escalate into a
// full parent requeue.
func (r *SnapshotContentController) removeArtifactFinalizer(ctx context.Context, kind, name, apiVersion string) error {
	var gvk schema.GroupVersionKind
	if idx := strings.Index(apiVersion, "/"); idx != -1 {
		gvk = schema.GroupVersionKind{
			Group:   apiVersion[:idx],
			Version: apiVersion[idx+1:],
			Kind:    kind,
		}
	} else {
		gvk = schema.GroupVersionKind{
			Group:   "",
			Version: apiVersion,
			Kind:    kind,
		}
	}

	removed := false
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		artifactObj := &unstructured.Unstructured{}
		artifactObj.SetGroupVersionKind(gvk)
		if err := r.APIReader.Get(ctx, client.ObjectKey{Name: name}, artifactObj); err != nil {
			return err
		}
		if !snapshot.RemoveFinalizer(artifactObj, snapshot.FinalizerArtifactProtect) {
			return nil
		}
		if err := r.Update(ctx, artifactObj); err != nil {
			return err
		}
		removed = true
		return nil
	})
	if err != nil {
		if errors.IsNotFound(err) {
			return nil
		}
		return err
	}
	if removed {
		log.FromContext(ctx).Info("Removed artifact finalizer", "kind", kind, "name", name, "finalizer", snapshot.FinalizerArtifactProtect)
	}
	return nil
}

func (r *SnapshotContentController) clusterGVKsSnapshot() []schema.GroupVersionKind {
	r.watchMu.RLock()
	defer r.watchMu.RUnlock()
	out := make([]schema.GroupVersionKind, len(r.clusterGVKs))
	copy(out, r.clusterGVKs)
	return out
}

func (r *SnapshotContentController) namespacedGVKsSnapshot() []schema.GroupVersionKind {
	r.watchMu.RLock()
	defer r.watchMu.RUnlock()
	out := make([]schema.GroupVersionKind, len(r.namespacedGVKs))
	copy(out, r.namespacedGVKs)
	return out
}

// AddWatchForContent registers a SnapshotContent GVK with the manager at runtime. Idempotent per content GVK.
// On Complete failure, slice entries appended in this call are removed; registry is reverted only if at least
// one such slice was extended (same bootstrap-protection idea as GenericSnapshotBinderController.AddWatchForPair).
func (r *SnapshotContentController) AddWatchForContent(mgr ctrl.Manager, snapshotGVK, contentGVK schema.GroupVersionKind) error {
	r.watchMu.Lock()
	defer r.watchMu.Unlock()
	if r.activeContentWatchSet == nil {
		r.activeContentWatchSet = make(map[string]struct{})
	}
	key := contentGVK.String()
	if _, ok := r.activeContentWatchSet[key]; ok {
		return nil
	}
	mapping, err := r.RESTMapper.RESTMapping(contentGVK.GroupKind(), contentGVK.Version)
	if err != nil {
		return fmt.Errorf("RESTMapping for %s: %w", contentGVK.String(), err)
	}
	if err := r.GVKRegistry.RegisterSnapshotContentMapping(
		snapshotGVK.Kind, snapshotGVK.GroupVersion().String(),
		contentGVK.Kind, contentGVK.GroupVersion().String(),
	); err != nil {
		return fmt.Errorf("register snapshot/content mapping: %w", err)
	}
	needAppendMain := true
	for _, g := range r.SnapshotContentGVKs {
		if g == contentGVK {
			needAppendMain = false
			break
		}
	}
	if needAppendMain {
		r.SnapshotContentGVKs = append(r.SnapshotContentGVKs, contentGVK)
	}
	nsScoped := mapping.Scope.Name() == meta.RESTScopeNameNamespace
	needAppendScope := true
	if nsScoped {
		for _, g := range r.namespacedGVKs {
			if g == contentGVK {
				needAppendScope = false
				break
			}
		}
		if needAppendScope {
			r.namespacedGVKs = append(r.namespacedGVKs, contentGVK)
		}
	} else {
		for _, g := range r.clusterGVKs {
			if g == contentGVK {
				needAppendScope = false
				break
			}
		}
		if needAppendScope {
			r.clusterGVKs = append(r.clusterGVKs, contentGVK)
		}
	}
	obj := controllercommon.WatchObjectForGVK(mgr.GetScheme(), contentGVK)
	builder := ctrl.NewControllerManagedBy(mgr).
		For(obj).
		WithOptions(snapshotContentControllerOptions()).
		Named(fmt.Sprintf("snapshotcontent-%s-%s", contentGVK.Group, contentGVK.Kind))
	// Build (not Complete) so we keep the controller handle for a later dynamic Watch add (parity with
	// SetupWithManager; e.g. AddVolumeCaptureRequestWatch on the common content GVK).
	c, err := builder.Build(r)
	if err != nil {
		if needAppendMain {
			r.SnapshotContentGVKs = r.SnapshotContentGVKs[:len(r.SnapshotContentGVKs)-1]
		}
		if needAppendScope {
			if nsScoped {
				r.namespacedGVKs = r.namespacedGVKs[:len(r.namespacedGVKs)-1]
			} else {
				r.clusterGVKs = r.clusterGVKs[:len(r.clusterGVKs)-1]
			}
		}
		if needAppendMain || needAppendScope {
			r.GVKRegistry.RevertSnapshotRegistrationIfExact(snapshotGVK.Kind, snapshotGVK, contentGVK)
		}
		return fmt.Errorf("setup SnapshotContent watch for %s: %w", contentGVK.String(), err)
	}
	if r.contentControllers == nil {
		r.contentControllers = make(map[string]controller.Controller)
	}
	r.contentControllers[key] = c
	r.activeContentWatchSet[key] = struct{}{}
	return nil
}

// AddSnapshotStatusWatch registers a snapshot status watch that maps
// status.boundSnapshotContentName changes back to the bound common SnapshotContent.
// Snapshot GVKs are supplied by bootstrap/CSD runtime wiring; this controller must
// not hardcode domain snapshot kinds.
func (r *SnapshotContentController) AddSnapshotStatusWatch(mgr ctrl.Manager, snapshotGVK schema.GroupVersionKind) error {
	r.watchMu.Lock()
	defer r.watchMu.Unlock()
	return r.addSnapshotStatusWatchLocked(mgr, snapshotGVK)
}

// SetupWithManager sets up the controller with the Manager
// Registers watches for all registered SnapshotContent GVKs
// Each GVK gets its own controller instance to ensure correct GVK context
func (r *SnapshotContentController) SetupWithManager(mgr ctrl.Manager) error {
	if r.Recorder == nil {
		r.Recorder = mgr.GetEventRecorder("state-snapshotter-snapshot-content")
	}
	registerSnapshotContentMetrics()
	r.watchMu.Lock()
	defer r.watchMu.Unlock()
	gvkStrings := make([]string, 0, len(r.SnapshotContentGVKs))
	for _, gvk := range r.SnapshotContentGVKs {
		gvkStrings = append(gvkStrings, gvk.String())
	}
	ctrl.Log.WithName("snapshotcontent-controller").Info("SnapshotContent controller configured", "gvks", gvkStrings)

	if r.activeContentWatchSet == nil {
		r.activeContentWatchSet = make(map[string]struct{})
	}
	if r.contentControllers == nil {
		r.contentControllers = make(map[string]controller.Controller)
	}
	for _, gvk := range r.SnapshotContentGVKs {
		key := gvk.String()
		if _, ok := r.activeContentWatchSet[key]; ok {
			continue
		}
		obj := controllercommon.WatchObjectForGVK(mgr.GetScheme(), gvk)
		builder := ctrl.NewControllerManagedBy(mgr).
			For(obj).
			WithOptions(snapshotContentControllerOptions()).
			Watches(obj, handler.EnqueueRequestsFromMapFunc(mapSnapshotContentToParentContent)).
			Named(fmt.Sprintf("snapshotcontent-%s-%s", gvk.Group, gvk.Kind))
		// Damaged-artifact wake-up (Phase 2a): enqueue the owning SnapshotContent when its durable
		// MCP/VSC artifacts change. Guarded by RESTMapping so a not-yet-installed CRD (e.g.
		// VolumeSnapshotContent under envtest) degrades to "no watch" instead of failing startup;
		// revalidation on the next reconcile still recomputes state (INV-RECONCILE-TRUTH).
		builder = r.addArtifactWakeUpWatches(builder, mgr.GetScheme())
		// Build (not Complete) so we keep the controller handle: the VolumeCaptureRequest watch is added
		// to THIS existing controller later (AddVolumeCaptureRequestWatch), once the forked VCR CRD is
		// guaranteed RESTMappable, instead of a static Watches that would fail startup when it is not.
		c, err := builder.Build(r)
		if err != nil {
			return fmt.Errorf("failed to setup watch for SnapshotContent GVK %s: %w", gvk.String(), err)
		}
		r.contentControllers[key] = c
		r.activeContentWatchSet[key] = struct{}{}
	}
	return nil
}

// addArtifactWakeUpWatches adds enqueue-only Watches for the durable artifacts (ManifestCheckpoint,
// VolumeSnapshotContent) routed by ownerRef -> SnapshotContent. Each watch is added only when the GVK is
// RESTMappable so a missing CRD does not fail manager startup (the watch is simply absent and the next
// reconcile still revalidates from truth refs). Handlers never write status.
func (r *SnapshotContentController) addArtifactWakeUpWatches(b *builder.Builder, scheme *runtime.Scheme) *builder.Builder {
	logger := ctrl.Log.WithName("snapshotcontent-controller")
	for _, gvk := range artifactWakeUpGVKs() {
		if _, err := r.RESTMapper.RESTMapping(gvk.GroupKind(), gvk.Version); err != nil {
			logger.Info("artifact wake-up watch skipped (GVK not RESTMappable yet); relying on reconcile-time revalidation",
				"gvk", gvk.String(), "reason", err.Error())
			continue
		}
		artifactObj := controllercommon.WatchObjectForGVK(scheme, gvk)
		if _, isUnstructured := artifactObj.(*unstructured.Unstructured); isUnstructured {
			b = b.WatchesMetadata(artifactObj, handler.EnqueueRequestsFromMapFunc(mapArtifactToOwningSnapshotContent))
			continue
		}
		b = b.Watches(artifactObj, handler.EnqueueRequestsFromMapFunc(mapArtifactToOwningSnapshotContent))
	}
	return b
}

// AddVolumeCaptureRequestWatch adds an event-driven VolumeCaptureRequest (VCR) watch to the EXISTING
// common-content controller (the single content queue), so a VCR status flip enqueues the owning
// SnapshotContent directly instead of relying on the 500 ms self-requeue poll. It routes each VCR to its
// owning content via mapVCRToOwningContent (VCR controller-ownerRef -> owning xxxSnapshot ->
// status.boundSnapshotContentName).
//
// It is added dynamically (not as a static builder.Watches) because the forked storage-foundation VCR CRD
// may not be RESTMappable at manager boot; a static watch would then fail startup. main.go calls this once
// a data-artifact snapshot kind is registered — i.e. the VCR CRD is deployed and RESTMappable now. The
// RESTMapping guard keeps a still-absent CRD from erroring (degrades to "no watch", the !ready self-requeue
// still converges), and the vcrWatchAdded flag makes it idempotent. It reuses the existing controller
// handle so there is no second queue and no concurrent reconciles of the same content.
func (r *SnapshotContentController) AddVolumeCaptureRequestWatch(mgr ctrl.Manager) error {
	return r.addVolumeCaptureRequestWatch(mgr.GetCache())
}

// addVolumeCaptureRequestWatch is the cache-injected core of AddVolumeCaptureRequestWatch (split so unit
// tests can drive it with a fake cache/RESTMapper/controller handle without a real manager).
func (r *SnapshotContentController) addVolumeCaptureRequestWatch(c cache.Cache) error {
	r.watchMu.Lock()
	defer r.watchMu.Unlock()
	if r.vcrWatchAdded {
		return nil
	}
	logger := ctrl.Log.WithName("snapshotcontent-controller")
	gvk := vcpkg.VolumeCaptureRequestGVK
	if _, err := r.RESTMapper.RESTMapping(gvk.GroupKind(), gvk.Version); err != nil {
		logger.Info("VolumeCaptureRequest watch skipped (GVK not RESTMappable yet); relying on the !ready self-requeue",
			"gvk", gvk.String(), "reason", err.Error())
		return nil
	}
	key := unifiedbootstrap.CommonSnapshotContentGVK().String()
	handle, ok := r.contentControllers[key]
	if !ok || handle == nil {
		return fmt.Errorf("cannot add VolumeCaptureRequest watch: content controller handle for %s not built (SetupWithManager must run first)", key)
	}
	vcrMeta := &metav1.PartialObjectMetadata{}
	vcrMeta.SetGroupVersionKind(gvk)
	var vcrObj client.Object = vcrMeta
	if err := handle.Watch(source.Kind(c, vcrObj, handler.EnqueueRequestsFromMapFunc(r.mapVCRToOwningContent))); err != nil {
		return fmt.Errorf("add VolumeCaptureRequest watch on content controller %s: %w", key, err)
	}
	r.vcrWatchAdded = true
	logger.Info("VolumeCaptureRequest watch added to content controller (event-driven data leg)", "gvk", gvk.String())
	return nil
}

// mapVCRToOwningContent routes a VolumeCaptureRequest change to the SnapshotContent it feeds. The VCR is
// created by the domain SDK (EnsureVolumeCapture) with a controller-ownerRef on the owning xxxSnapshot, so
// the route is VCR.controllerOwnerRef -> owning snapshot (same namespace) -> status.boundSnapshotContentName
// (the SAME resolution mapSnapshotStatusToBoundCommonContent performs). The snapshot is read from the cache
// client. Returns nil for a VCR with no controller-owner, an unresolvable/unbound owner (best-effort; the
// !ready self-requeue still converges).
func (r *SnapshotContentController) mapVCRToOwningContent(ctx context.Context, obj client.Object) []reconcile.Request {
	ownerRef := metav1.GetControllerOf(obj)
	if ownerRef == nil || ownerRef.Name == "" {
		return nil
	}
	gv, err := schema.ParseGroupVersion(ownerRef.APIVersion)
	if err != nil {
		return nil
	}
	snap := &unstructured.Unstructured{}
	snap.SetGroupVersionKind(gv.WithKind(ownerRef.Kind))
	if err := r.Get(ctx, client.ObjectKey{Namespace: obj.GetNamespace(), Name: ownerRef.Name}, snap); err != nil {
		return nil
	}
	boundName, _, err := unstructured.NestedString(snap.Object, "status", "boundSnapshotContentName")
	if err != nil || boundName == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: boundName}}}
}

func (r *SnapshotContentController) addSnapshotStatusWatchLocked(mgr ctrl.Manager, snapshotGVK schema.GroupVersionKind) error {
	if r.activeSnapshotWatchSet == nil {
		r.activeSnapshotWatchSet = make(map[string]struct{})
	}
	key := snapshotGVK.String()
	if _, ok := r.activeSnapshotWatchSet[key]; ok {
		return nil
	}
	if _, err := r.RESTMapper.RESTMapping(snapshotGVK.GroupKind(), snapshotGVK.Version); err != nil {
		return fmt.Errorf("RESTMapping for snapshot status watch %s: %w", snapshotGVK.String(), err)
	}
	obj := controllercommon.WatchObjectForGVK(mgr.GetScheme(), snapshotGVK)
	if err := ctrl.NewControllerManagedBy(mgr).
		Watches(obj, handler.EnqueueRequestsFromMapFunc(mapSnapshotStatusToBoundCommonContent)).
		// Manifest-leg wake-up: the aggregator is the single
		// writer of status.manifestCheckpointName (reconcileManifestCheckpointNameProjection), which reads
		// the owning snapshot's ManifestCaptureRequest status.checkpointName. The checkpoint controller
		// claims that name on the MCR WITHOUT touching the snapshot/content/MCP, so without this watch the
		// projection would only observe it on the 500 ms self-requeue. This enqueue-only watch makes the
		// MCR.checkpointName -> content.manifestCheckpointName handoff event-driven (the binder watches the
		// MCR for the same reason, mcr_watch.go); the self-requeue remains a safety net for missed events.
		Watches(&ssv1alpha1.ManifestCaptureRequest{}, handler.EnqueueRequestsFromMapFunc(r.mapMCRToBoundContent(snapshotGVK))).
		WithOptions(snapshotContentControllerOptions()).
		Named(fmt.Sprintf("snapshotcontent-snapshot-%s-%s", snapshotGVK.Group, snapshotGVK.Kind)).
		Complete(r); err != nil {
		return fmt.Errorf("setup SnapshotContent snapshot status watch for %s: %w", snapshotGVK.String(), err)
	}
	r.activeSnapshotWatchSet[key] = struct{}{}
	return nil
}

func mapSnapshotStatusToBoundCommonContent(_ context.Context, obj client.Object) []reconcile.Request {
	raw, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		return nil
	}
	boundName, _, err := unstructured.NestedString(raw, "status", "boundSnapshotContentName")
	if err != nil || boundName == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: boundName}}}
}

func mapSnapshotContentToParentContent(_ context.Context, obj client.Object) []reconcile.Request {
	for _, ref := range obj.GetOwnerReferences() {
		if ref.APIVersion == storagev1alpha1.SchemeGroupVersion.String() && ref.Kind == "SnapshotContent" && ref.Name != "" {
			return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: ref.Name}}}
		}
	}
	return nil
}

// mapMCRToBoundContent returns a watch map function that routes a ManifestCaptureRequest change to the
// SnapshotContent(s) whose owning snapshot (of snapshotGVK, in the MCR's namespace) references it via
// status.captureState.domainSpecificController.manifestCaptureRequestName — the SAME truth ref the manifest
// projection reads (reconcileManifestCheckpointNameProjection). The MCR carries no reverse content
// reference and snapshot GVKs register at runtime (CSD-driven), so a namespaced List+filter resolves the
// owner for both bootstrap and runtime registration (mirrors the binder's mapMCRToOwningSnapshots). The
// handler only enqueues; it never writes status. A missing/empty boundSnapshotContentName is skipped (the
// owning snapshot is not bound yet; the aggregator has nothing to project for it).
func (r *SnapshotContentController) mapMCRToBoundContent(snapshotGVK schema.GroupVersionKind) func(context.Context, client.Object) []reconcile.Request {
	listGVK := schema.GroupVersionKind{
		Group:   snapshotGVK.Group,
		Version: snapshotGVK.Version,
		Kind:    snapshotGVK.Kind + "List",
	}
	return func(ctx context.Context, obj client.Object) []reconcile.Request {
		if obj == nil || obj.GetName() == "" {
			return nil
		}
		mcrName := obj.GetName()
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(listGVK)
		opts := []client.ListOption{}
		if ns := obj.GetNamespace(); ns != "" {
			opts = append(opts, client.InNamespace(ns))
		}
		if err := r.List(ctx, list, opts...); err != nil {
			log.FromContext(ctx).V(1).Info("mcr wake-up: failed to list snapshots",
				"snapshotKind", snapshotGVK.Kind, "mcr", mcrName, "error", err.Error())
			return nil
		}
		var reqs []reconcile.Request
		for i := range list.Items {
			name, _, _ := unstructured.NestedString(list.Items[i].Object, "status", "captureState", "domainSpecificController", "manifestCaptureRequestName")
			if name == "" || name != mcrName {
				continue
			}
			boundContent, _, _ := unstructured.NestedString(list.Items[i].Object, "status", "boundSnapshotContentName")
			if boundContent == "" {
				continue
			}
			reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{Name: boundContent}})
		}
		return reqs
	}
}

// manifestCheckpointGVK / volumeSnapshotContentGVK are the durable top-level artifacts whose
// create/update/delete events must wake the owning SnapshotContent (INV-OWNCHAIN). Routing is strictly
// by the artifact's ownerRef -> SnapshotContent; no reverse-index by dataRefs[] and no chunk shortcut.
func artifactWakeUpGVKs() []schema.GroupVersionKind {
	return []schema.GroupVersionKind{
		{Group: ssv1alpha1.SchemeGroupVersion.Group, Version: ssv1alpha1.SchemeGroupVersion.Version, Kind: "ManifestCheckpoint"},
		{Group: "snapshot.storage.k8s.io", Version: "v1", Kind: "VolumeSnapshotContent"},
	}
}

// mapArtifactToOwningSnapshotContent routes a durable-artifact event (ManifestCheckpoint /
// VolumeSnapshotContent) to its owning SnapshotContent by ownerRef only. It NEVER writes conditions or
// patches status — it only enqueues a reconcile.Request. If the ownerRef chain is missing or broken it
// logs a diagnostic and drops the event; the next reconcile recomputes state from truth refs
// (INV-RECONCILE-TRUTH). Tombstone/last-known objects on delete still carry ownerRefs, so routing works.
func mapArtifactToOwningSnapshotContent(ctx context.Context, obj client.Object) []reconcile.Request {
	if obj == nil {
		return nil
	}
	for _, ref := range obj.GetOwnerReferences() {
		if ref.APIVersion == storagev1alpha1.SchemeGroupVersion.String() && ref.Kind == "SnapshotContent" && ref.Name != "" {
			return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: ref.Name}}}
		}
	}
	log.FromContext(ctx).V(1).Info(
		"artifact event has no owning SnapshotContent ownerRef; dropping (revalidation backstops on next reconcile)",
		"artifactKind", obj.GetObjectKind().GroupVersionKind().Kind,
		"artifact", obj.GetName(),
	)
	return nil
}
