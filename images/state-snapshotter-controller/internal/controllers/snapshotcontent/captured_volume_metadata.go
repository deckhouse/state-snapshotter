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

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	storagev1alpha1 "github.com/deckhouse/state-snapshotter/api/storage/v1alpha1"
	ssv1alpha1 "github.com/deckhouse/state-snapshotter/api/v1alpha1"
	"github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/internal/usecase"
	"github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/pkg/snapshot"
)

// completeVolumeMetadataFromCapturedPVC fills volumeMode and storageClassName of a published binding that lacks
// them, because the source PVC was gone by then or its name belonged to another volume, from the PVC manifest
// saved in the node's own checkpoint. It is for capture legs only: an imported volume is described by its
// DataImport.
//
// It works on the published binding and not on the way to publish it. The manifests and the data are captured
// independently, so the checkpoint may not be readable yet, and a binding held back until then would be lost
// with its VolumeCaptureRequest and unknown to the teardown of the content.
//
// incomplete keeps the data leg pending, so the content does not become Ready with the fields empty. A content
// that is Ready is left alone. termMessage reports a checkpoint that is damaged: no later pass can read it, and
// neither can a restore.
//
// fsType stays empty: it is a property of the PersistentVolume, which is not captured.
func (r *SnapshotContentController) completeVolumeMetadataFromCapturedPVC(ctx context.Context, contentName string) (incomplete bool, termMessage string, err error) {
	content := &storagev1alpha1.SnapshotContent{}
	if err := r.Get(ctx, client.ObjectKey{Name: contentName}, content); err != nil {
		return false, "", err
	}
	// The enricher sets volumeMode on every PVC it reads, so an empty one means that it read none.
	data := content.Status.Data
	if data == nil || data.VolumeMode != "" || data.SourceRef.Kind != "PersistentVolumeClaim" || data.SourceRef.Name == "" ||
		meta.IsStatusConditionTrue(content.Status.Conditions, snapshot.ConditionReady) {
		return false, "", nil
	}

	objects, readable, err := r.capturedManifests(ctx, content.Status.ManifestCheckpointName)
	if stderrors.Is(err, usecase.ErrCorruptManifestChunk) {
		return false, fmt.Sprintf("ManifestCheckpoint %s is damaged: %v", content.Status.ManifestCheckpointName, err), nil
	}
	if err != nil {
		return false, "", err
	}
	if !readable {
		return true, "", nil
	}
	spec, err := capturedPVCSpec(objects, data.SourceRef)
	if err != nil {
		return false, "", err
	}
	if spec == nil {
		logf.FromContext(ctx).Info("the source PVC is gone and the checkpoint does not hold its manifest; volumeMode and storageClassName stay empty",
			"content", contentName, "manifestCheckpoint", content.Status.ManifestCheckpointName,
			"pvc", data.SourceRef.Namespace+"/"+data.SourceRef.Name)
		return false, "", nil
	}

	// The aggregation of this pass has read the content without the fields.
	return true, "", r.publishVolumeMetadata(ctx, contentName, data, spec)
}

// publishVolumeMetadata writes volumeMode and storageClassName of spec, and nothing else, into the published
// binding. The content is read past the cache: the projection may have written the size or a uid a moment ago. If
// the binding is no longer the one the fields were looked up for, the next pass starts over.
func (r *SnapshotContentController) publishVolumeMetadata(ctx context.Context, contentName string, expected *storagev1alpha1.SnapshotDataBinding, spec *corev1.PersistentVolumeClaimSpec) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		content := &storagev1alpha1.SnapshotContent{}
		if err := r.APIReader.Get(ctx, client.ObjectKey{Name: contentName}, content); err != nil {
			return err
		}
		data := content.Status.Data
		if data == nil || data.VolumeMode != "" || data.SourceRef != expected.SourceRef ||
			data.ArtifactRef.Kind != expected.ArtifactRef.Kind || data.ArtifactRef.Name != expected.ArtifactRef.Name {
			return nil
		}
		base := content.DeepCopy()
		data.VolumeMode = string(corev1.PersistentVolumeFilesystem)
		if spec.VolumeMode != nil && *spec.VolumeMode != "" {
			data.VolumeMode = string(*spec.VolumeMode)
		}
		if data.StorageClassName == "" && spec.StorageClassName != nil {
			data.StorageClassName = *spec.StorageClassName
		}
		return r.Status().Patch(ctx, content, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
	})
}

// capturedManifests reads the manifests of a checkpoint. One that is not published, not Ready, or misses a chunk
// is not readable: the manifest leg of the same content reports what is wrong with it.
func (r *SnapshotContentController) capturedManifests(ctx context.Context, checkpointName string) (objects []unstructured.Unstructured, readable bool, err error) {
	if checkpointName == "" {
		return nil, false, nil
	}
	checkpoint := &ssv1alpha1.ManifestCheckpoint{}
	if err := r.Get(ctx, client.ObjectKey{Name: checkpointName}, checkpoint); err != nil {
		return nil, false, client.IgnoreNotFound(err)
	}
	if !meta.IsStatusConditionTrue(checkpoint.Status.Conditions, ssv1alpha1.ManifestCheckpointConditionTypeReady) {
		return nil, false, nil
	}
	objects, err = usecase.CollectReconstructedManifestObjects(ctx, r.APIReader, checkpoint)
	if err != nil {
		return nil, false, client.IgnoreNotFound(err)
	}
	return objects, true, nil
}

// capturedPVCSpec finds the manifest of the PVC ref points at, or returns nil. A manifest with another uid
// describes another volume that had the same name.
func capturedPVCSpec(objects []unstructured.Unstructured, ref storagev1alpha1.SnapshotSubjectRef) (*corev1.PersistentVolumeClaimSpec, error) {
	for i := range objects {
		obj := &objects[i]
		if obj.GetAPIVersion() != corev1.SchemeGroupVersion.String() || obj.GetKind() != "PersistentVolumeClaim" ||
			obj.GetName() != ref.Name || obj.GetNamespace() != ref.Namespace {
			continue
		}
		if ref.UID != "" && obj.GetUID() != ref.UID {
			continue
		}
		pvc := &corev1.PersistentVolumeClaim{}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, pvc); err != nil {
			return nil, fmt.Errorf("decode the captured manifest of PVC %s/%s: %w", ref.Namespace, ref.Name, err)
		}
		return &pvc.Spec, nil
	}
	return nil, nil
}
