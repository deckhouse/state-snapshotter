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
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	storagev1alpha1 "github.com/deckhouse/state-snapshotter/api/storage/v1alpha1"
	ssv1alpha1 "github.com/deckhouse/state-snapshotter/api/v1alpha1"
	"github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/pkg/snapshot"
)

const (
	capturedMCPName   = "mcp-captured"
	capturedChunkName = "mcp-captured-0"
	capturedClass     = "sc-captured"
)

// capturedPVCManifest is the source PVC as the snapshot saved it: a Block volume, unlike projSourcePVC.
func capturedPVCManifest(uid string) map[string]interface{} {
	return map[string]interface{}{
		"apiVersion": "v1", "kind": "PersistentVolumeClaim",
		"metadata": map[string]interface{}{"name": projTestPVCName, "namespace": projTestNS, "uid": uid},
		"spec":     map[string]interface{}{"volumeMode": "Block", "storageClassName": capturedClass},
	}
}

// capturedCheckpoint is a Ready checkpoint and its only chunk, encoded as the capture controller does it.
func capturedCheckpoint(t *testing.T, manifests ...map[string]interface{}) (*ssv1alpha1.ManifestCheckpoint, *ssv1alpha1.ManifestCheckpointContentChunk) {
	t.Helper()
	payload, err := json.Marshal(manifests)
	if err != nil {
		t.Fatal(err)
	}
	var compressed bytes.Buffer
	gz := gzip.NewWriter(&compressed)
	if _, err := gz.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	mcp := manifestCheckpointWithReady(capturedMCPName, metav1.ConditionTrue, "Completed", "")
	mcp.Status.Chunks = []ssv1alpha1.ChunkInfo{{Name: capturedChunkName}}
	return mcp, &ssv1alpha1.ManifestCheckpointContentChunk{
		ObjectMeta: metav1.ObjectMeta{Name: capturedChunkName},
		Spec:       ssv1alpha1.ManifestCheckpointContentChunkSpec{CheckpointName: capturedMCPName, Data: base64.StdEncoding.EncodeToString(compressed.Bytes())},
	}
}

func contentWithCheckpoint() *storagev1alpha1.SnapshotContent {
	content := projContentTyped()
	content.Status.ManifestCheckpointName = capturedMCPName
	return content
}

func capturedMetadataFixture(t *testing.T, objs ...client.Object) (*SnapshotContentController, client.Client) {
	t.Helper()
	scheme := projScheme(t)
	if err := ssv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	scheme.AddKnownTypeWithName(dataImportListGVK, &unstructured.UnstructuredList{})
	cl := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&storagev1alpha1.SnapshotContent{}).
		WithObjects(objs...).Build()
	return &SnapshotContentController{Client: cl, APIReader: cl, GVKRegistry: snapshot.NewGVKRegistry()}, cl
}

func recreatedPVC() *corev1.PersistentVolumeClaim {
	pvc := projSourcePVC()
	pvc.UID = types.UID("recreated-uid")
	return pvc
}

func vcrCaptureOwner() *unstructured.Unstructured {
	owner := &unstructured.Unstructured{}
	owner.SetNamespace(projTestNS)
	owner.SetName("disk-snapshot")
	owner.SetKind("DemoVirtualDiskSnapshot")
	_ = unstructured.SetNestedField(owner.Object, projTestVCRName, "status", "captureState", "domainSpecificController", "volumeCaptureRequestName")
	return owner
}

func TestDataLegProjection_TakesVolumeMetadataFromTheCapturedPVC(t *testing.T) {
	defaults := capturedPVCManifest(projTestPVCUID)
	defaults["spec"] = map[string]interface{}{"storageClassName": capturedClass}
	domainObject := map[string]interface{}{
		"apiVersion": "demo.deckhouse.io/v1", "kind": "DemoVirtualDisk",
		"metadata": map[string]interface{}{"name": projTestPVCName, "namespace": projTestNS},
	}

	tests := []struct {
		name                string
		live                *corev1.PersistentVolumeClaim
		manifests           []map[string]interface{}
		wantMode, wantClass string
	}{
		{
			name: "source PVC deleted", manifests: []map[string]interface{}{domainObject, capturedPVCManifest(projTestPVCUID)},
			wantMode: "Block", wantClass: capturedClass,
		},
		{
			name: "source PVC recreated under the same name", live: recreatedPVC(), manifests: []map[string]interface{}{capturedPVCManifest(projTestPVCUID)},
			wantMode: "Block", wantClass: capturedClass,
		},
		{
			name: "captured PVC without volumeMode", manifests: []map[string]interface{}{defaults},
			wantMode: "Filesystem", wantClass: capturedClass,
		},
		{
			name: "live source PVC", live: projSourcePVC(), manifests: []map[string]interface{}{capturedPVCManifest(projTestPVCUID)},
			wantMode: "Filesystem", wantClass: "sc-a",
		},
		{
			name: "checkpoint holds the PVC of another volume", manifests: []map[string]interface{}{capturedPVCManifest("another-uid")},
		},
		{
			name: "checkpoint holds only the domain object", manifests: []map[string]interface{}{domainObject},
		},
	}
	for route, owner := range map[string]*unstructured.Unstructured{"VolumeSnapshot": projBoundVSCOwner(false), "VolumeCaptureRequest": vcrCaptureOwner()} {
		for _, tt := range tests {
			t.Run(route+"/"+tt.name, func(t *testing.T) {
				mcp, chunk := capturedCheckpoint(t, tt.manifests...)
				objs := []client.Object{contentWithCheckpoint(), projVSCWithRestoreSize(), projReadyVCR(), mcp, chunk}
				if tt.live != nil {
					objs = append(objs, tt.live.DeepCopy())
				}
				r, cl := capturedMetadataFixture(t, objs...)
				projectUntilSettled(t, r, owner)
				got := projContentData(t, cl)
				if got.VolumeMode != tt.wantMode || got.StorageClassName != tt.wantClass || got.FsType != "" || got.Size != "500Mi" {
					t.Errorf("published %+v, want volumeMode %q, storageClassName %q, no fsType and the size", got, tt.wantMode, tt.wantClass)
				}
			})
		}
	}
}

// projectUntilSettled repeats the projection as the controller does while the data leg is pending.
func projectUntilSettled(t *testing.T, r *SnapshotContentController, owner *unstructured.Unstructured) {
	t.Helper()
	for range 5 {
		requeue, reason, message, _, err := r.reconcileDataLegProjection(context.Background(), projContentObj(), owner, projTestNS, true)
		if err != nil || reason != "" {
			t.Fatalf("reconcileDataLegProjection: reason %q (%s), error %v", reason, message, err)
		}
		if !requeue {
			return
		}
	}
	t.Fatal("the data leg stays pending")
}

// The binding is published at once, so that a teardown finds the artifact, but the leg stays pending until the
// captured manifest was read. The request may be reaped in between: its binding is already durable.
func TestDataLegProjection_WaitsForTheCapturedPVC(t *testing.T) {
	ctx := context.Background()
	ready, chunk := capturedCheckpoint(t, capturedPVCManifest(projTestPVCUID))
	pending := manifestCheckpointWithReady(capturedMCPName, metav1.ConditionFalse, "Capturing", "")
	owner := vcrCaptureOwner()

	for name, objs := range map[string][]client.Object{
		"checkpoint name not published": {projContentTyped()},
		"checkpoint not created":        {contentWithCheckpoint()},
		"checkpoint not Ready":          {contentWithCheckpoint(), pending},
		"chunk missing":                 {contentWithCheckpoint(), ready.DeepCopy()},
	} {
		t.Run(name, func(t *testing.T) {
			r, cl := capturedMetadataFixture(t, append(objs, projVSCWithRestoreSize(), projReadyVCR())...)
			for pass := range 3 {
				requeue, reason, _, _, err := r.reconcileDataLegProjection(ctx, projContentObj(), owner, projTestNS, true)
				if err != nil || reason != "" || !requeue {
					t.Fatalf("pass %d: requeue %v, reason %q, error %v; want the leg pending", pass, requeue, reason, err)
				}
				if got := projContentData(t, cl); got.ArtifactRef.Name != projTestVSCName || got.VolumeMode != "" {
					t.Fatalf("pass %d: published %+v, want the artifact without volumeMode", pass, got)
				}
				if pass == 0 {
					if err := cl.Delete(ctx, projReadyVCR()); err != nil {
						t.Fatal(err)
					}
				}
			}

			content := &storagev1alpha1.SnapshotContent{}
			if err := cl.Get(ctx, client.ObjectKey{Name: projTestContent}, content); err != nil {
				t.Fatal(err)
			}
			content.Status.ManifestCheckpointName = capturedMCPName
			if err := cl.Status().Update(ctx, content); err != nil {
				t.Fatal(err)
			}
			_ = cl.Delete(ctx, pending.DeepCopy())
			for _, obj := range []client.Object{ready.DeepCopy(), chunk.DeepCopy()} {
				if err := cl.Create(ctx, obj); client.IgnoreAlreadyExists(err) != nil {
					t.Fatal(err)
				}
			}
			projectUntilSettled(t, r, owner)
			if got := projContentData(t, cl); got.VolumeMode != "Block" || got.StorageClassName != capturedClass || got.Size != "500Mi" {
				t.Errorf("published %+v after the checkpoint became readable", got)
			}
		})
	}

	t.Run("a damaged checkpoint is a failure", func(t *testing.T) {
		damaged := chunk.DeepCopy()
		damaged.Spec.Data = "not base64"
		r, cl := capturedMetadataFixture(t, contentWithCheckpoint(), projVSCWithRestoreSize(), projReadyVCR(), ready.DeepCopy(), damaged)
		var reason, message string
		for range 2 {
			var err error
			if _, reason, message, _, err = r.reconcileDataLegProjection(ctx, projContentObj(), owner, projTestNS, true); err != nil {
				t.Fatal(err)
			}
		}
		if reason != snapshot.ReasonManifestCheckpointFailed || !strings.Contains(message, capturedMCPName) {
			t.Errorf("reason %q, message %q", reason, message)
		}
		if got := projContentData(t, cl); got.ArtifactRef.Name != projTestVSCName {
			t.Errorf("published %+v, the artifact has to stay known", got)
		}
	})

	t.Run("a Ready content is left alone", func(t *testing.T) {
		content := contentWithCheckpoint()
		content.Status.Data = publishedDataBinding("vsc-1-uid", "500Mi")
		content.Status.Data.VolumeMode, content.Status.Data.StorageClassName = "", ""
		content.Status.Conditions = []metav1.Condition{{Type: snapshot.ConditionReady, Status: metav1.ConditionTrue}}
		r, _ := capturedMetadataFixture(t, content)
		if requeue, reason, _, _, err := r.reconcileDataLegProjection(ctx, projContentObj(), owner, projTestNS, true); err != nil || reason != "" || requeue {
			t.Errorf("requeue %v, reason %q, error %v; want nothing to do", requeue, reason, err)
		}
	})
}

// The cache may lag behind what the projection has just written; the metadata must not take the size back.
func TestCompleteVolumeMetadata_KeepsWhatTheCacheHasNotSeen(t *testing.T) {
	ctx := context.Background()
	ready, chunk := capturedCheckpoint(t, capturedPVCManifest(projTestPVCUID))
	content := contentWithCheckpoint()
	content.Status.Data = publishedDataBinding("vsc-1-uid", "500Mi")
	content.Status.Data.VolumeMode, content.Status.Data.StorageClassName = "", ""

	for name, tc := range map[string]struct {
		live func(*storagev1alpha1.SnapshotDataBinding)
		mode string
	}{
		"same binding":     {live: func(*storagev1alpha1.SnapshotDataBinding) {}, mode: "Block"},
		"another artifact": {live: func(d *storagev1alpha1.SnapshotDataBinding) { d.ArtifactRef.Name = "vsc-other" }},
	} {
		t.Run(name, func(t *testing.T) {
			live := content.DeepCopy()
			tc.live(live.Status.Data)
			r, cl := capturedMetadataFixture(t, live, ready.DeepCopy(), chunk.DeepCopy())
			// The first read of the content is stale, the cache catches up right after it.
			stale := true
			r.Client = interceptor.NewClient(cl.(client.WithWatch), interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if err := c.Get(ctx, key, obj, opts...); err != nil {
						return err
					}
					if got, ok := obj.(*storagev1alpha1.SnapshotContent); ok && stale {
						stale = false
						got.Status.Data = content.Status.Data.DeepCopy()
						got.Status.Data.Size = ""
					}
					return nil
				},
			})
			incomplete, message, err := r.completeVolumeMetadataFromCapturedPVC(ctx, projTestContent)
			if err != nil || message != "" || !incomplete {
				t.Fatalf("incomplete %v, message %q, error %v", incomplete, message, err)
			}
			if got := projContentData(t, cl); got.Size != "500Mi" || got.VolumeMode != tc.mode {
				t.Errorf("published %+v, want size 500Mi and volumeMode %q", got, tc.mode)
			}
		})
	}
}

// An imported volume is described by its DataImport, and the uploaded manifest is no substitute for it.
func TestDataLegProjection_ImportIgnoresTheUploadedPVC(t *testing.T) {
	mcp, chunk := capturedCheckpoint(t, capturedPVCManifest(projTestPVCUID))
	r, cl := capturedMetadataFixture(t, contentWithCheckpoint(), projVSCWithRestoreSize(), mcp, chunk)
	if _, _, _, _, err := r.reconcileDataLegProjection(context.Background(), projContentObj(), projBoundVSCOwner(true), projTestNS, true); err != nil {
		t.Fatal(err)
	}
	if got := projContentData(t, cl); got.VolumeMode != "" || got.StorageClassName != "" {
		t.Errorf("published volumeMode %q and storageClassName %q without a DataImport", got.VolumeMode, got.StorageClassName)
	}
}
