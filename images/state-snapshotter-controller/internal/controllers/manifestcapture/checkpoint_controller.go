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

package manifestcapture

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/deckhouse/sds-common-lib/logger"
	"github.com/deckhouse/state-snapshotter/api/names"
	snapstorage "github.com/deckhouse/state-snapshotter/api/storage/v1alpha1"
	storagev1alpha1 "github.com/deckhouse/state-snapshotter/api/v1alpha1"
	controllercommon "github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/internal/controllers/snaphelpers"
	deckhousev1alpha1 "github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/internal/deckhouseio/v1alpha1"
	"github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/pkg/config"
	"github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/pkg/manifestchunk"
	"github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/pkg/namespacemanifest"
)

// Provenance labels stamped on a capture-path ManifestCheckpoint so it can be routed back to its
// originating ManifestCaptureRequest by an event-driven watch instead of the MCR polling for the
// checkpoint (see mapManifestCheckpointToMCR / SetupWithManager). The checkpoint is cluster-scoped and
// the MCR is namespaced, so both the request name and its namespace are required to build the reconcile
// key. The name label already existed; the namespace label is added for the reverse lookup.
const (
	labelKeySourceRequest          = namespacemanifest.SourceRequestLabelKey
	labelKeySourceRequestNamespace = "state-snapshotter.deckhouse.io/source-request-namespace"
)

// mapManifestCheckpointToMCR routes a ManifestCheckpoint event to its originating ManifestCaptureRequest
// using the provenance labels stamped at creation. This replaces the 500ms self-requeue handshake the MCR
// used to wait on the checkpoint (Ready + SnapshotContent ownerRef handoff): a checkpoint status/ownerRef
// change now wakes the owning MCR directly. Checkpoints without both labels (e.g. the import path) are
// ignored.
func mapManifestCheckpointToMCR(_ context.Context, obj client.Object) []ctrl.Request {
	labels := obj.GetLabels()
	name := labels[labelKeySourceRequest]
	namespace := labels[labelKeySourceRequestNamespace]
	if name == "" || namespace == "" {
		return nil
	}
	return []ctrl.Request{{NamespacedName: types.NamespacedName{Namespace: namespace, Name: name}}}
}

// setSingleCondition sets a condition, removing any existing condition of the same type first
// This ensures that each condition type appears only once, preventing duplicates
func setSingleCondition(conds *[]metav1.Condition, cond metav1.Condition) {
	meta.RemoveStatusCondition(conds, cond.Type)
	meta.SetStatusCondition(conds, cond)
}

// terminalCaptureError marks a chunk-build failure as permanent (retry will never help):
// deterministic marshal/compress/checksum failures, or apiserver shape/validation rejections.
// Errors NOT wrapped in this sentinel are treated as transient and requeued, so a momentary
// apiserver/network hiccup never wedges the snapshot (see processCaptureRequest).
type terminalCaptureError struct{ err error }

func (e *terminalCaptureError) Error() string { return e.err.Error() }
func (e *terminalCaptureError) Unwrap() error { return e.err }

// transientCaptureFinalizerDenylist lists self-induced, transient "protection" finalizers that the
// capture pipeline itself provokes and that MUST NOT be archived verbatim. When state-snapshotter
// snapshots an orphan/standalone PVC it creates a CSI VolumeSnapshot over that PVC; the CSI
// snapshot-controller then briefly stamps `pvc-as-source-protection` on the source PVC and removes it
// once the snapshot is ready. That finalizer is therefore an artifact of OUR capture, not part of the
// user's object: capturing it verbatim makes the archived PVC diverge from the live one (raw-vs-live
// drift) and could wedge deletion on a cluster without a matching CSI snapshot in flight. Only the
// PVC-side `*-as-source-protection` needs listing here — the VolumeSnapshot-side `*-bound-protection`
// never reaches the archive because CSI VolumeSnapshot is excluded from manifest capture
// (namespacemanifest/targets.go). Kept as our own const; external-snapshotter is not imported for a
// single string. This is the ONLY field-level exception to verbatim capture.
var transientCaptureFinalizerDenylist = map[string]struct{}{
	"snapshot.storage.kubernetes.io/pvc-as-source-protection": {},
}

// stripTransientCaptureFinalizers removes denylisted self-induced protection finalizers from a
// normalized object map (metadata.finalizers), in place. It operates on the serialization copy
// (normalizedMap in createChunks), never the source obj.Object, so capture stays mutation-safe
// regardless of the object's origin. When the finalizers list becomes empty the key is dropped so the
// archived object matches a live object that carries no finalizers.
func stripTransientCaptureFinalizers(normalizedMap map[string]interface{}) {
	metaField, ok := normalizedMap["metadata"].(map[string]interface{})
	if !ok {
		return
	}
	raw, ok := metaField["finalizers"].([]interface{})
	if !ok {
		return
	}
	kept := make([]interface{}, 0, len(raw))
	for _, f := range raw {
		if name, ok := f.(string); ok {
			if _, denied := transientCaptureFinalizerDenylist[name]; denied {
				continue
			}
		}
		kept = append(kept, f)
	}
	if len(kept) == 0 {
		delete(metaField, "finalizers")
		return
	}
	metaField["finalizers"] = kept
}

// terminalCapturef builds a terminalCaptureError with a formatted message.
func terminalCapturef(format string, a ...interface{}) error {
	return &terminalCaptureError{err: fmt.Errorf(format, a...)}
}

// isTerminalCaptureError reports whether err (or anything it wraps) is a terminalCaptureError.
func isTerminalCaptureError(err error) bool {
	var t *terminalCaptureError
	return stderrors.As(err, &t)
}

// chunkCreateErrorIsTerminal classifies an apiserver error from creating a chunk as permanent: only
// validation/shape/size rejections will never succeed on retry. Everything else (timeouts, 5xx,
// connection blips, even Forbidden during module rollout) is treated as transient and requeued,
// mirroring the bias-to-retry policy of isTransientCaptureTargetError in the snapshot controller.
func chunkCreateErrorIsTerminal(err error) bool {
	return errors.IsInvalid(err) || errors.IsBadRequest(err) || errors.IsRequestEntityTooLargeError(err)
}

// ManifestCheckpointController reconciles ManifestCaptureRequest objects
//
// ObjectKeeper is read via APIReader (direct API, no cache) after creation to get UID.
// This ensures read-after-write consistency for the UID barrier pattern.
//
// Controllers MUST read ObjectKeeper via APIReader after creation. APIReader is a required dependency.
type ManifestCheckpointController struct {
	client.Client
	APIReader client.Reader // Required: for reading ObjectKeeper directly from API server after creation
	Scheme    *runtime.Scheme
	Logger    logger.Logger
	Config    *config.Options
	// configMu guards the mutable fields of Config (MaxChunkSizeBytes, DefaultTTL) that
	// loadConfigFromConfigMap rewrites at the start of every Reconcile. With MaxConcurrentReconciles>1
	// one worker's config refresh would otherwise race concurrent reads in another worker's chunking /
	// TTL path. Access those fields only via configMaxChunkSizeBytes / configDefaultTTL (reads) and hold
	// the write lock around LoadFromConfigMap.
	configMu sync.RWMutex
}

// configMaxChunkSizeBytes returns Config.MaxChunkSizeBytes under the read lock (see configMu).
func (r *ManifestCheckpointController) configMaxChunkSizeBytes() int64 {
	r.configMu.RLock()
	defer r.configMu.RUnlock()
	return r.Config.MaxChunkSizeBytes
}

// configDefaultTTL returns Config.DefaultTTL under the read lock (see configMu).
func (r *ManifestCheckpointController) configDefaultTTL() time.Duration {
	r.configMu.RLock()
	defer r.configMu.RUnlock()
	return r.Config.DefaultTTL
}

// NewManifestCheckpointController creates a new ManifestCheckpointController with validated dependencies.
// All parameters are required and will be validated:
//   - Client: Kubernetes client for reading/writing resources
//   - APIReader: Required for reading ObjectKeeper directly from API server after creation (UID barrier pattern)
//   - Scheme: Kubernetes runtime scheme
//   - Logger: Logger interface for logging
//   - Config: Controller configuration options
func NewManifestCheckpointController(
	client client.Client,
	apiReader client.Reader,
	scheme *runtime.Scheme,
	logger logger.Logger,
	cfg *config.Options,
) (*ManifestCheckpointController, error) {
	if client == nil {
		return nil, fmt.Errorf("Client must not be nil")
	}
	if apiReader == nil {
		return nil, fmt.Errorf("APIReader must not be nil: controllers require APIReader to read ObjectKeeper after creation (UID barrier pattern)")
	}
	if scheme == nil {
		return nil, fmt.Errorf("Scheme must not be nil")
	}
	if cfg == nil {
		return nil, fmt.Errorf("Config must not be nil")
	}

	return &ManifestCheckpointController{
		Client:    client,
		APIReader: apiReader,
		Scheme:    scheme,
		Logger:    logger,
		Config:    cfg,
	}, nil
}

func (r *ManifestCheckpointController) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	r.Logger.Info("Reconciling ManifestCaptureRequest", "namespace", req.Namespace, "name", req.Name)

	// Load config from ConfigMap (TZ section 7)
	if err := r.loadConfigFromConfigMap(ctx); err != nil {
		// If config is nil, this is a fatal misconfiguration - return error
		if r.Config == nil {
			r.Logger.Error("Config is nil - fatal misconfiguration, cannot proceed", logger.Err(err))
			return ctrl.Result{}, fmt.Errorf("config is nil: %w", err)
		}
		// Other errors (e.g., ConfigMap not found) are non-fatal - use defaults
		r.Logger.Warn("Failed to load config from ConfigMap, using defaults", logger.Err(err))
	}

	mcr := &storagev1alpha1.ManifestCaptureRequest{}
	if err := r.Get(ctx, req.NamespacedName, mcr); err != nil {
		if errors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	// Guard: Check if already in terminal state (Ready=True|False) - MCR is immutable once terminal
	// Terminal state means no further processing - TTL cleanup is handled by background scanner
	if r.isTerminal(mcr) {
		return r.nameFailedCheckpoint(ctx, mcr)
	}

	// Guard: Check if checkpoint already exists (idempotency check).
	// MCR Ready=True is delayed until the checkpoint is handed off to SnapshotContent.
	if mcr.Status.CheckpointName != "" {
		var checkpoint storagev1alpha1.ManifestCheckpoint
		if err := r.Get(ctx, client.ObjectKey{Name: mcr.Status.CheckpointName}, &checkpoint); err == nil {
			return r.finalizeMCRIfCheckpointHandedOff(ctx, mcr, &checkpoint)
		}
		// Checkpoint doesn't exist - proceed with normal processing
	}

	// Process the request
	return r.processCaptureRequest(ctx, mcr)
}

func (r *ManifestCheckpointController) processCaptureRequest(ctx context.Context, mcr *storagev1alpha1.ManifestCaptureRequest) (ctrl.Result, error) {
	// Set Processing condition if not already set
	// CRITICAL: This must be done BEFORE any long-running operations
	readyCondition := meta.FindStatusCondition(mcr.Status.Conditions, storagev1alpha1.ManifestCaptureRequestConditionTypeReady)
	if readyCondition == nil || readyCondition.Reason != storagev1alpha1.ManifestCaptureRequestConditionReasonProcessing {
		// Handle version conflicts: retry if conflict occurs
		if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			current := &storagev1alpha1.ManifestCaptureRequest{}
			if err := r.Get(ctx, client.ObjectKeyFromObject(mcr), current); err != nil {
				return err
			}
			// Re-check: maybe Processing was already set by another reconcile
			currentReadyCondition := meta.FindStatusCondition(current.Status.Conditions, storagev1alpha1.ManifestCaptureRequestConditionTypeReady)
			if currentReadyCondition != nil && currentReadyCondition.Reason == storagev1alpha1.ManifestCaptureRequestConditionReasonProcessing {
				// Already Processing - update local mcr and return
				mcr.Status = current.Status
				return nil
			}
			// Set Processing condition on current object
			setSingleCondition(&current.Status.Conditions, metav1.Condition{
				Type:               storagev1alpha1.ManifestCaptureRequestConditionTypeReady,
				Status:             metav1.ConditionFalse,
				Reason:             storagev1alpha1.ManifestCaptureRequestConditionReasonProcessing,
				Message:            "Operation started",
				LastTransitionTime: metav1.Now(),
			})
			// Update status immediately to reflect Processing state
			// This is UX-critical: user must see that operation started
			if err := r.Status().Update(ctx, current); err != nil {
				return err
			}
			// Update local mcr object to reflect the change
			mcr.Status = current.Status
			return nil
		}); err != nil {
			if errors.IsNotFound(err) {
				return ctrl.Result{}, nil
			}
			return ctrl.Result{}, err
		}
	}

	// The capture has failed for good and only the request does not say so yet. The objects may have changed since,
	// and the cache may not have the failure yet.
	if checkpoint, err := failedCheckpointOf(ctx, r.APIReader, mcr); err != nil {
		return ctrl.Result{}, err
	} else if checkpoint != nil {
		return r.finalizeMCRIfCheckpointHandedOff(ctx, mcr, checkpoint)
	}

	// Collect all target objects (verbatim: each explicit spec.targets entry, stored raw).
	// A NotFound here is always from a missing target object and is terminal (see below).
	objects, err := r.collectTargetObjects(ctx, mcr)
	if err != nil {
		// Two error classes are terminal here: (1) a genuinely absent target (NotFound) — Kubernetes is
		// declarative, so if the source object does not exist the capture fails fast (Ready=False) and the
		// user recreates the MCR once the object appears; and (2) a forbidden cluster-scoped target
		// (terminalCaptureError from collectTargetObjects) — a namespaced MCR may only capture its own
		// Namespace, so any other cluster-scoped target is a permanent misuse no retry can fix. EVERY other
		// error is transient and is requeued WITHOUT marking the MCR terminal — most importantly Forbidden,
		// which happens routinely during module rollout while the dynamic per-domain RBAC (030-domain-rbac)
		// is still propagating to the controller SA. Bricking the MCR on a transient Forbidden would silently
		// wedge the whole snapshot (ManifestCapturePending) and require a manual delete/recreate after every
		// deploy. This mirrors the parent-graph planner, which soft-degrades source-list Forbidden and
		// requeues instead of failing (see sourceListForbiddenError).
		if !errors.IsNotFound(err) && !isTerminalCaptureError(err) {
			r.Logger.Info("Manifest capture collection failed with a transient error; requeueing without marking the request terminal",
				"mcr", fmt.Sprintf("%s/%s", mcr.Namespace, mcr.Name), "error", err.Error())
			return ctrl.Result{}, err
		}
		if ferr := r.finalizeMCR(ctx, mcr, metav1.ConditionFalse, storagev1alpha1.ManifestCaptureRequestConditionReasonFailed, fmt.Sprintf("Failed to collect objects: %v", err)); ferr != nil {
			if errors.IsNotFound(ferr) {
				return ctrl.Result{}, nil
			}
			return ctrl.Result{}, ferr
		}
		return ctrl.Result{}, nil
	}

	// Handle empty objects list
	if len(objects) == 0 {
		r.Logger.Info("No objects found for capture request", "name", mcr.Name)
		// Still create checkpoint with empty chunks
	}

	// Determine checkpoint name: use existing if available, otherwise generate deterministic name
	// Checkpoint name is deterministic based on MCR UID to prevent duplicate checkpoints
	// if reconciliation happens multiple times before status is updated
	var checkpointName string
	if mcr.Status.CheckpointName != "" {
		// Checkpoint already exists - use existing name (e.g., for retainer migration)
		checkpointName = mcr.Status.CheckpointName
		r.Logger.Info("Using existing checkpoint name",
			"mcr", fmt.Sprintf("%s/%s", mcr.Namespace, mcr.Name),
			"checkpoint", checkpointName)
	} else {
		// Generate deterministic checkpoint name based on MCR UID
		// This prevents creating multiple checkpoints if reconciliation happens multiple times
		// before status is successfully updated
		checkpointName = namespacemanifest.GenerateManifestCheckpointNameFromUID(mcr.UID)
		r.Logger.Info("Starting checkpoint creation",
			"mcr", fmt.Sprintf("%s/%s", mcr.Namespace, mcr.Name),
			"checkpoint", checkpointName,
			"targets", len(mcr.Spec.Targets))
	}

	controllerTrue := func() *bool { b := true; return &b }()

	// Unified request lifecycle (INV-EXECUTION-OK / INV-HANDOFF): every MCR creates its execution
	// ObjectKeeper first and the ManifestCheckpoint is initially owned by that ObjectKeeper. Ownership
	// handoff to SnapshotContent happens later and ONLY in SnapshotContentController
	// (validateCommonContentManifestCheckpoint -> ensureManifestCheckpointOwnedByContent). The request
	// executor never creates artifacts owned by SnapshotContent and never depends on SnapshotContent
	// existing. Execution ObjectKeeper names are UID-aware so stale keepers from a deleted MCR cannot
	// block a recreated request with the same namespace/name.
	retainerName := namespacemanifest.ManifestCaptureRequestObjectKeeperName(mcr.UID)
	r.Logger.Info("Step 1: Creating ObjectKeeper for MCR", "objectKeeper", retainerName, "mcr", fmt.Sprintf("%s/%s", mcr.Namespace, mcr.Name))
	r.updateProcessingMessage(ctx, mcr, "Creating ObjectKeeper...")

	objectKeeper := &deckhousev1alpha1.ObjectKeeper{}
	err = r.Get(ctx, client.ObjectKey{Name: retainerName}, objectKeeper)
	switch {
	case errors.IsNotFound(err):
		objectKeeper = &deckhousev1alpha1.ObjectKeeper{
			TypeMeta: metav1.TypeMeta{
				APIVersion: controllercommon.DeckhouseAPIVersion,
				Kind:       controllercommon.KindObjectKeeper,
			},
			ObjectMeta: metav1.ObjectMeta{
				Name: retainerName,
			},
			Spec: deckhousev1alpha1.ObjectKeeperSpec{
				Mode: "FollowObject",
				FollowObjectRef: &deckhousev1alpha1.FollowObjectRef{
					APIVersion: "state-snapshotter.deckhouse.io/v1alpha1",
					Kind:       "ManifestCaptureRequest",
					Namespace:  mcr.Namespace,
					Name:       mcr.Name,
					UID:        string(mcr.UID),
				},
			},
		}
		if err := r.Create(ctx, objectKeeper); err != nil {
			r.Logger.Error("Failed to create ObjectKeeper", logger.Err(err), slog.String("name", retainerName))
			if err := r.finalizeMCR(ctx, mcr, metav1.ConditionFalse, storagev1alpha1.ManifestCaptureRequestConditionReasonFailed, fmt.Sprintf("Failed to create ObjectKeeper: %v", err)); err != nil {
				if errors.IsNotFound(err) {
					return ctrl.Result{}, nil
				}
				return ctrl.Result{}, err
			}
			return ctrl.Result{}, err
		}
		r.Logger.Info("Created ObjectKeeper", "name", retainerName)
		if err := r.APIReader.Get(ctx, client.ObjectKey{Name: retainerName}, objectKeeper); err != nil {
			return ctrl.Result{RequeueAfter: 200 * time.Millisecond}, nil
		}
		r.Logger.Info("✅ Step 1 complete: Created ObjectKeeper",
			"objectKeeper", retainerName,
			"uid", objectKeeper.UID,
			"checkpoint", checkpointName,
			"mcr", fmt.Sprintf("%s/%s", mcr.Namespace, mcr.Name))
	case err != nil:
		return ctrl.Result{}, fmt.Errorf("failed to get ObjectKeeper: %w", err)
	default:
		if objectKeeper.Spec.FollowObjectRef == nil {
			return ctrl.Result{}, fmt.Errorf("ObjectKeeper %s has no FollowObjectRef", retainerName)
		}
		if objectKeeper.Spec.FollowObjectRef.UID != string(mcr.UID) {
			return ctrl.Result{}, fmt.Errorf("ObjectKeeper %s belongs to another MCR (UID mismatch: expected %s, got %s)",
				retainerName, string(mcr.UID), objectKeeper.Spec.FollowObjectRef.UID)
		}
		r.Logger.Info("ObjectKeeper already exists, using existing", "objectKeeper", retainerName, "uid", objectKeeper.UID)
	}
	mcpOwnerRefs := []metav1.OwnerReference{{
		APIVersion: controllercommon.DeckhouseAPIVersion,
		Kind:       controllercommon.KindObjectKeeper,
		Name:       retainerName,
		UID:        objectKeeper.UID,
		Controller: controllerTrue,
	}}

	// If checkpoint already exists, only short-circuit to the SnapshotContent-handoff path when the
	// checkpoint is genuinely done (Ready=True) or terminally failed. If it exists but chunk creation
	// is still incomplete (e.g. a prior reconcile requeued mid-creation on a transient error), fall
	// through so the r.Create→AlreadyExists resume path below re-enters createChunks idempotently.
	var existingCheckpoint storagev1alpha1.ManifestCheckpoint
	if err := r.Get(ctx, client.ObjectKey{Name: checkpointName}, &existingCheckpoint); err == nil {
		if manifestCheckpointDoneOrFailed(&existingCheckpoint) {
			r.Logger.Info("Checkpoint already exists, checking SnapshotContent handoff before MCR completion",
				"checkpoint", checkpointName)
			mcr.Status.CheckpointName = checkpointName
			return r.finalizeMCRIfCheckpointHandedOff(ctx, mcr, &existingCheckpoint)
		}
		r.Logger.Info("Checkpoint exists but chunk creation is incomplete; resuming",
			"checkpoint", checkpointName)
		// fall through: r.Create below returns AlreadyExists and resumes createChunks
	}

	// Create ManifestCheckpoint owned by the execution ObjectKeeper. Handoff to SnapshotContent is done
	// later by SnapshotContentController, never here.
	checkpoint := &storagev1alpha1.ManifestCheckpoint{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "state-snapshotter.deckhouse.io/v1alpha1",
			Kind:       "ManifestCheckpoint",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: checkpointName,
			Labels: map[string]string{
				labelKeySourceRequest:          mcr.Name,
				labelKeySourceRequestNamespace: mcr.Namespace,
			},
			OwnerReferences: mcpOwnerRefs,
		},
		Spec:   storagev1alpha1.ManifestCheckpointSpec{},
		Status: storagev1alpha1.ManifestCheckpointStatus{},
	}

	if err := r.Create(ctx, checkpoint); err != nil {
		if !errors.IsAlreadyExists(err) {
			r.Logger.Error("Failed to create ManifestCheckpoint", logger.Err(err), slog.Any("checkpoint", checkpointName), slog.Any("ownerRefs", mcpOwnerRefs))
			if err := r.finalizeMCR(ctx, mcr, metav1.ConditionFalse, storagev1alpha1.ManifestCaptureRequestConditionReasonFailed, fmt.Sprintf("Failed to create checkpoint: %v", err)); err != nil {
				if errors.IsNotFound(err) {
					return ctrl.Result{}, nil
				}
				return ctrl.Result{}, err
			}
			return ctrl.Result{}, err
		}
		// Checkpoint already exists, get it
		if err := r.Get(ctx, client.ObjectKey{Name: checkpointName}, checkpoint); err != nil {
			r.Logger.Error("Failed to get existing checkpoint", logger.Err(err), slog.String("checkpoint", checkpointName))
			return ctrl.Result{}, err
		}
		r.Logger.Info("Checkpoint already exists, using existing",
			"checkpoint", checkpointName,
			"uid", checkpoint.UID,
			"ownerRefs", checkpoint.OwnerReferences)
		// Checkpoint already exists - check if it's still Processing
		readyCondition := meta.FindStatusCondition(checkpoint.Status.Conditions, storagev1alpha1.ManifestCheckpointConditionTypeReady)
		if readyCondition == nil || readyCondition.Reason != storagev1alpha1.ManifestCheckpointConditionReasonProcessing {
			// Not Processing - set Processing condition
			now := metav1.Now()
			setSingleCondition(&checkpoint.Status.Conditions, metav1.Condition{
				Type:               storagev1alpha1.ManifestCheckpointConditionTypeReady,
				Status:             metav1.ConditionFalse,
				Reason:             storagev1alpha1.ManifestCheckpointConditionReasonProcessing,
				Message:            "Resuming checkpoint creation, creating chunks...",
				LastTransitionTime: now,
			})
			if err := r.Status().Update(ctx, checkpoint); err != nil {
				r.Logger.Error("Failed to set Processing condition on existing checkpoint", logger.Err(err), slog.String("checkpoint", checkpointName))
				// Non-critical error, continue processing
			}
		}
	} else {
		// Log ownerRef details for debugging
		ownerRefDetails := make([]string, 0, len(checkpoint.OwnerReferences))
		for _, ref := range checkpoint.OwnerReferences {
			ownerRefDetails = append(ownerRefDetails, fmt.Sprintf("%s/%s/%s (UID: %s)", ref.APIVersion, ref.Kind, ref.Name, ref.UID))
		}
		r.Logger.Info("✅ Step 2 complete: Created ManifestCheckpoint",
			"checkpoint", checkpointName,
			"uid", checkpoint.UID,
			"ownerRefs", ownerRefDetails)
		// Set Processing condition on checkpoint immediately after creation
		now := metav1.Now()
		setSingleCondition(&checkpoint.Status.Conditions, metav1.Condition{
			Type:               storagev1alpha1.ManifestCheckpointConditionTypeReady,
			Status:             metav1.ConditionFalse,
			Reason:             storagev1alpha1.ManifestCheckpointConditionReasonProcessing,
			Message:            "Checkpoint created, creating chunks...",
			LastTransitionTime: now,
		})
		if err := r.Status().Update(ctx, checkpoint); err != nil {
			r.Logger.Error("Failed to set Processing condition on checkpoint", logger.Err(err), slog.String("checkpoint", checkpointName))
			// Non-critical error, continue processing
		}
		// Update Processing message to show progress
		r.updateProcessingMessage(ctx, mcr, fmt.Sprintf("Created checkpoint %s, collecting objects...", checkpointName))
	}

	// NOW create chunks (checkpoint exists, so ownerRef will work)
	// CRITICAL: checkpoint.UID is now populated after Create, use it in ownerRef
	r.Logger.Info("Step 3: Creating chunks",
		"checkpoint", checkpointName,
		"checkpointUID", checkpoint.UID,
		"objects", len(objects))
	// Update Processing message to show progress
	r.updateProcessingMessage(ctx, mcr, fmt.Sprintf("Creating chunks for checkpoint %s (%d objects)...", checkpointName, len(objects)))
	chunks, err := r.createChunks(ctx, checkpointName, string(checkpoint.UID), objects)
	if err != nil {
		// Transient apiserver/network errors must NOT mark the MCP/MCR terminal: keep the checkpoint
		// Processing and requeue so the next reconcile resumes chunk creation idempotently (the MCP
		// already exists, so the AlreadyExists path re-enters createChunks). Only errors explicitly
		// wrapped as terminalCaptureError (validation/shape/size, deterministic marshal/compress,
		// checksum/identity conflicts) fail the request. This mirrors collectTargetObjects, where only
		// a missing target (NotFound) is terminal.
		if !isTerminalCaptureError(err) {
			r.Logger.Info("Step 3: chunk creation hit a transient error; requeueing without marking the request terminal",
				"checkpoint", checkpointName,
				"objects", len(objects),
				"error", err.Error())
			r.updateProcessingMessage(ctx, mcr, fmt.Sprintf("Transient error creating chunks, retrying: %v", err))
			return ctrl.Result{}, err
		}
		r.Logger.Error("❌ Step 3 failed: Failed to create chunks", logger.Err(err), slog.String("checkpoint", checkpointName), slog.Int("objects", len(objects)))
		// Update checkpoint status to Failed
		now := metav1.Now()
		setSingleCondition(&checkpoint.Status.Conditions, metav1.Condition{
			Type:               storagev1alpha1.ManifestCheckpointConditionTypeReady,
			Status:             metav1.ConditionFalse,
			Reason:             storagev1alpha1.ManifestCheckpointConditionReasonFailed,
			Message:            fmt.Sprintf("Failed to create chunks: %v", err),
			LastTransitionTime: now,
		})
		if updateErr := r.Status().Update(ctx, checkpoint); updateErr != nil {
			// The request must not become terminal before its checkpoint: nothing would reconcile it again,
			// and the snapshot would wait for the checkpoint forever.
			return ctrl.Result{}, fmt.Errorf("mark ManifestCheckpoint %s as failed: %w", checkpointName, updateErr)
		}
		return r.finalizeMCRIfCheckpointHandedOff(ctx, mcr, checkpoint)
	}

	// Update checkpoint with chunks info
	r.Logger.Info("Step 4: Updating checkpoint status with chunks info",
		"checkpoint", checkpointName,
		"chunks", len(chunks))
	totalObjects := 0
	totalSize := int64(0)
	for _, chunk := range chunks {
		totalObjects += chunk.ObjectsCount
		totalSize += chunk.SizeBytes
	}
	r.Logger.Info("Chunks summary",
		"checkpoint", checkpointName,
		"chunksCount", len(chunks),
		"totalObjects", totalObjects,
		"totalSizeBytes", totalSize)
	checkpoint.Status.Chunks = chunks
	checkpoint.Status.TotalObjects = totalObjects
	checkpoint.Status.TotalSizeBytes = totalSize
	now := metav1.Now()
	setSingleCondition(&checkpoint.Status.Conditions, metav1.Condition{
		Type:               storagev1alpha1.ManifestCheckpointConditionTypeReady,
		Status:             metav1.ConditionTrue,
		Reason:             storagev1alpha1.ManifestCheckpointConditionReasonCompleted,
		Message:            fmt.Sprintf("Checkpoint created with %d chunks, %d objects", len(chunks), totalObjects),
		LastTransitionTime: now,
	})
	if err := r.Status().Update(ctx, checkpoint); err != nil {
		r.Logger.Error("Failed to update checkpoint status", logger.Err(err), slog.Any("checkpoint", checkpointName), slog.Any("chunks", len(chunks)), slog.Any("totalObjects", totalObjects))
		return ctrl.Result{}, err
	}
	r.Logger.Info("✅ Step 4 complete: Updated checkpoint status",
		"checkpoint", checkpointName,
		"chunks", len(chunks),
		"totalObjects", totalObjects)

	// Publish checkpointName now, but keep MCR Processing until SnapshotContent owns the artifact.
	mcr.Status.CheckpointName = checkpointName
	if err := r.markMCRCheckpointPendingHandoff(ctx, mcr, checkpointName, fmt.Sprintf("Checkpoint %s created; waiting for SnapshotContent ownerRef handoff", checkpointName)); err != nil {
		return ctrl.Result{}, err
	}
	return r.finalizeMCRIfCheckpointHandedOff(ctx, mcr, checkpoint)
}

func (r *ManifestCheckpointController) finalizeMCRIfCheckpointHandedOff(
	ctx context.Context,
	mcr *storagev1alpha1.ManifestCaptureRequest,
	checkpoint *storagev1alpha1.ManifestCheckpoint,
) (ctrl.Result, error) {
	ready := meta.FindStatusCondition(checkpoint.Status.Conditions, storagev1alpha1.ManifestCheckpointConditionTypeReady)
	if ready == nil {
		if err := r.markMCRCheckpointPendingHandoff(ctx, mcr, checkpoint.Name, fmt.Sprintf("Checkpoint %s has no Ready condition yet", checkpoint.Name)); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: 500 * time.Millisecond}, nil
	}
	if ready.Status == metav1.ConditionFalse && ready.Reason == storagev1alpha1.ManifestCheckpointConditionReasonFailed {
		// The failure is recorded and final, so what an earlier attempt has written is of no use.
		if err := r.deleteChunksOfFailedCheckpoint(ctx, checkpoint); err != nil {
			return ctrl.Result{}, err
		}
		// The snapshot learns about the failure from the checkpoint, which it finds by this name.
		mcr.Status.CheckpointName = checkpoint.Name
		if err := r.finalizeMCR(ctx, mcr, metav1.ConditionFalse, storagev1alpha1.ManifestCaptureRequestConditionReasonFailed, ready.Message); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}
	if ready.Status != metav1.ConditionTrue {
		if err := r.markMCRCheckpointPendingHandoff(ctx, mcr, checkpoint.Name, ready.Message); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: 500 * time.Millisecond}, nil
	}
	if !manifestCheckpointOwnedBySnapshotContent(checkpoint) {
		if err := r.markMCRCheckpointPendingHandoff(ctx, mcr, checkpoint.Name, fmt.Sprintf("Checkpoint %s is Ready; waiting for SnapshotContent ownerRef handoff", checkpoint.Name)); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: 500 * time.Millisecond}, nil
	}
	mcr.Status.CheckpointName = checkpoint.Name
	if err := r.finalizeMCR(ctx, mcr, metav1.ConditionTrue, storagev1alpha1.ManifestCaptureRequestConditionReasonCompleted, fmt.Sprintf("Checkpoint %s handed off to SnapshotContent", checkpoint.Name)); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// nameFailedCheckpoint publishes the name of the failed checkpoint in a request that ended without it, as earlier
// versions left it. Any other terminal request is not touched.
func (r *ManifestCheckpointController) nameFailedCheckpoint(ctx context.Context, mcr *storagev1alpha1.ManifestCaptureRequest) (ctrl.Result, error) {
	if mcr.Status.CheckpointName != "" ||
		!meta.IsStatusConditionFalse(mcr.Status.Conditions, storagev1alpha1.ManifestCaptureRequestConditionTypeReady) {
		return ctrl.Result{}, nil
	}
	checkpoint, err := failedCheckpointOf(ctx, r.Client, mcr)
	if err != nil || checkpoint == nil {
		return ctrl.Result{}, err
	}
	// The snapshot reads the checkpoint from the same cache, so the name is published only once the hint is there.
	if added, err := r.addRecreateHint(ctx, checkpoint); err != nil || added {
		return ctrl.Result{RequeueAfter: 500 * time.Millisecond}, err
	}
	return r.finalizeMCRIfCheckpointHandedOff(ctx, mcr, checkpoint)
}

const (
	// recreateHint is added to the failure recorded by an earlier version, which does not tell what to do.
	recreateHint = ". The capture is not repeated: delete the snapshot and create a new one"
	// maxConditionMessage is the maxLength of the message of a condition in the CRDs.
	maxConditionMessage = 32768
)

// addRecreateHint adds the hint to the message of the failed checkpoint, once, and reports whether it did. A message
// that has no room for it is left as it is.
func (r *ManifestCheckpointController) addRecreateHint(ctx context.Context, checkpoint *storagev1alpha1.ManifestCheckpoint) (bool, error) {
	ready := meta.FindStatusCondition(checkpoint.Status.Conditions, storagev1alpha1.ManifestCheckpointConditionTypeReady)
	if strings.HasSuffix(ready.Message, recreateHint) || len(ready.Message)+len(recreateHint) > maxConditionMessage {
		return false, nil
	}
	ready.Message += recreateHint
	if err := r.Status().Update(ctx, checkpoint); err != nil {
		return false, fmt.Errorf("add the hint to the failed ManifestCheckpoint %s: %w", checkpoint.Name, err)
	}
	return true, nil
}

// failedCheckpointOf returns the checkpoint of the request if it has failed, and nil otherwise. The name is derived
// from the uid of the request, so the checkpoint cannot belong to another one.
func failedCheckpointOf(ctx context.Context, reader client.Reader, mcr *storagev1alpha1.ManifestCaptureRequest) (*storagev1alpha1.ManifestCheckpoint, error) {
	checkpoint := &storagev1alpha1.ManifestCheckpoint{}
	if err := reader.Get(ctx, client.ObjectKey{Name: namespacemanifest.GenerateManifestCheckpointNameFromUID(mcr.UID)}, checkpoint); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if ready := meta.FindStatusCondition(checkpoint.Status.Conditions, storagev1alpha1.ManifestCheckpointConditionTypeReady); ready == nil ||
		ready.Status != metav1.ConditionFalse || ready.Reason != storagev1alpha1.ManifestCheckpointConditionReasonFailed {
		return nil, nil
	}
	return checkpoint, nil
}

// holdsFailureOfLiveSnapshot reports whether the request is all that keeps the reason of a failed capture for its
// snapshot. Requests of earlier versions do not name the checkpoint until they are reconciled.
func holdsFailureOfLiveSnapshot(ctx context.Context, reader client.Reader, mcr *storagev1alpha1.ManifestCaptureRequest) (bool, error) {
	if metav1.GetControllerOf(mcr) == nil ||
		!meta.IsStatusConditionFalse(mcr.Status.Conditions, storagev1alpha1.ManifestCaptureRequestConditionTypeReady) {
		return false, nil
	}
	if mcr.Status.CheckpointName != "" {
		return true, nil
	}
	checkpoint, err := failedCheckpointOf(ctx, reader, mcr)
	return checkpoint != nil, err
}

// deleteUnchanged deletes the request unless it has changed since it was read.
func deleteUnchanged(ctx context.Context, c client.Client, mcr *storagev1alpha1.ManifestCaptureRequest) error {
	return c.Delete(ctx, mcr, client.Preconditions{UID: &mcr.UID, ResourceVersion: &mcr.ResourceVersion})
}

// deleteChunksOfFailedCheckpoint deletes the chunks that were written before the capture failed. They are written in
// order, so the first missing one ends the search, and deleted from the last to the first, so an interrupted deletion
// leaves no gap that would hide the rest. A chunk of another checkpoint is never touched.
func (r *ManifestCheckpointController) deleteChunksOfFailedCheckpoint(ctx context.Context, checkpoint *storagev1alpha1.ManifestCheckpoint) error {
	var chunks []*metav1.PartialObjectMetadata
	for {
		chunk := &metav1.PartialObjectMetadata{}
		chunk.SetGroupVersionKind(storagev1alpha1.SchemeGroupVersion.WithKind("ManifestCheckpointContentChunk"))
		name := names.ChunkName(checkpoint.UID, len(chunks))
		if err := r.APIReader.Get(ctx, client.ObjectKey{Name: name}, chunk); err != nil {
			if errors.IsNotFound(err) {
				break
			}
			return fmt.Errorf("get chunk %s of the failed checkpoint %s: %w", name, checkpoint.Name, err)
		}
		if owner := metav1.GetControllerOf(chunk); owner == nil || owner.UID != checkpoint.UID {
			break
		}
		chunks = append(chunks, chunk)
	}
	for _, chunk := range slices.Backward(chunks) {
		if err := r.Delete(ctx, chunk, client.Preconditions{UID: &chunk.UID}); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("delete chunk %s of the failed checkpoint %s: %w", chunk.Name, checkpoint.Name, err)
		}
	}
	return nil
}

// manifestCheckpointDoneOrFailed reports whether the checkpoint has reached a stable state where no
// further chunk creation is needed: Ready=True (Completed) or Ready=False with reason Failed
// (terminal). A checkpoint that is still Processing (or has no Ready condition yet) returns false so
// the caller resumes chunk creation instead of prematurely treating it as handed off.
func manifestCheckpointDoneOrFailed(cp *storagev1alpha1.ManifestCheckpoint) bool {
	ready := meta.FindStatusCondition(cp.Status.Conditions, storagev1alpha1.ManifestCheckpointConditionTypeReady)
	if ready == nil {
		return false
	}
	return ready.Status == metav1.ConditionTrue ||
		(ready.Status == metav1.ConditionFalse && ready.Reason == storagev1alpha1.ManifestCheckpointConditionReasonFailed)
}

func manifestCheckpointOwnedBySnapshotContent(checkpoint *storagev1alpha1.ManifestCheckpoint) bool {
	for _, ref := range checkpoint.OwnerReferences {
		if ref.APIVersion == snapstorage.SchemeGroupVersion.String() && ref.Kind == "SnapshotContent" && ref.Name != "" {
			return true
		}
	}
	return false
}

func (r *ManifestCheckpointController) markMCRCheckpointPendingHandoff(ctx context.Context, mcr *storagev1alpha1.ManifestCaptureRequest, checkpointName, message string) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := &storagev1alpha1.ManifestCaptureRequest{}
		if err := r.Get(ctx, client.ObjectKeyFromObject(mcr), current); err != nil {
			return err
		}
		current.Status.CheckpointName = checkpointName
		readyCondition := meta.FindStatusCondition(current.Status.Conditions, storagev1alpha1.ManifestCaptureRequestConditionTypeReady)
		transitionTime := metav1.Now()
		if readyCondition != nil && readyCondition.Reason == storagev1alpha1.ManifestCaptureRequestConditionReasonProcessing {
			transitionTime = readyCondition.LastTransitionTime
		}
		setSingleCondition(&current.Status.Conditions, metav1.Condition{
			Type:               storagev1alpha1.ManifestCaptureRequestConditionTypeReady,
			Status:             metav1.ConditionFalse,
			Reason:             storagev1alpha1.ManifestCaptureRequestConditionReasonProcessing,
			Message:            message,
			LastTransitionTime: transitionTime,
		})
		return r.Status().Update(ctx, current)
	})
}

func (r *ManifestCheckpointController) collectTargetObjects(ctx context.Context, mcr *storagev1alpha1.ManifestCaptureRequest) ([]unstructured.Unstructured, error) {
	var objects []unstructured.Unstructured
	collected := make(map[string]bool) // Track collected objects to avoid duplicates

	// Stage B is VERBATIM: fetch each explicit target and store it raw. Object selection and any
	// field-level transformation are NOT done here — the MCR creator owns the target list (a namespace
	// snapshot builds it via discovery in Stage A; a domain controller passes explicit targets), and all
	// sanitization happens on the restore read-path (internal/usecase/restore). Capture stores manifests
	// AS-IS (status included) so the MCP is the source of truth for import/export.
	addObject := func(obj *unstructured.Unstructured) {
		key := fmt.Sprintf("%s/%s/%s/%s",
			obj.GetAPIVersion(),
			obj.GetKind(),
			obj.GetNamespace(),
			obj.GetName())
		if collected[key] {
			return
		}
		collected[key] = true
		objects = append(objects, *obj)
	}

	// MCR targets are namespaced in the same namespace as the ManifestCaptureRequest, EXCEPT the namespace's
	// own Namespace object — the ONLY cluster-scoped target a namespace capture may hold (name must equal
	// mcr.Namespace). Scope is resolved via the RESTMapper; any other cluster-scoped target is a permanent
	// misuse of a namespaced MCR and is rejected terminally (see the terminalCaptureError handling in
	// processCaptureRequest). This is the actor-independent guard: it holds regardless of who created the MCR.
	for _, target := range mcr.Spec.Targets {
		gv, err := schema.ParseGroupVersion(target.APIVersion)
		if err != nil {
			return nil, fmt.Errorf("invalid apiVersion %s: %w", target.APIVersion, err)
		}

		gvk := schema.GroupVersionKind{Group: gv.Group, Version: gv.Version, Kind: target.Kind}

		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(gvk)
		obj.SetName(target.Name)

		mapping, err := r.RESTMapper().RESTMapping(gvk.GroupKind(), gvk.Version)
		if err != nil {
			// The RESTMapper/discovery can lag behind freshly-registered kinds, so a mapping miss is
			// transient (requeue) rather than terminal — a momentary discovery gap must never wedge the
			// snapshot. Returning a plain (non-terminalCaptureError) error keeps this on the retry path.
			return nil, fmt.Errorf("restmapping %s: %w", gvk, err)
		}

		var key client.ObjectKey
		if mapping.Scope.Name() == meta.RESTScopeNameRoot {
			// Cluster-scoped: only the capture's own Namespace is allowed (name == mcr.Namespace).
			if gvk.Group != "" || gvk.Version != "v1" || gvk.Kind != "Namespace" || target.Name != mcr.Namespace {
				return nil, terminalCapturef("cluster-scoped target %s/%s is not allowed in a namespace capture (only Namespace %q)", target.APIVersion, target.Kind, mcr.Namespace)
			}
			// A cluster-scoped GET keys on name only, and the captured object carries an empty namespace so
			// the restore sanitizer drops it (metadata.namespace == "") and the dedup uses the _cluster key.
			key = client.ObjectKey{Name: target.Name}
			obj.SetNamespace("")
		} else {
			key = client.ObjectKey{Namespace: mcr.Namespace, Name: target.Name}
			obj.SetNamespace(mcr.Namespace)
		}

		if err := r.Get(ctx, key, obj); err != nil {
			// Preserve original error for IsNotFound check in caller
			// errors.IsNotFound works with wrapped errors (fmt.Errorf with %w preserves error type via errors.Unwrap)
			// NotFound → Ready=False immediately (terminal state)
			// To retry, user must delete and recreate MCR
			return nil, fmt.Errorf("failed to get %s %s: %w", target.Kind, key.String(), err)
		}

		addObject(obj)
	}

	// Sort by: groupVersion, kind, namespace, name (stable chunk content / drift checks).
	r.sortObjects(objects)

	return objects, nil
}

// sortObjects sorts objects by groupVersion, kind, namespace, name (TZ section 5, step 4)
func (r *ManifestCheckpointController) sortObjects(objects []unstructured.Unstructured) {
	sort.Slice(objects, func(i, j int) bool {
		objI := objects[i]
		objJ := objects[j]

		// Compare by groupVersion
		if objI.GetAPIVersion() != objJ.GetAPIVersion() {
			return objI.GetAPIVersion() < objJ.GetAPIVersion()
		}

		// Compare by kind
		if objI.GetKind() != objJ.GetKind() {
			return objI.GetKind() < objJ.GetKind()
		}

		// Compare by namespace
		if objI.GetNamespace() != objJ.GetNamespace() {
			return objI.GetNamespace() < objJ.GetNamespace()
		}

		// Compare by name
		return objI.GetName() < objJ.GetName()
	})
}

func (r *ManifestCheckpointController) createChunks(ctx context.Context, checkpointName string, checkpointUID string, objects []unstructured.Unstructured) ([]storagev1alpha1.ChunkInfo, error) {
	// Snapshot the size limit once under the config lock (see configMu): a concurrent reconcile may be
	// rewriting Config via loadConfigFromConfigMap while this chunking runs.
	// A larger configured limit would build chunks the API server refuses.
	maxChunkSize := min(r.configMaxChunkSizeBytes(), manifestchunk.MaxPayloadBytes)
	r.Logger.Info("createChunks: Starting",
		"checkpoint", checkpointName,
		"objects", len(objects),
		"maxChunkSizeBytes", maxChunkSize)

	createEmptyChunk := func() ([]storagev1alpha1.ChunkInfo, error) {
		emptyJSON := []byte("[]")
		// Get gzip bytes first for size calculation
		gzipBytes, err := r.compressToBytes(emptyJSON)
		if err != nil {
			return nil, terminalCapturef("failed to compress empty chunk: %w", err)
		}
		// Encode to base64 for storage
		compressed := base64.StdEncoding.EncodeToString(gzipBytes)

		chunkName := names.ChunkName(types.UID(checkpointUID), 0)

		chunk := &storagev1alpha1.ManifestCheckpointContentChunk{
			TypeMeta: metav1.TypeMeta{
				APIVersion: "state-snapshotter.deckhouse.io/v1alpha1",
				Kind:       "ManifestCheckpointContentChunk",
			},
			ObjectMeta: metav1.ObjectMeta{
				Name: chunkName,
				OwnerReferences: []metav1.OwnerReference{
					{
						APIVersion: "state-snapshotter.deckhouse.io/v1alpha1",
						Kind:       "ManifestCheckpoint",
						Name:       checkpointName,
						UID:        types.UID(checkpointUID),
						// Setting Controller=true to enable GC: when checkpoint is deleted, chunks should be deleted
						// Both ManifestCheckpoint and Chunk are cluster-scoped, so ownerRef is valid
						Controller: func() *bool { b := true; return &b }(),
					},
				},
			},
			Spec: storagev1alpha1.ManifestCheckpointContentChunkSpec{
				CheckpointName: checkpointName,
				Index:          0,
				Data:           compressed,
				ObjectsCount:   0,
				Checksum:       r.calculateChunkChecksum(compressed),
			},
		}

		if err := r.Create(ctx, chunk); err != nil && !errors.IsAlreadyExists(err) {
			// Transient apiserver/network errors are requeued (plain error); only genuine shape/size
			// rejections are terminal so a momentary hiccup does not wedge the snapshot.
			if chunkCreateErrorIsTerminal(err) {
				return nil, terminalCapturef("failed to create empty chunk: %w", err)
			}
			return nil, fmt.Errorf("failed to create empty chunk: %w", err)
		}

		// Calculate checksum for ChunkInfo (same as in chunk resource)
		checksum := r.calculateChunkChecksum(compressed)

		return []storagev1alpha1.ChunkInfo{
			{
				Name:         chunkName,
				Index:        0,
				ObjectsCount: 0,
				SizeBytes:    int64(len(gzipBytes)), // Use gzip bytes size, not base64 string size
				Checksum:     checksum,
			},
		}, nil
	}

	// Handle empty objects
	if len(objects) == 0 {
		r.Logger.Info("createChunks: No objects to chunk, creating empty chunk")
		return createEmptyChunk()
	}

	// Convert objects to JSON array format
	// Normalize objects to ensure they are pure map[string]interface{} without yaml.MapSlice
	// This prevents Key/Value serialization when reading chunks later
	jsonObjects := make([]interface{}, 0, len(objects))
	for _, obj := range objects {
		// Verbatim: objects are stored raw (no field cleaning, no secret stripping). Selection already
		// happened upstream (Stage A / MCR creator). Sanitization is a restore read-path concern.

		// Normalize object to ensure clean JSON serialization
		normalized := r.normalizeObjectForJSON(obj.Object)

		// FIX: Ensure apiVersion and kind are present in normalized object
		// normalizeObjectForJSON works on obj.Object (map), which doesn't include TypeMeta
		// We need to explicitly add apiVersion and kind to the normalized map
		if normalizedMap, ok := normalized.(map[string]interface{}); ok {
			normalizedMap["apiVersion"] = obj.GetAPIVersion()
			normalizedMap["kind"] = obj.GetKind()
			// Verbatim capture has exactly ONE field-level exception: strip the self-induced,
			// transient protection finalizers our own capture provoked (see
			// transientCaptureFinalizerDenylist). Done on the normalized serialization copy, not on
			// obj.Object, so the source object is never mutated.
			stripTransientCaptureFinalizers(normalizedMap)
		}

		jsonObjects = append(jsonObjects, normalized)
	}
	if len(jsonObjects) == 0 {
		r.Logger.Info("createChunks: No objects to chunk, creating empty chunk")
		return createEmptyChunk()
	}

	// Split objects into chunks based on COMPRESSED size
	// We need to estimate compressed size, so we'll use a conservative approach
	//
	// NOTE: Format implementation (it is NOT "one gzip stream split into chunks"):
	// Each chunk contains its own gzipped JSON array of objects, not a split of one global gzip.
	// This allows precise control over final compressed+base64 size per chunk.
	// Compression ratio may be slightly worse than a single global gzip, but is more practical.
	type chunkData struct {
		objects []interface{}
	}
	chunks := make([]chunkData, 0)
	currentChunk := chunkData{objects: make([]interface{}, 0)}
	var tooLarge []manifestchunk.TooLargeObject

	for i, obj := range jsonObjects {
		// Check if adding this object would exceed the limit
		// We estimate compressed size by checking the current chunk + new object
		testChunk := make([]interface{}, len(currentChunk.objects))
		copy(testChunk, currentChunk.objects)
		testChunk = append(testChunk, obj)

		testJSON, err := json.Marshal(testChunk)
		if err != nil {
			return nil, terminalCapturef("failed to marshal test chunk: %w", err)
		}

		// Compress to check actual size (compare gzip bytes, not base64 string)
		gzipBytes, err := r.compressToBytes(testJSON)
		if err != nil {
			return nil, terminalCapturef("failed to compress test chunk: %w", err)
		}

		// If compressed size exceeds limit, finalize current chunk first
		// Compare gzip bytes size (not base64 string) to match etcd/apiserver object size limits
		if len(gzipBytes) > int(maxChunkSize) {
			// If current chunk is not empty, save it
			if len(currentChunk.objects) > 0 {
				chunks = append(chunks, currentChunk)
				currentChunk = chunkData{objects: make([]interface{}, 0)}
			}

			// Now check if single object exceeds limit
			singleObjJSON, _ := json.Marshal([]interface{}{obj})
			singleGzipBytes, err := r.compressToBytes(singleObjJSON)
			if err == nil && len(singleGzipBytes) > manifestchunk.MaxPayloadBytes {
				tooLarge = append(tooLarge, manifestchunk.TooLargeObject{
					Kind:         objects[i].GetKind(),
					Namespace:    objects[i].GetNamespace(),
					Name:         objects[i].GetName(),
					PayloadBytes: len(singleGzipBytes),
				})
				continue
			}
			if err == nil && len(singleGzipBytes) > int(maxChunkSize) {
				r.Logger.Warn("Object exceeds MaxChunkSizeBytes - storing it in a chunk of its own",
					"compressedSizeBytes", len(singleGzipBytes),
					"maxSizeBytes", maxChunkSize)
				chunks = append(chunks, chunkData{objects: []interface{}{obj}})
				continue
			}
		}

		// Add object to current chunk
		currentChunk.objects = append(currentChunk.objects, obj)
	}

	if len(tooLarge) > 0 {
		return nil, &terminalCaptureError{err: &manifestchunk.TooLargeError{Objects: tooLarge}}
	}

	// Add last chunk if not empty
	if len(currentChunk.objects) > 0 {
		chunks = append(chunks, currentChunk)
	}

	r.Logger.Info("createChunks: Split complete",
		"totalChunks", len(chunks),
		"totalObjects", len(objects))

	// Create chunk resources
	chunkInfos := make([]storagev1alpha1.ChunkInfo, 0, len(chunks))
	for i, chunk := range chunks {
		// Chunk name keyed by the ManifestCheckpoint UID (unified scheme, see api/names). The
		// name is recorded in status.chunks[].name and read back from there, so consumers never
		// reverse-derive it.
		chunkName := names.ChunkName(types.UID(checkpointUID), i)

		// Marshal chunk objects to JSON array
		chunkJSON, err := json.Marshal(chunk.objects)
		if err != nil {
			return nil, terminalCapturef("failed to marshal chunk %d: %w", i, err)
		}

		// Compress and encode (each chunk has its own gzip, not a split of one global gzip)
		// Get gzip bytes first for size calculation (SizeBytes should reflect etcd/apiserver object size)
		gzipBytes, err := r.compressToBytes(chunkJSON)
		if err != nil {
			return nil, terminalCapturef("failed to compress chunk %d: %w", i, err)
		}
		// Encode to base64 for storage
		compressed := base64.StdEncoding.EncodeToString(gzipBytes)

		objectsCount := len(chunk.objects)

		// Calculate checksum once (used both in chunk resource and ChunkInfo)
		checksum := r.calculateChunkChecksum(compressed)

		// Create chunk resource
		chunk := &storagev1alpha1.ManifestCheckpointContentChunk{
			TypeMeta: metav1.TypeMeta{
				APIVersion: "state-snapshotter.deckhouse.io/v1alpha1",
				Kind:       "ManifestCheckpointContentChunk",
			},
			ObjectMeta: metav1.ObjectMeta{
				Name: chunkName,
				OwnerReferences: []metav1.OwnerReference{
					{
						APIVersion: "state-snapshotter.deckhouse.io/v1alpha1",
						Kind:       "ManifestCheckpoint",
						Name:       checkpointName,
						UID:        types.UID(checkpointUID),
						// Setting Controller=true to enable GC: when checkpoint is deleted, chunks should be deleted
						// Both ManifestCheckpoint and Chunk are cluster-scoped, so ownerRef is valid
						Controller: func() *bool { b := true; return &b }(),
					},
				},
			},
			Spec: storagev1alpha1.ManifestCheckpointContentChunkSpec{
				CheckpointName: checkpointName,
				Index:          i,
				Data:           compressed,
				ObjectsCount:   objectsCount,
				Checksum:       checksum,
			},
		}

		// Create chunk (fail-fast semantics - consistent with MCR lifecycle)
		r.Logger.Info("Creating chunk",
			"chunk", chunkName,
			"index", i,
			"checkpoint", checkpointName,
			"objects", objectsCount,
			"sizeBytes", len(gzipBytes))
		err = r.Create(ctx, chunk)
		switch {
		case err == nil:
			r.Logger.Info("✅ Chunk created successfully",
				"chunk", chunkName,
				"index", i,
				"objects", objectsCount,
				"sizeBytes", len(gzipBytes))
		case errors.IsAlreadyExists(err):
			// Chunk already exists, get it to verify (idempotency check)
			r.Logger.Info("Chunk already exists, verifying",
				"chunk", chunkName,
				"index", i,
				"checkpoint", checkpointName)
			if err := r.Get(ctx, client.ObjectKey{Name: chunkName}, chunk); err != nil {
				r.Logger.Error("Failed to get existing chunk", logger.Err(err), slog.String("chunk", chunkName))
				// Transient read error: requeue (plain error), do not wedge the snapshot.
				return nil, fmt.Errorf("failed to get existing chunk %s: %w", chunkName, err)
			}
			// Verify it's the same chunk (same index, checkpoint, and checksum)
			if chunk.Spec.CheckpointName == checkpointName && chunk.Spec.Index == i {
				// Verify checksum matches to ensure data consistency (idempotency check)
				if chunk.Spec.Checksum != checksum {
					r.Logger.Error("Chunk exists but checksum mismatch (data inconsistency detected)", slog.Any("chunk", chunkName), slog.Any("expectedChecksum", checksum), slog.Any("actualChecksum", chunk.Spec.Checksum), slog.Any("checkpoint", checkpointName), slog.Any("index", i))
					return nil, terminalCapturef("chunk %s already exists but checksum mismatch: expected %s, got %s", chunkName, checksum, chunk.Spec.Checksum)
				}
				r.Logger.Info("✅ Chunk already exists and matches (index, checkpoint, checksum)",
					"chunk", chunkName,
					"index", i,
					"checkpoint", chunk.Spec.CheckpointName,
					"checksum", checksum)
			} else {
				// If it's a different chunk, this is an error
				r.Logger.Error("Chunk exists but belongs to different checkpoint", slog.Any("chunk", chunkName), slog.Any("expectedCheckpoint", checkpointName), slog.Any("actualCheckpoint", chunk.Spec.CheckpointName), slog.Any("expectedIndex", i), slog.Any("actualIndex", chunk.Spec.Index))
				return nil, terminalCapturef("chunk %s already exists but belongs to different checkpoint", chunkName)
			}
		default:
			r.Logger.Error("Failed to create chunk", logger.Err(err), slog.Any("chunk", chunkName), slog.Any("checkpoint", checkpointName), slog.Any("index", i), slog.Any("sizeBytes", len(gzipBytes)))
			// Only validation/shape/size rejections are terminal; every other error (timeouts, 5xx,
			// connection blips, Forbidden during rollout) is transient and requeued so a momentary
			// apiserver hiccup does not wedge the whole snapshot. createChunks resumes idempotently
			// (the AlreadyExists branch above verifies checksum on re-run).
			if chunkCreateErrorIsTerminal(err) {
				return nil, terminalCapturef("failed to create chunk %s: %w", chunkName, err)
			}
			return nil, fmt.Errorf("failed to create chunk %s: %w", chunkName, err)
		}

		// checksum already calculated above, reuse it
		chunkInfos = append(chunkInfos, storagev1alpha1.ChunkInfo{
			Name:         chunkName,
			Index:        i,
			ObjectsCount: objectsCount,
			SizeBytes:    int64(len(gzipBytes)), // Use gzip bytes size, not base64 string size
			Checksum:     checksum,              // Reuse checksum calculated above
		})

		r.Logger.Info("Created chunk",
			"checkpoint", checkpointName,
			"chunk", chunkName,
			"index", i,
			"objects", objectsCount,
			"sizeBytes", len(gzipBytes))
	}

	return chunkInfos, nil
}

// compressToBytes compresses data with gzip and returns the compressed bytes.
// This is used for size checking against MaxChunkSizeBytes limit.
func (r *ManifestCheckpointController) compressToBytes(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	if _, err := gw.Write(data); err != nil {
		return nil, fmt.Errorf("failed to write to gzip: %w", err)
	}
	if err := gw.Close(); err != nil {
		return nil, fmt.Errorf("failed to close gzip: %w", err)
	}
	return buf.Bytes(), nil
}

// normalizeObjectForJSON normalizes an object to ensure it's a pure map[string]interface{}
// without yaml.MapSlice structures. This prevents Key/Value serialization when reading chunks.
// Uses JSON round-trip to ensure clean format.
func (r *ManifestCheckpointController) normalizeObjectForJSON(obj interface{}) interface{} {
	if obj == nil {
		return nil
	}

	// Use JSON round-trip to normalize the object
	// This ensures any yaml.MapSlice or other special structures are converted to standard JSON types
	jsonData, err := json.Marshal(obj)
	if err != nil {
		r.Logger.Warn("Failed to marshal object for normalization, using as-is", logger.Err(err))
		return obj
	}

	var normalized interface{}
	if err := json.Unmarshal(jsonData, &normalized); err != nil {
		r.Logger.Warn("Failed to unmarshal normalized object, using as-is", logger.Err(err))
		return obj
	}

	return normalized
}

// calculateChunkChecksum calculates SHA256 hash of the compressed chunk data
func (r *ManifestCheckpointController) calculateChunkChecksum(compressedData string) string {
	// Decode base64 to get raw compressed data
	data, err := base64.StdEncoding.DecodeString(compressedData)
	if err != nil {
		// If decoding fails, hash the base64 string itself
		data = []byte(compressedData)
	}
	hash := sha256.Sum256(data)
	return hex.EncodeToString(hash[:])
}

// loadConfigFromConfigMap loads controller configuration from optional ConfigMap
// ConfigMap name: state-snapshotter-config (in controller namespace)
// This ConfigMap is optional - if not found, controller uses defaults from Go code
// ConfigMap allows runtime configuration without restart:
//   - maxChunkSizeBytes: maximum chunk size for checkpoint content (default: 800000)
//   - defaultTTL: default TTL for ManifestCaptureRequest (default: 168h, see config.DefaultTTL)
//
// See templates/controller/configmap.yaml for ConfigMap structure
func (r *ManifestCheckpointController) loadConfigFromConfigMap(ctx context.Context) error {
	if r.Config == nil {
		return fmt.Errorf("config is nil")
	}

	configMap := &corev1.ConfigMap{}
	configMapName := config.ConfigMapName
	namespace := r.Config.ControllerNamespace

	if err := r.Get(ctx, client.ObjectKey{
		Namespace: namespace,
		Name:      configMapName,
	}, configMap); err != nil {
		// ConfigMap not found - use defaults from Go code
		// This is expected and normal if user didn't provide custom configuration via Helm values
		// ConfigMap is only created when user sets controller.config.* values in Helm chart
		if errors.IsNotFound(err) {
			r.Logger.Debug("Optional controller ConfigMap not found, using defaults from code",
				"configMap", configMapName,
				"namespace", namespace,
				"note", "ConfigMap is optional - create it via Helm values (controller.config.*) to override defaults",
				"defaultMaxChunkSizeBytes", r.configMaxChunkSizeBytes(),
				"defaultTTL", r.configDefaultTTL())
			return nil
		}
		return fmt.Errorf("failed to get controller ConfigMap %s/%s: %w", namespace, configMapName, err)
	}

	// Load config from ConfigMap data (overrides defaults) under the config write lock (see configMu),
	// then snapshot the loaded values for logging so the read is consistent with the write.
	r.configMu.Lock()
	r.Config.LoadFromConfigMap(configMap.Data)
	loadedMaxChunk := r.Config.MaxChunkSizeBytes
	loadedTTL := r.Config.DefaultTTL
	r.configMu.Unlock()
	r.Logger.Info("Loaded controller configuration from ConfigMap",
		"configMap", fmt.Sprintf("%s/%s", namespace, configMapName),
		"maxChunkSizeBytes", loadedMaxChunk,
		"defaultTTL", loadedTTL)

	return nil
}

// isTerminal checks if MCR is in terminal state.
// Terminal MCRs are immutable and should not be processed further.
// Terminality is determined by reason, not just status:
// - Processing is NOT terminal (operation in progress)
// - Completed, Failed are terminal
func (r *ManifestCheckpointController) isTerminal(mcr *storagev1alpha1.ManifestCaptureRequest) bool {
	readyCondition := meta.FindStatusCondition(mcr.Status.Conditions, storagev1alpha1.ManifestCaptureRequestConditionTypeReady)
	if readyCondition == nil {
		return false // No condition = not terminal
	}

	// Processing is NOT terminal
	if readyCondition.Reason == storagev1alpha1.ManifestCaptureRequestConditionReasonProcessing {
		return false
	}

	// Terminal states:
	// - True (always with Completed reason per contract)
	// - False with Failed (covers all failure cases)
	return readyCondition.Status == metav1.ConditionTrue ||
		readyCondition.Reason == storagev1alpha1.ManifestCaptureRequestConditionReasonFailed
}

// updateProcessingMessage updates the message in Processing condition without changing reason or LastTransitionTime.
// This allows showing progress to the user during long-running operations.
func (r *ManifestCheckpointController) updateProcessingMessage(
	ctx context.Context,
	mcr *storagev1alpha1.ManifestCaptureRequest,
	message string,
) {
	readyCondition := meta.FindStatusCondition(mcr.Status.Conditions, storagev1alpha1.ManifestCaptureRequestConditionTypeReady)
	if readyCondition == nil || readyCondition.Reason != storagev1alpha1.ManifestCaptureRequestConditionReasonProcessing {
		// Not in Processing state - nothing to update
		return
	}

	// Update only message, preserve reason and LastTransitionTime
	setSingleCondition(&mcr.Status.Conditions, metav1.Condition{
		Type:               storagev1alpha1.ManifestCaptureRequestConditionTypeReady,
		Status:             metav1.ConditionFalse,
		Reason:             storagev1alpha1.ManifestCaptureRequestConditionReasonProcessing,
		Message:            message,
		LastTransitionTime: readyCondition.LastTransitionTime, // Preserve original time
	})

	// Update status (best-effort, no retry for progress updates)
	if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := &storagev1alpha1.ManifestCaptureRequest{}
		if err := r.Get(ctx, client.ObjectKeyFromObject(mcr), current); err != nil {
			return err
		}
		// Re-check: still Processing?
		currentReadyCondition := meta.FindStatusCondition(current.Status.Conditions, storagev1alpha1.ManifestCaptureRequestConditionTypeReady)
		if currentReadyCondition == nil || currentReadyCondition.Reason != storagev1alpha1.ManifestCaptureRequestConditionReasonProcessing {
			// No longer Processing - skip update
			return nil
		}
		setSingleCondition(&current.Status.Conditions, metav1.Condition{
			Type:               storagev1alpha1.ManifestCaptureRequestConditionTypeReady,
			Status:             metav1.ConditionFalse,
			Reason:             storagev1alpha1.ManifestCaptureRequestConditionReasonProcessing,
			Message:            message,
			LastTransitionTime: currentReadyCondition.LastTransitionTime, // Preserve original time
		})
		return r.Status().Update(ctx, current)
	}); err != nil {
		// Log but don't fail - progress updates are best-effort
		r.Logger.Debug("Failed to update Processing message (non-critical)", "error", err)
	}
}

// finalizeMCR finalizes MCR by setting Ready condition, CompletionTimestamp, and updating status.
// This is a unified helper to eliminate code duplication across all finalization paths.
func (r *ManifestCheckpointController) finalizeMCR(
	ctx context.Context,
	mcr *storagev1alpha1.ManifestCaptureRequest,
	status metav1.ConditionStatus,
	reason, message string,
) error {
	// Validate reason matches status per contract
	if status == metav1.ConditionTrue {
		// Completed is the ONLY allowed reason for True
		if reason != storagev1alpha1.ManifestCaptureRequestConditionReasonCompleted {
			reason = storagev1alpha1.ManifestCaptureRequestConditionReasonCompleted // Force Completed for True
		}
	}
	if status == metav1.ConditionFalse {
		// Must have explicit reason for False
		if reason == "" || reason == storagev1alpha1.ManifestCaptureRequestConditionReasonCompleted {
			reason = storagev1alpha1.ManifestCaptureRequestConditionReasonFailed // Default to Failed for False
		}
	}

	now := metav1.Now()
	if mcr.Status.CompletionTimestamp == nil {
		mcr.Status.CompletionTimestamp = &now
	}
	setSingleCondition(&mcr.Status.Conditions, metav1.Condition{
		Type:               storagev1alpha1.ManifestCaptureRequestConditionTypeReady,
		Status:             status,
		Reason:             reason,
		Message:            message,
		LastTransitionTime: now,
	})

	// Update status (retry only for status conflicts)
	if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := &storagev1alpha1.ManifestCaptureRequest{}
		if err := r.Get(ctx, client.ObjectKeyFromObject(mcr), current); err != nil {
			return err
		}
		base := current.DeepCopy()
		current.Status = mcr.Status
		return r.Status().Patch(ctx, current, client.MergeFrom(base))
	}); err != nil {
		if errors.IsNotFound(err) {
			return nil // Object deleted - fine
		}
		return fmt.Errorf("failed to update MCR status: %w", err)
	}

	return nil
}

func (r *ManifestCheckpointController) SetupWithManager(mgr ctrl.Manager) error {
	// Runtime assertion: ensure required dependencies are set (fail-fast on incorrect wiring)
	if r.APIReader == nil {
		return fmt.Errorf("APIReader is required (UID barrier pattern)")
	}
	if r.Config == nil {
		return fmt.Errorf("Config is required")
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&storagev1alpha1.ManifestCaptureRequest{}).
		// Event-driven wake: a ManifestCheckpoint status/ownerRef change (chunk completion, then the
		// SnapshotContent ownerRef handoff done by SnapshotContentController) enqueues the owning MCR
		// directly, replacing the 500ms self-requeue handshake in finalizeMCRIfCheckpointHandedOff. The
		// checkpoint is owned by the execution ObjectKeeper (not the MCR), so Owns() cannot route it;
		// the mapper resolves the MCR from provenance labels. The 500ms requeue is kept as a backstop.
		Watches(&storagev1alpha1.ManifestCheckpoint{}, handler.EnqueueRequestsFromMapFunc(mapManifestCheckpointToMCR)).
		WithOptions(controller.Options{
			// Independent MCRs (one per manifest-only snapshot in the fan-out) queue behind a single
			// worker; parallel workers cut the multi-set capture wall. Config is now guarded by configMu
			// (configMaxChunkSizeBytes / configDefaultTTL + the write lock in loadConfigFromConfigMap), so
			// the per-reconcile config refresh no longer races concurrent readers.
			MaxConcurrentReconciles: 4,
			// Bound the per-item retry backoff so transient chunk-creation requeues (apiserver/network
			// blips) re-run quickly instead of backing off to the controller-runtime default (~16min),
			// which would stall a snapshot whose capture hit a momentary hiccup. Terminal failures
			// finalize without requeue, so this only affects the transient retry loop. Mirrors the
			// Snapshot controller's rate limiter (200ms floor -> 10s ceiling).
			RateLimiter: workqueue.NewTypedItemExponentialFailureRateLimiter[ctrl.Request](200*time.Millisecond, 10*time.Second),
		}).
		Complete(r)
}

// StartTTLScanner starts the TTL scanner.
// Should be called from manager.RunnableFunc to ensure it runs only on the leader replica.
// Scanner periodically lists all MCRs and deletes expired ones based on completionTimestamp + TTL.
//
// IMPORTANT: This method should be called from manager.RunnableFunc to ensure leader-only execution.
// RunnableFunc already runs in a separate goroutine, so we don't need an additional go statement.
// When leadership changes, ctx.Done() triggers graceful shutdown of the scanner.
// Scanner uses List() to get all MCRs and checks completionTimestamp + TTL from controller config.
// This approach is simpler than per-object reconcile and doesn't block the reconcile loop.
//
// TTL SCANNER CONTRACT:
//
// 1. Works only with terminal MCRs:
//   - Ready=True (completed successfully)
//   - Ready=False (failed, terminal error)
//   - Non-terminal MCRs are never touched
//
// 2. TTL source:
//   - TTL is ALWAYS taken from controller configuration (config.DefaultTTL)
//   - This ensures predictable cluster-wide retention policy
//
// 3. TTL calculation:
//   - TTL starts counting from CompletionTimestamp (when MCR reaches Ready=True or Ready=False)
//   - Expiration time = CompletionTimestamp + config.DefaultTTL
//   - Only MCRs with CompletionTimestamp are eligible for deletion
//   - A request whose checkpoint failed is kept as long as the snapshot that owns it
//
// 4. Scanner behavior:
//   - Scanner does NOT update status
//   - Scanner does NOT patch objects
//   - Scanner only performs List() and Delete() operations
//   - Deletion of MCR triggers GC of ObjectKeeper and ManifestCheckpoint through ownerReferences
//
// 5. Leader-only execution:
//   - Scanner runs only on the leader replica (enforced by manager.RunnableFunc)
//   - When leadership changes, ctx.Done() triggers graceful shutdown
func (r *ManifestCheckpointController) StartTTLScanner(ctx context.Context, client client.Client) {
	// Scanner interval: check every 5 minutes
	// This is a reasonable balance between responsiveness and API load
	scannerInterval := 5 * time.Minute
	ticker := time.NewTicker(scannerInterval)
	defer ticker.Stop()

	l := log.FromContext(ctx)
	l.Info("TTL scanner started", "interval", scannerInterval)

	// Run immediately on startup, then periodically
	r.scanAndDeleteExpiredMCRs(ctx, client)

	for {
		select {
		case <-ctx.Done():
			l.Info("TTL scanner stopped (context cancelled)")
			return
		case <-ticker.C:
			r.scanAndDeleteExpiredMCRs(ctx, client)
		}
	}
}

// scanAndDeleteExpiredMCRs lists all MCRs and deletes those where completionTimestamp + TTL < now.
//
// IMPORTANT:
// Actual TTL is controlled exclusively by controller configuration.
// This ensures predictable cluster-wide retention policy.
//
// TTL SEMANTICS:
// - TTL is ALWAYS taken from controller configuration (config.DefaultTTL).
// - This ensures consistent cleanup behavior: all MCRs use the same TTL policy defined by controller config.
// - TTL starts counting from CompletionTimestamp (when MCR reaches Ready=True or Ready=False).
func (r *ManifestCheckpointController) scanAndDeleteExpiredMCRs(ctx context.Context, client client.Client) {
	// Get TTL from controller config (this is the ONLY source of TTL timing)
	defaultTTL := config.DefaultTTL
	if r.Config != nil {
		if ttl := r.configDefaultTTL(); ttl > 0 {
			defaultTTL = ttl
		}
	}

	// Guard: if TTL is disabled (<= 0), skip scanning
	if defaultTTL <= 0 {
		log.FromContext(ctx).V(1).Info("TTL scanner disabled (ttl <= 0)")
		return
	}

	// List all MCRs across all namespaces
	mcrList := &storagev1alpha1.ManifestCaptureRequestList{}
	if err := client.List(ctx, mcrList); err != nil {
		log.FromContext(ctx).Error(err, "Failed to list ManifestCaptureRequests for TTL scan")
		return
	}

	now := time.Now()
	deletedCount := 0
	skippedCount := 0

	for i := range mcrList.Items {
		mcr := &mcrList.Items[i]

		// Skip if not terminal (Ready=True or Ready=False)
		if !r.isTerminal(mcr) {
			skippedCount++
			continue // Skip non-terminal MCRs
		}

		// Keep the failed request of a snapshot that still exists. Its checkpoint, which holds the reason of
		// the failure, is deleted with it: the snapshot would go back to waiting, or create the request again.
		// The request is deleted together with the snapshot, its owner.
		keep, err := holdsFailureOfLiveSnapshot(ctx, client, mcr)
		if err != nil {
			log.FromContext(ctx).Error(err, "Failed to get the checkpoint of a failed ManifestCaptureRequest, keeping the request until the next scan",
				"namespace", mcr.Namespace,
				"name", mcr.Name)
		}
		if keep || err != nil {
			skippedCount++
			continue
		}

		// Skip if no completionTimestamp
		if mcr.Status.CompletionTimestamp == nil {
			skippedCount++
			continue
		}

		// Check if TTL expired: completionTimestamp + defaultTTL < now
		completionTime := mcr.Status.CompletionTimestamp.Time
		expirationTime := completionTime.Add(defaultTTL)

		if now.After(expirationTime) {
			// TTL expired, delete the object
			log.FromContext(ctx).Info("TTL expired, deleting ManifestCaptureRequest",
				"namespace", mcr.Namespace,
				"name", mcr.Name,
				"completionTime", completionTime,
				"expirationTime", expirationTime,
				"ttl", defaultTTL)

			// MCP deletion is handled by ObjectKeeper (FollowObject + ownerRef).
			if err := deleteUnchanged(ctx, client, mcr); err != nil {
				switch {
				case errors.IsNotFound(err):
					// Already deleted, that's fine (double-delete is safe)
					log.FromContext(ctx).V(1).Info("MCR already deleted during TTL scan",
						"namespace", mcr.Namespace,
						"name", mcr.Name)
				case errors.IsConflict(err):
					log.FromContext(ctx).V(1).Info("MCR has changed during TTL scan, leaving it to the next one",
						"namespace", mcr.Namespace,
						"name", mcr.Name)
				default:
					log.FromContext(ctx).Error(err, "Failed to delete expired ManifestCaptureRequest",
						"namespace", mcr.Namespace,
						"name", mcr.Name)
				}
			} else {
				deletedCount++
			}
		}
	}

	if deletedCount > 0 || skippedCount > 0 {
		log.FromContext(ctx).V(1).Info("TTL scan completed",
			"total", len(mcrList.Items),
			"deleted", deletedCount,
			"skipped", skippedCount)
	}
}
