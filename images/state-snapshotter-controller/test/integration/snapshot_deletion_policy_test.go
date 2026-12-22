//go:build integration
// +build integration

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

package integration

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	storagev1alpha1 "github.com/deckhouse/state-snapshotter/api/storage/v1alpha1"
	"github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/internal/controllers"
	deckhousev1alpha1 "github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/internal/deckhouseio/v1alpha1"
	"github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/pkg/snapshot"
	"github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/pkg/unifiedbootstrap"
)

func deleteSnapshotTestObject(ctx SpecContext, obj client.Object) error {
	return client.IgnoreNotFound(k8sClient.Delete(ctx, obj))
}

// deletionPolicyNamespace creates a namespace holding one ConfigMap, so a capture of it has something to
// store, and removes it after the spec.
func deletionPolicyNamespace(ctx context.Context, prefix string) string {
	GinkgoHelper()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: prefix}}
	Expect(k8sClient.Create(ctx, ns)).To(Succeed())
	DeferCleanup(deleteSnapshotTestObject, ns)
	Expect(k8sClient.Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "payload", Namespace: ns.Name},
		Data:       map[string]string{"k": "v"},
	})).To(Succeed())
	return ns.Name
}

// legacyCapture sends the removed field the way older clients still do.
func legacyCapture(ns string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": storagev1alpha1.SchemeGroupVersion.String(),
		"kind":       storagev1alpha1.SnapshotKind,
		"metadata":   map[string]any{"name": "snap", "namespace": ns},
		"spec":       map[string]any{"mode": "Capture", "deletionPolicy": "Delete"},
	}}
}

// waitDeletionPolicyRootReady waits for the root to reach Ready=True and returns its bound content.
func waitDeletionPolicyRootReady(ctx context.Context, key types.NamespacedName) *storagev1alpha1.SnapshotContent {
	GinkgoHelper()
	content := &storagev1alpha1.SnapshotContent{}
	Eventually(func(g Gomega) {
		fresh := &storagev1alpha1.Snapshot{}
		g.Expect(k8sClient.Get(ctx, key, fresh)).To(Succeed())
		g.Expect(fresh.Status.BoundSnapshotContentName).NotTo(BeEmpty())
		ready := meta.FindStatusCondition(fresh.Status.Conditions, snapshot.ConditionReady)
		g.Expect(ready).NotTo(BeNil())
		g.Expect(ready.Status).To(Equal(metav1.ConditionTrue))
		g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: fresh.Status.BoundSnapshotContentName}, content)).To(Succeed())
	}).WithTimeout(90 * time.Second).WithPolling(300 * time.Millisecond).Should(Succeed())
	return content
}

var _ = Describe("Integration: Snapshot retention", func() {
	It("rejects the removed field under strict validation", func(ctx SpecContext) {
		ns := deletionPolicyNamespace(ctx, "ss-snap-strict-")
		snap := legacyCapture(ns)
		err := k8sClient.Create(ctx, snap, client.FieldValidation(metav1.FieldValidationStrict))
		Expect(apierrors.IsBadRequest(err)).To(BeTrue(), "expected strict field validation to fail, got %v", err)
		Expect(err).To(MatchError(ContainSubstring("spec.deletionPolicy")))
	})

	deleteAndCheckRetention := func(ctx SpecContext, snap client.Object, content *storagev1alpha1.SnapshotContent) {
		GinkgoHelper()
		DeferCleanup(deleteSnapshotTestObject, content)
		Expect(content.Spec.DeletionPolicy).To(Equal(storagev1alpha1.SnapshotContentDeletionPolicyRetain))
		key := client.ObjectKeyFromObject(snap)
		okName := snapshot.GenerateObjectKeeperName(snap.GetUID())

		Expect(k8sClient.Delete(ctx, snap)).To(Succeed())
		Eventually(func(g Gomega) {
			g.Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, new(storagev1alpha1.Snapshot)))).To(BeTrue())
		}).WithTimeout(60 * time.Second).WithPolling(200 * time.Millisecond).Should(Succeed())

		ok := new(deckhousev1alpha1.ObjectKeeper)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: okName}, ok)).To(Succeed())
		Expect(ok.Spec.Mode).To(Equal(controllers.ObjectKeeperModeFollowObjectWithTTL))
		Expect(ok.Spec.TTL).NotTo(BeNil())
		Expect(ok.Spec.TTL.Duration).To(Equal(testCfg.SnapshotTTLAfterDelete))
		Eventually(func(g Gomega) {
			parked := new(storagev1alpha1.SnapshotContent)
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: content.Name}, parked)).To(Succeed())
			g.Expect(parked.UID).To(Equal(content.UID))
			g.Expect(parked.DeletionTimestamp).To(BeNil())
			g.Expect(parked.Status.BoundSnapshotDeleted).To(BeTrue())
			g.Expect(rootContentOwnerRefToObjectKeeper(parked.OwnerReferences, okName, ok.UID)).To(BeTrue())
		}).WithTimeout(30 * time.Second).WithPolling(200 * time.Millisecond).Should(Succeed())
	}

	It("retains a bound import even when the upload has not finished", func(ctx SpecContext) {
		ns := deletionPolicyNamespace(ctx, "ss-snap-import-")
		snap := &storagev1alpha1.Snapshot{
			Name:      "import",
			Namespace: ns,
			Spec:      storagev1alpha1.SnapshotSpec{Mode: storagev1alpha1.SnapshotModeImport},
		}
		Expect(k8sClient.Create(ctx, snap, client.FieldValidation(metav1.FieldValidationStrict))).To(Succeed())
		DeferCleanup(deleteSnapshotTestObject, snap)
		bound := pr7WaitSnapshotBound(ctx, client.ObjectKeyFromObject(snap))
		content := new(storagev1alpha1.SnapshotContent)
		Expect(mgr.GetAPIReader().Get(ctx, client.ObjectKey{Name: bound.Status.BoundSnapshotContentName}, content)).To(Succeed())
		deleteAndCheckRetention(ctx, snap, content)
	})

	It("ignores a legacy Delete request and keeps the configured retention for an ordinary capture", func(ctx SpecContext) {
		ns := deletionPolicyNamespace(ctx, "ss-snap-retain-")
		snap := legacyCapture(ns)
		Expect(k8sClient.Create(ctx, snap)).To(Succeed())
		Expect(snap.Object["spec"]).NotTo(HaveKey("deletionPolicy"))
		content := waitDeletionPolicyRootReady(ctx, client.ObjectKeyFromObject(snap))
		deleteAndCheckRetention(ctx, snap, content)
	})

	// A child content copies the policy of its parent's content. The child here is a generic snapshot kind
	// controlled by the root Snapshot — the same shape as an orphan-PVC VolumeSnapshot node or a domain
	// child — driven by a manager-registered generic binder.
	It("a child content inherits retention from the root content", func(ctx SpecContext) {
		childGVK := schema.GroupVersionKind{Group: "test.deckhouse.io", Version: "v1alpha1", Kind: "RegistrationTestSnapshot"}
		registerGenericMirrorBinderOnce.Do(func() {
			binder, err := controllers.NewGenericSnapshotBinderController(mgr.GetClient(), mgr.GetAPIReader(), scheme, testCfg, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(binder.AddWatchForPair(mgr, childGVK, unifiedbootstrap.CommonSnapshotContentGVK())).To(Succeed())
		})

		ns := deletionPolicyNamespace(ctx, "ss-snap-delpolicy-child-")
		root := &storagev1alpha1.Snapshot{Name: "root", Namespace: ns}
		Expect(k8sClient.Create(ctx, root)).To(Succeed())
		DeferCleanup(deleteSnapshotTestObject, root)
		rootContent := waitDeletionPolicyRootReady(ctx, client.ObjectKeyFromObject(root))
		DeferCleanup(deleteSnapshotTestObject, rootContent)

		child := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{}}}
		child.SetGroupVersionKind(childGVK)
		child.SetNamespace(ns)
		child.SetName("child")
		child.SetOwnerReferences([]metav1.OwnerReference{{
			APIVersion: storagev1alpha1.SchemeGroupVersion.String(),
			Kind:       storagev1alpha1.SnapshotKind,
			Name:       root.Name,
			UID:        root.UID,
			Controller: new(true),
		}})
		Expect(k8sClient.Create(ctx, child)).To(Succeed())
		DeferCleanup(deleteSnapshotTestObject, child)

		childContent := new(storagev1alpha1.SnapshotContent)
		Eventually(func(g Gomega) {
			fresh := new(unstructured.Unstructured)
			fresh.SetGroupVersionKind(childGVK)
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(child), fresh)).To(Succeed())
			bound, _, err := unstructured.NestedString(fresh.Object, "status", "boundSnapshotContentName")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(bound).NotTo(BeEmpty())
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: bound}, childContent)).To(Succeed())
		}).WithTimeout(90 * time.Second).WithPolling(300 * time.Millisecond).Should(Succeed())
		DeferCleanup(deleteSnapshotTestObject, childContent)

		Expect(rootContent.Spec.DeletionPolicy).To(Equal(storagev1alpha1.SnapshotContentDeletionPolicyRetain))
		Expect(childContent.Spec.DeletionPolicy).To(Equal(rootContent.Spec.DeletionPolicy))
		owner := metav1.GetControllerOf(childContent)
		Expect(owner).NotTo(BeNil())
		Expect(owner.Kind).To(Equal("SnapshotContent"))
		Expect(owner.UID).To(Equal(rootContent.UID), "the content the policy is copied from is the one that owns the child")
	})
})
