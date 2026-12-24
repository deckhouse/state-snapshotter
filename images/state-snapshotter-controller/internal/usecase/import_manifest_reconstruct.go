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
	"fmt"
	"io"
	"slices"
	"sort"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/deckhouse/state-snapshotter/api/names"
	storagev1alpha1 "github.com/deckhouse/state-snapshotter/api/v1alpha1"
	"github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/pkg/manifestchunk"
	"github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/pkg/namespacemanifest"
)

// reconstructMaxChunkBytes bounds a single reconstructed chunk's compressed (gzip) payload.
const reconstructMaxChunkBytes = manifestchunk.MaxPayloadBytes

const (
	// ReconstructedManifestCheckpointLabelKey marks a ManifestCheckpoint as reconstructed on the import
	// path (vs captured) — provenance only: it records HOW the MCP came to be, not WHERE from. Since
	// bind-first (the MCP is born owned by its SnapshotContent) there is no ObjectKeeper backstop keyed off
	// this label anymore; it is retained for diagnostics/traceability.
	ReconstructedManifestCheckpointLabelKey   = "state-snapshotter.deckhouse.io/reconstructed"
	reconstructedManifestCheckpointLabelValue = "true"
)

// ReconstructedManifestCheckpointName derives the deterministic cluster-scoped ManifestCheckpoint name
// for one snapshot node on the import path. It is stable across reconciles (idempotency) and unique
// per (import UID, node) pair. The name uses the same prefix as captured checkpoints so the chunk
// naming convention (prefix-stripped id) the archive service relies on holds.
func ReconstructedManifestCheckpointName(importUID types.UID, nodeID string) string {
	h := sha256.Sum256([]byte(string(importUID) + "/" + nodeID))
	return namespacemanifest.CheckpointNamePrefix + hex.EncodeToString(h[:8])
}

// IsCapturedCheckpoint reports whether the checkpoint holds manifests captured in this cluster rather than
// uploaded ones. A checkpoint that does not say so, or does not exist, is not taken for a captured one.
func IsCapturedCheckpoint(ctx context.Context, reader client.Reader, name string) (bool, error) {
	if name == "" {
		return false, nil
	}
	cp := &storagev1alpha1.ManifestCheckpoint{}
	if err := reader.Get(ctx, types.NamespacedName{Name: name}, cp); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("get ManifestCheckpoint %s: %w", name, err)
	}
	return cp.Labels[namespacemanifest.SourceRequestLabelKey] != "" && cp.Labels[ReconstructedManifestCheckpointLabelKey] == "", nil
}

// DeleteReconstructedManifestCheckpoint best-effort deletes the deterministically-named per-node
// ManifestCheckpoint that the import upload reconstructed for the import snapshot identified by importUID
// (its chunks cascade via ownerRef). Since bind-first the reconstructed MCP is born owned by its
// SnapshotContent, so deleting the content GCs it via the ownerRef chain; this explicit delete is a
// belt-and-suspenders for upgrade from the earlier ownerless/ObjectKeeper scheme (a stray pre-bind-first
// MCP keyed by the same UID). NotFound is treated as success.
func DeleteReconstructedManifestCheckpoint(ctx context.Context, c client.Client, importUID types.UID) error {
	if importUID == "" {
		return nil
	}
	name := ReconstructedManifestCheckpointName(importUID, "")
	cp := &storagev1alpha1.ManifestCheckpoint{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if err := c.Delete(ctx, cp); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete reconstructed ManifestCheckpoint %s: %w", name, err)
	}
	return nil
}

// ReconstructManifestCheckpoint builds a canonical, Ready ManifestCheckpoint (plus its chunks) named
// checkpointName from rawManifests (a JSON array of objects, the per-node manifests uploaded on
// import). The produced object is byte-for-byte readable by the restore loader / ArchiveService, so a
// pre-provisioned SnapshotContent that references it restores exactly like a captured one.
//
// It is idempotent: an already-Ready checkpoint is left untouched, and errOtherManifestsStored is returned
// if it, or a chunk of an unfinished or concurrent upload, holds other manifests. ownerRefs anchor the checkpoint
// for GC (the owning SnapshotContent, set from birth since bind-first guarantees the content exists at upload
// time).
func ReconstructManifestCheckpoint(
	ctx context.Context,
	c client.Client,
	checkpointName string,
	ownerRefs []metav1.OwnerReference,
	rawManifests []byte,
) error {
	var objects []json.RawMessage
	if err := json.Unmarshal(rawManifests, &objects); err != nil {
		return fmt.Errorf("manifests for %s are not a JSON array: %w", checkpointName, err)
	}

	existing := &storagev1alpha1.ManifestCheckpoint{}
	if err := c.Get(ctx, types.NamespacedName{Name: checkpointName}, existing); err == nil {
		// Idempotent: an already-Ready checkpoint's content and ownerRefs are left untouched (a repeat
		// upload must not re-write it).
		if ready, err := checkStoredManifests(ctx, c, existing, objects); ready || err != nil {
			return err
		}
	} else if !apierrors.IsNotFound(err) {
		return fmt.Errorf("get ManifestCheckpoint %s: %w", checkpointName, err)
	}
	if err := checkManifestsFitChunks(rawManifests); err != nil {
		return err
	}

	// Provenance note: unlike capture-path MCPs (which carry the source-request label pointing at the
	// originating MCR), a reconstructed MCP is traceable only through its ownerRef (the SnapshotContent) —
	// the reconstructed label marks HOW it came to be, not WHERE from, and the name is a sha256 derivation.
	cp := &storagev1alpha1.ManifestCheckpoint{
		ObjectMeta: metav1.ObjectMeta{
			Name:            checkpointName,
			OwnerReferences: ownerRefs,
			Labels: map[string]string{
				ReconstructedManifestCheckpointLabelKey: reconstructedManifestCheckpointLabelValue,
			},
		},
		Spec: storagev1alpha1.ManifestCheckpointSpec{},
	}
	if err := c.Create(ctx, cp); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("create ManifestCheckpoint %s: %w", checkpointName, err)
	}
	// Re-get to obtain the UID (needed for chunk owner references) and the live object.
	if err := c.Get(ctx, types.NamespacedName{Name: checkpointName}, cp); err != nil {
		return fmt.Errorf("get reconstructed ManifestCheckpoint %s: %w", checkpointName, err)
	}
	// A concurrent upload may have finished since the first read.
	if ready, err := checkStoredManifests(ctx, c, cp, objects); ready || err != nil {
		return err
	}

	infos, totalObjects, totalSize, err := writeReconstructedChunks(ctx, c, checkpointName, cp.UID, objects)
	if err != nil {
		return err
	}

	cp.Status.Chunks = infos
	cp.Status.TotalObjects = totalObjects
	cp.Status.TotalSizeBytes = totalSize
	meta.SetStatusCondition(&cp.Status.Conditions, metav1.Condition{
		Type:    storagev1alpha1.ManifestCheckpointConditionTypeReady,
		Status:  metav1.ConditionTrue,
		Reason:  storagev1alpha1.ManifestCheckpointConditionReasonCompleted,
		Message: fmt.Sprintf("Reconstructed from import with %d chunk(s), %d object(s)", len(infos), totalObjects),
	})
	if err := c.Status().Update(ctx, cp); err != nil {
		if apierrors.IsConflict(err) {
			// A concurrent upload published first: this one succeeds only if the manifests are the same.
			current := &storagev1alpha1.ManifestCheckpoint{}
			if getErr := c.Get(ctx, types.NamespacedName{Name: checkpointName}, current); getErr != nil {
				return fmt.Errorf("get ManifestCheckpoint %s: %w", checkpointName, getErr)
			}
			if ready, checkErr := checkStoredManifests(ctx, c, current, objects); ready || checkErr != nil {
				return checkErr
			}
		}
		return fmt.Errorf("update reconstructed ManifestCheckpoint %s status: %w", checkpointName, err)
	}
	return nil
}

// errOtherManifestsStored is returned for an upload of manifests other than the stored ones.
var errOtherManifestsStored = errors.New("other manifests are already uploaded")

// checkStoredManifests reports whether the checkpoint is already Ready, and fails with
// errOtherManifestsStored if a Ready one holds manifests other than objects.
func checkStoredManifests(ctx context.Context, reader client.Reader, checkpoint *storagev1alpha1.ManifestCheckpoint, objects []json.RawMessage) (bool, error) {
	if !meta.IsStatusConditionTrue(checkpoint.Status.Conditions, storagev1alpha1.ManifestCheckpointConditionTypeReady) {
		return false, nil
	}
	same, err := storedManifestsEqual(ctx, reader, checkpoint, objects)
	if err != nil {
		return true, err
	}
	if !same {
		return true, fmt.Errorf("%w: ManifestCheckpoint %s", errOtherManifestsStored, checkpoint.Name)
	}
	return true, nil
}

// storedManifestsEqual reports whether the checkpoint holds exactly these objects in this order. Whitespace
// does not matter: the writer compacts the JSON the same way.
func storedManifestsEqual(ctx context.Context, reader client.Reader, checkpoint *storagev1alpha1.ManifestCheckpoint, objects []json.RawMessage) (bool, error) {
	stored := make([]json.RawMessage, 0, len(objects))
	for _, info := range sortedChunks(checkpoint) {
		chunk := &storagev1alpha1.ManifestCheckpointContentChunk{}
		if err := reader.Get(ctx, types.NamespacedName{Name: info.Name}, chunk); err != nil {
			return false, fmt.Errorf("get ManifestCheckpoint chunk %s: %w", info.Name, err)
		}
		raws, err := decodeReconstructedChunkRaw(chunk.Spec.Data, info.Checksum, info.Name)
		if err != nil {
			return false, err
		}
		stored = append(stored, raws...)
	}
	if len(stored) != len(objects) {
		return false, nil
	}
	have, err := json.Marshal(stored)
	if err != nil {
		return false, fmt.Errorf("marshal the stored manifests of %s: %w", checkpoint.Name, err)
	}
	want, err := json.Marshal(objects)
	if err != nil {
		return false, fmt.Errorf("marshal the uploaded manifests for %s: %w", checkpoint.Name, err)
	}
	return bytes.Equal(have, want), nil
}

func sortedChunks(checkpoint *storagev1alpha1.ManifestCheckpoint) []storagev1alpha1.ChunkInfo {
	chunks := slices.Clone(checkpoint.Status.Chunks)
	sort.Slice(chunks, func(i, j int) bool { return chunks[i].Index < chunks[j].Index })
	return chunks
}

// writeReconstructedChunks splits objects into size-bounded canonical chunks
// (base64(gzip(json[]))), creates them owned by the checkpoint, and returns their ChunkInfo plus
// totals. An empty object list still yields a single empty chunk (matches capture semantics).
func writeReconstructedChunks(
	ctx context.Context,
	c client.Client,
	checkpointName string,
	checkpointUID types.UID,
	objects []json.RawMessage,
) ([]storagev1alpha1.ChunkInfo, int, int64, error) {
	groups := groupObjectsBySize(objects)
	if len(groups) == 0 {
		groups = [][]json.RawMessage{{}}
	}

	controllerTrue := true

	infos := make([]storagev1alpha1.ChunkInfo, 0, len(groups))
	totalObjects := 0
	totalSize := int64(0)
	for index, group := range groups {
		payload, err := json.Marshal(group)
		if err != nil {
			return nil, 0, 0, fmt.Errorf("marshal chunk %d for %s: %w", index, checkpointName, err)
		}
		gz, err := gzipBytes(payload)
		if err != nil {
			return nil, 0, 0, err
		}
		encoded := base64.StdEncoding.EncodeToString(gz)
		sum := sha256.Sum256(gz)
		checksum := hex.EncodeToString(sum[:])
		size := int64(len(gz))
		// Chunk name keyed by the reconstructed ManifestCheckpoint UID (unified scheme, see
		// api/names). Recorded in ChunkInfo.Name and read back from there.
		chunkName := names.ChunkName(checkpointUID, index)

		chunk := &storagev1alpha1.ManifestCheckpointContentChunk{
			ObjectMeta: metav1.ObjectMeta{
				Name: chunkName,
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: storagev1alpha1.SchemeGroupVersion.String(),
					Kind:       "ManifestCheckpoint",
					Name:       checkpointName,
					UID:        checkpointUID,
					Controller: &controllerTrue,
				}},
			},
			Spec: storagev1alpha1.ManifestCheckpointContentChunkSpec{
				CheckpointName: checkpointName,
				Index:          index,
				Data:           encoded,
				ObjectsCount:   len(group),
				Checksum:       checksum,
			},
		}
		if err := c.Create(ctx, chunk); err != nil {
			if !apierrors.IsAlreadyExists(err) {
				return nil, 0, 0, fmt.Errorf("create chunk %s: %w", chunkName, err)
			}
			// Left by an interrupted upload or written by a concurrent one. Chunks are written in order, so
			// of two different uploads only one gets past the first chunk they differ in.
			if checksum, size, err = verifyExistingChunk(ctx, c, chunkName, payload); err != nil {
				return nil, 0, 0, err
			}
		}
		infos = append(infos, storagev1alpha1.ChunkInfo{
			Name:         chunkName,
			Index:        index,
			ObjectsCount: len(group),
			SizeBytes:    size,
			Checksum:     checksum,
		})
		totalObjects += len(group)
		totalSize += size
	}
	return infos, totalObjects, totalSize, nil
}

// verifyExistingChunk fails with errOtherManifestsStored unless the stored chunk holds payload, and returns
// the checksum and the compressed size it is stored with: another gzip version may have written it.
func verifyExistingChunk(ctx context.Context, reader client.Reader, name string, payload []byte) (string, int64, error) {
	chunk := &storagev1alpha1.ManifestCheckpointContentChunk{}
	if err := reader.Get(ctx, types.NamespacedName{Name: name}, chunk); err != nil {
		return "", 0, fmt.Errorf("get existing chunk %s: %w", name, err)
	}
	raws, err := decodeReconstructedChunkRaw(chunk.Spec.Data, chunk.Spec.Checksum, name)
	if err != nil {
		return "", 0, err
	}
	stored, err := json.Marshal(raws)
	if err != nil {
		return "", 0, fmt.Errorf("marshal the stored chunk %s: %w", name, err)
	}
	if !bytes.Equal(stored, payload) {
		return "", 0, fmt.Errorf("%w: chunk %s", errOtherManifestsStored, name)
	}
	gz, err := base64.StdEncoding.DecodeString(chunk.Spec.Data)
	if err != nil {
		return "", 0, fmt.Errorf("decode the stored chunk %s: %w", name, err)
	}
	return chunk.Spec.Checksum, int64(len(gz)), nil
}

// groupObjectsBySize greedily packs objects so each group's gzipped JSON array stays under
// reconstructMaxChunkBytes. A single object exceeding the limit is placed in its own group.
func groupObjectsBySize(objects []json.RawMessage) [][]json.RawMessage {
	var groups [][]json.RawMessage
	current := make([]json.RawMessage, 0)
	for _, obj := range objects {
		candidate := append(append([]json.RawMessage{}, current...), obj)
		payload, err := json.Marshal(candidate)
		if err != nil {
			// Should not happen for valid RawMessage; fall back to its own group.
			if len(current) > 0 {
				groups = append(groups, current)
				current = make([]json.RawMessage, 0)
			}
			groups = append(groups, []json.RawMessage{obj})
			continue
		}
		gz, err := gzipBytes(payload)
		if err == nil && len(gz) > reconstructMaxChunkBytes && len(current) > 0 {
			groups = append(groups, current)
			current = []json.RawMessage{obj}
			continue
		}
		current = candidate
	}
	if len(current) > 0 {
		groups = append(groups, current)
	}
	return groups
}

// checkManifestsFitChunks fails with a TooLargeError if a chunk cannot hold some object of the JSON array. The
// objects are grouped as they are when written: an object that fits only next to others is accepted.
func checkManifestsFitChunks(manifests []byte) error {
	var objects []json.RawMessage
	if err := json.Unmarshal(manifests, &objects); err != nil {
		return fmt.Errorf("manifests are not a JSON array: %w", err)
	}
	// gzip adds a few bytes at most to what it cannot compress.
	if !slices.ContainsFunc(objects, func(raw json.RawMessage) bool { return len(raw) > manifestchunk.MaxPayloadBytes/2 }) {
		return nil
	}
	var tooLarge []manifestchunk.TooLargeObject
	for _, group := range groupObjectsBySize(objects) {
		if len(group) != 1 || len(group[0]) <= manifestchunk.MaxPayloadBytes/2 {
			continue
		}
		payload, err := json.Marshal(group)
		if err != nil {
			return fmt.Errorf("marshal an uploaded manifest: %w", err)
		}
		gz, err := gzipBytes(payload)
		if err != nil {
			return err
		}
		if len(gz) <= manifestchunk.MaxPayloadBytes {
			continue
		}
		var id metav1.PartialObjectMetadata
		if err := json.Unmarshal(group[0], &id); err != nil {
			return fmt.Errorf("read the identity of an uploaded manifest: %w", err)
		}
		tooLarge = append(tooLarge, manifestchunk.TooLargeObject{
			Kind: id.Kind, Namespace: id.Namespace, Name: id.Name, PayloadBytes: len(gz),
		})
	}
	if len(tooLarge) > 0 {
		return &manifestchunk.TooLargeError{Objects: tooLarge}
	}
	return nil
}

func gzipBytes(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	if _, err := gw.Write(data); err != nil {
		return nil, fmt.Errorf("gzip write: %w", err)
	}
	if err := gw.Close(); err != nil {
		return nil, fmt.Errorf("gzip close: %w", err)
	}
	return buf.Bytes(), nil
}

// CollectReconstructedManifestObjects decodes every object stored in a ManifestCheckpoint's chunks (the
// base64(gzip(json[])) payload written by writeReconstructedChunks). It is the read twin of that writer.
//
// reader must bypass the informer cache (APIReader): ManifestCheckpoint and its chunks are internal-only
// and not watched. It exists for callers outside the archive/restore HTTP path that need a checkpoint's
// raw objects — currently the VolumeSnapshot import binder, which recovers the single orphan PVC manifest
// a leaf carries so the published dataRef can target that PVC (matching the capture path); a dataRef that
// targeted the VolumeSnapshot handle instead would make the restore compiler emit a data-less PVC.
func CollectReconstructedManifestObjects(ctx context.Context, reader client.Reader, checkpoint *storagev1alpha1.ManifestCheckpoint) ([]unstructured.Unstructured, error) {
	out := make([]unstructured.Unstructured, 0, checkpoint.Status.TotalObjects)
	for _, info := range sortedChunks(checkpoint) {
		chunk := &storagev1alpha1.ManifestCheckpointContentChunk{}
		if err := reader.Get(ctx, types.NamespacedName{Name: info.Name}, chunk); err != nil {
			return nil, fmt.Errorf("get ManifestCheckpoint chunk %s: %w", info.Name, err)
		}
		objects, err := decodeReconstructedChunk(chunk.Spec.Data, info.Checksum, info.Name)
		if err != nil {
			return nil, err
		}
		out = append(out, objects...)
	}
	return out, nil
}

// ErrCorruptManifestChunk marks a chunk-content fault (bad base64/gzip/JSON or a checksum mismatch) as
// opposed to a transient chunk fetch failure. Callers use errors.Is to decide retry vs. terminal: the
// stored bytes are bad, so retrying the same chunk cannot succeed.
var ErrCorruptManifestChunk = errors.New("corrupt manifest checkpoint chunk")

// decodeReconstructedChunk inverts writeReconstructedChunks for a single chunk: base64 -> checksum verify
// -> gzip-decompress -> JSON array of objects. It deliberately handles only the canonical json[] shape
// produced on the import path (no legacy Key/Value handling), keeping it dependency-free of ArchiveService.
// All failures wrap ErrCorruptManifestChunk: they are content faults, not retryable fetch errors.
func decodeReconstructedChunk(encoded, expectedChecksum, chunkName string) ([]unstructured.Unstructured, error) {
	raws, err := decodeReconstructedChunkRaw(encoded, expectedChecksum, chunkName)
	if err != nil {
		return nil, err
	}
	objects := make([]unstructured.Unstructured, 0, len(raws))
	for i, raw := range raws {
		m := map[string]interface{}{}
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil, fmt.Errorf("%w: unmarshal object %d in chunk %s: %v", ErrCorruptManifestChunk, i, chunkName, err)
		}
		objects = append(objects, unstructured.Unstructured{Object: m})
	}
	return objects, nil
}

// decodeReconstructedChunkRaw is decodeReconstructedChunk that leaves the objects as raw JSON.
func decodeReconstructedChunkRaw(encoded, expectedChecksum, chunkName string) ([]json.RawMessage, error) {
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("%w: decode base64 chunk %s: %v", ErrCorruptManifestChunk, chunkName, err)
	}
	if expectedChecksum != "" {
		sum := sha256.Sum256(data)
		if got := hex.EncodeToString(sum[:]); got != expectedChecksum {
			return nil, fmt.Errorf("%w: checksum mismatch for chunk %s: have %s, want %s", ErrCorruptManifestChunk, chunkName, got, expectedChecksum)
		}
	}
	gr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("%w: gzip reader for chunk %s: %v", ErrCorruptManifestChunk, chunkName, err)
	}
	defer gr.Close()
	decompressed, err := io.ReadAll(gr)
	if err != nil {
		return nil, fmt.Errorf("%w: decompress chunk %s: %v", ErrCorruptManifestChunk, chunkName, err)
	}
	var raws []json.RawMessage
	if err := json.Unmarshal(decompressed, &raws); err != nil {
		return nil, fmt.Errorf("%w: unmarshal chunk %s as JSON array: %v", ErrCorruptManifestChunk, chunkName, err)
	}
	return raws, nil
}
