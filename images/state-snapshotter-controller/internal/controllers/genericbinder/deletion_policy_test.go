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

package genericbinder

import (
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	storagev1alpha1 "github.com/deckhouse/state-snapshotter/api/storage/v1alpha1"
	"github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/internal/controllers/snaphelpers"
	deckhousev1alpha1 "github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/internal/deckhouseio/v1alpha1"
	"github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/pkg/config"
)

var _ = DescribeTable("the binder uses the retention saved before the root content was created",
	func(ctx SpecContext, mode storagev1alpha1.SnapshotMode, initialTTL, currentTTL time.Duration, wantPolicy string) {
		scheme := runtime.NewScheme()
		Expect(storagev1alpha1.AddToScheme(scheme)).To(Succeed())
		Expect(deckhousev1alpha1.AddToScheme(scheme)).To(Succeed())
		root := &storagev1alpha1.Snapshot{
			Name: "root", Namespace: "test", UID: "root-uid",
			Spec: storagev1alpha1.SnapshotSpec{Mode: mode},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(root).WithObjects(root).Build()
		gvk := storagev1alpha1.SchemeGroupVersion.WithKind(storagev1alpha1.SnapshotKind)
		cfg := &config.Options{SnapshotTTLAfterDelete: initialTTL}
		_, result, err := snaphelpers.EnsureRootObjectKeeperWithTTL(ctx, c, c, cfg, root, gvk)
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(BeZero())

		cfg.SnapshotTTLAfterDelete = currentTTL
		binder, err := NewGenericSnapshotBinderController(c, c, scheme, cfg, []schema.GroupVersionKind{gvk})
		Expect(err).NotTo(HaveOccurred())
		key := client.ObjectKeyFromObject(root)
		_, err = binder.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(c.Get(ctx, key, root)).To(Succeed())
		Expect(root.Status.BoundSnapshotContentName).NotTo(BeEmpty())
		content := new(storagev1alpha1.SnapshotContent)
		Expect(c.Get(ctx, client.ObjectKey{Name: root.Status.BoundSnapshotContentName}, content)).To(Succeed())
		Expect(content.Spec.DeletionPolicy).To(Equal(wantPolicy))
	},
	Entry("Capture keeps zero TTL after retention is enabled",
		storagev1alpha1.SnapshotModeCapture, time.Duration(0), time.Hour, storagev1alpha1.SnapshotContentDeletionPolicyDelete),
	Entry("Capture keeps a positive TTL after retention is disabled",
		storagev1alpha1.SnapshotModeCapture, time.Hour, time.Duration(0), storagev1alpha1.SnapshotContentDeletionPolicyRetain),
	Entry("Import keeps zero TTL after retention is enabled",
		storagev1alpha1.SnapshotModeImport, time.Duration(0), time.Hour, storagev1alpha1.SnapshotContentDeletionPolicyDelete),
	Entry("Import keeps a positive TTL after retention is disabled",
		storagev1alpha1.SnapshotModeImport, time.Hour, time.Duration(0), storagev1alpha1.SnapshotContentDeletionPolicyRetain),
)

// Older imports used Delete even when their ObjectKeeper had a positive TTL.
var _ = It("preserves the policy of an already bound import", func(ctx SpecContext) {
	scheme := runtime.NewScheme()
	Expect(storagev1alpha1.AddToScheme(scheme)).To(Succeed())
	Expect(deckhousev1alpha1.AddToScheme(scheme)).To(Succeed())
	root := &storagev1alpha1.Snapshot{
		Name: "import", Namespace: "test", UID: "import-uid",
		Spec:   storagev1alpha1.SnapshotSpec{Mode: storagev1alpha1.SnapshotModeImport},
		Status: storagev1alpha1.SnapshotStatus{BoundSnapshotContentName: "old-content"},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(root).WithObjects(root).Build()
	gvk := storagev1alpha1.SchemeGroupVersion.WithKind(storagev1alpha1.SnapshotKind)
	cfg := &config.Options{SnapshotTTLAfterDelete: time.Hour}
	keeper, result, err := snaphelpers.EnsureRootObjectKeeperWithTTL(ctx, c, c, cfg, root, gvk)
	Expect(err).NotTo(HaveOccurred())
	Expect(result).To(BeZero())
	content := &storagev1alpha1.SnapshotContent{
		Name:            root.Status.BoundSnapshotContentName,
		OwnerReferences: []metav1.OwnerReference{snaphelpers.RootObjectKeeperOwnerReference(keeper)},
		Spec:            snaphelpers.NewSnapshotContentSpec(storagev1alpha1.SnapshotContentDeletionPolicyDelete, snaphelpers.SnapshotSubjectRefFromSnapshot(root)),
	}
	Expect(c.Create(ctx, content)).To(Succeed())
	binder, err := NewGenericSnapshotBinderController(c, c, scheme, cfg, []schema.GroupVersionKind{gvk})
	Expect(err).NotTo(HaveOccurred())
	_, err = binder.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(root)})
	Expect(err).NotTo(HaveOccurred())
	got := new(storagev1alpha1.SnapshotContent)
	Expect(c.Get(ctx, client.ObjectKeyFromObject(content), got)).To(Succeed())
	Expect(got.Spec.DeletionPolicy).To(Equal(storagev1alpha1.SnapshotContentDeletionPolicyDelete))
	Expect(got.ResourceVersion).To(Equal(content.ResourceVersion))
})

// Every child content copies the policy of its parent's content, so one choice on the root reaches the
// whole tree, orphan-PVC VolumeSnapshot nodes and domain children alike.
func TestChildContentDeletionPolicy(t *testing.T) {
	parent := func(policy string) *storagev1alpha1.SnapshotContent {
		return &storagev1alpha1.SnapshotContent{Spec: storagev1alpha1.SnapshotContentSpec{DeletionPolicy: policy}}
	}
	tests := []struct {
		name   string
		parent *storagev1alpha1.SnapshotContent
		want   string
	}{
		{name: "parent Delete", parent: parent(storagev1alpha1.SnapshotContentDeletionPolicyDelete), want: storagev1alpha1.SnapshotContentDeletionPolicyDelete},
		{name: "parent Retain", parent: parent(storagev1alpha1.SnapshotContentDeletionPolicyRetain), want: storagev1alpha1.SnapshotContentDeletionPolicyRetain},
		{name: "parent without the field", parent: parent(""), want: storagev1alpha1.SnapshotContentDeletionPolicyRetain},
		{name: "no parent content", parent: nil, want: storagev1alpha1.SnapshotContentDeletionPolicyRetain},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := snaphelpers.ChildContentDeletionPolicy(tt.parent); got != tt.want {
				t.Fatalf("snaphelpers.ChildContentDeletionPolicy() = %q, want %q", got, tt.want)
			}
		})
	}
}

var _ = DescribeTable("an imported domain child inherits its parent's policy",
	func(ctx SpecContext, policy string) {
		scheme := runtime.NewScheme()
		Expect(storagev1alpha1.AddToScheme(scheme)).To(Succeed())
		parentContent := &storagev1alpha1.SnapshotContent{
			Name: "parent-content", UID: "parent-content-uid",
			Spec: storagev1alpha1.SnapshotContentSpec{DeletionPolicy: policy},
		}
		parent := &storagev1alpha1.Snapshot{
			Name: "parent", Namespace: "test", UID: "parent-uid",
			Status: storagev1alpha1.SnapshotStatus{BoundSnapshotContentName: parentContent.Name},
		}
		child := domainSnapshotStatusStub()
		child.SetName("child")
		child.SetNamespace(parent.Namespace)
		child.SetUID("child-uid")
		child.SetOwnerReferences([]metav1.OwnerReference{{
			APIVersion: storagev1alpha1.SchemeGroupVersion.String(),
			Kind:       storagev1alpha1.SnapshotKind,
			Name:       parent.Name,
			UID:        parent.UID,
		}})
		Expect(unstructured.SetNestedField(child.Object, string(storagev1alpha1.SnapshotModeImport), "spec", "mode")).To(Succeed())
		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(child).WithObjects(parent, parentContent, child).Build()
		binder, err := NewGenericSnapshotBinderController(c, c, scheme, new(config.Options), []schema.GroupVersionKind{domainSnapshotGVK})
		Expect(err).NotTo(HaveOccurred())
		req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(child)}
		_, err = binder.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(c.Get(ctx, req.NamespacedName, child)).To(Succeed())
		name, _, err := unstructured.NestedString(child.Object, "status", "boundSnapshotContentName")
		Expect(err).NotTo(HaveOccurred())
		Expect(name).NotTo(BeEmpty())
		content := new(storagev1alpha1.SnapshotContent)
		Expect(c.Get(ctx, client.ObjectKey{Name: name}, content)).To(Succeed())
		Expect(content.Spec.DeletionPolicy).To(Equal(policy))
		owner := metav1.GetControllerOf(content)
		Expect(owner).NotTo(BeNil())
		Expect(owner.UID).To(Equal(parentContent.UID))
		Expect(owner.Name).To(Equal(parentContent.Name))
	},
	Entry("Delete", storagev1alpha1.SnapshotContentDeletionPolicyDelete),
	Entry("Retain", storagev1alpha1.SnapshotContentDeletionPolicyRetain),
)

var _ = DescribeTable("old Snapshots without keepers use the current zero retention",
	func(ctx SpecContext, mode storagev1alpha1.SnapshotMode) {
		scheme := runtime.NewScheme()
		Expect(storagev1alpha1.AddToScheme(scheme)).To(Succeed())
		Expect(deckhousev1alpha1.AddToScheme(scheme)).To(Succeed())
		root := &storagev1alpha1.Snapshot{
			Name: "old", Namespace: "test", UID: "old-snapshot",
			Finalizers: []string{"example.org/legacy"},
			Spec:       storagev1alpha1.SnapshotSpec{Mode: mode},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(root).WithObjects(root).Build()
		gvk := storagev1alpha1.SchemeGroupVersion.WithKind(storagev1alpha1.SnapshotKind)
		binder, err := NewGenericSnapshotBinderController(c, c, scheme, new(config.Options), []schema.GroupVersionKind{gvk})
		Expect(err).NotTo(HaveOccurred())
		_, err = binder.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(root)})
		Expect(err).NotTo(HaveOccurred())
		keeper := new(deckhousev1alpha1.ObjectKeeper)
		Expect(c.Get(ctx, client.ObjectKey{Name: snaphelpers.RootObjectKeeperName(root.UID)}, keeper)).To(Succeed())
		Expect(keeper.Spec.Mode).To(Equal(snaphelpers.ObjectKeeperModeFollowObject))
		Expect(keeper.Spec.TTL).To(BeNil())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(root), root)).To(Succeed())
		content := new(storagev1alpha1.SnapshotContent)
		Expect(c.Get(ctx, client.ObjectKey{Name: root.Status.BoundSnapshotContentName}, content)).To(Succeed())
		Expect(content.Spec.DeletionPolicy).To(Equal(storagev1alpha1.SnapshotContentDeletionPolicyDelete))
	},
	Entry("Capture", storagev1alpha1.SnapshotModeCapture),
	Entry("Import", storagev1alpha1.SnapshotModeImport),
)
