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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	storagev1alpha1 "github.com/deckhouse/state-snapshotter/api/v1alpha1"
	"github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/internal/controllers"
)

const (
	crdReturnGroup    = "crdreturn.test.deckhouse.io"
	crdReturnVersion  = "v1alpha1"
	crdReturnKind     = "ReturningSnapshot"
	crdReturnPlural   = "returningsnapshots"
	crdReturnCRDName  = crdReturnPlural + "." + crdReturnGroup
	crdReturnCSDName  = "integration-csd-crd-return"
	crdReturnAPIGroup = crdReturnGroup + "/" + crdReturnVersion
)

func crdReturnSnapshotCRD() *apiextensionsv1.CustomResourceDefinition {
	return &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: crdReturnCRDName},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: crdReturnGroup,
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
				Name:    crdReturnVersion,
				Served:  true,
				Storage: true,
				Schema: &apiextensionsv1.CustomResourceValidation{
					OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
						Type: "object",
						Properties: map[string]apiextensionsv1.JSONSchemaProps{
							"spec": {Type: "object"},
							"status": {
								Type: "object",
								Properties: map[string]apiextensionsv1.JSONSchemaProps{
									"boundSnapshotContentName": {Type: "string"},
									"conditions": {
										Type: "array",
										Items: &apiextensionsv1.JSONSchemaPropsOrArray{
											Schema: &apiextensionsv1.JSONSchemaProps{Type: "object"},
										},
									},
								},
							},
						},
					},
				},
				Subresources: &apiextensionsv1.CustomResourceSubresources{
					Status: &apiextensionsv1.CustomResourceSubresourceStatus{},
				},
			}},
			Scope: apiextensionsv1.NamespaceScoped,
			Names: apiextensionsv1.CustomResourceDefinitionNames{
				Plural:   crdReturnPlural,
				Singular: "returningsnapshot",
				Kind:     crdReturnKind,
			},
		},
	}
}

func createCRDReturnSnapshotCRD() {
	Expect(k8sClient.Create(ctx, crdReturnSnapshotCRD())).To(Succeed())
	Eventually(func(g Gomega) {
		cur := &apiextensionsv1.CustomResourceDefinition{}
		g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: crdReturnCRDName}, cur)).To(Succeed())
		established := false
		for _, c := range cur.Status.Conditions {
			if c.Type == apiextensionsv1.Established && c.Status == apiextensionsv1.ConditionTrue {
				established = true
			}
		}
		g.Expect(established).To(BeTrue())
	}).WithTimeout(30 * time.Second).WithPolling(200 * time.Millisecond).Should(Succeed())
}

func deleteCRDReturnSnapshotCRD() {
	crd := &apiextensionsv1.CustomResourceDefinition{}
	crd.SetName(crdReturnCRDName)
	Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, crd))).To(Succeed())
	Eventually(func() bool {
		return errors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Name: crdReturnCRDName}, &apiextensionsv1.CustomResourceDefinition{}))
	}).WithTimeout(30 * time.Second).WithPolling(200 * time.Millisecond).Should(BeTrue())
}

func expectCRDReturnAccepted(status metav1.ConditionStatus) {
	Eventually(func(g Gomega) {
		cur := &storagev1alpha1.CustomSnapshotDefinition{}
		g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: crdReturnCSDName}, cur)).To(Succeed())
		acc := meta.FindStatusCondition(cur.Status.Conditions, controllers.CSDConditionAccepted)
		g.Expect(acc).NotTo(BeNil())
		g.Expect(acc.Status).To(Equal(status))
		g.Expect(acc.ObservedGeneration).To(Equal(cur.GetGeneration()))
	}).WithTimeout(30 * time.Second).WithPolling(200 * time.Millisecond).Should(Succeed())
}

var _ = Describe("Integration: CSD reconciler follows its snapshot CRD", func() {
	AfterEach(func() {
		d := &storagev1alpha1.CustomSnapshotDefinition{}
		d.SetName(crdReturnCSDName)
		_ = client.IgnoreNotFound(k8sClient.Delete(ctx, d))
		Eventually(func() bool {
			return errors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Name: crdReturnCSDName}, &storagev1alpha1.CustomSnapshotDefinition{}))
		}).WithTimeout(15 * time.Second).WithPolling(100 * time.Millisecond).Should(BeTrue())
		deleteCRDReturnSnapshotCRD()
	})

	It("accepts the CSD again when its snapshot CRD is deleted and installed back", func() {
		createCRDReturnSnapshotCRD()

		def := &storagev1alpha1.CustomSnapshotDefinition{
			ObjectMeta: metav1.ObjectMeta{Name: crdReturnCSDName},
			Spec: storagev1alpha1.CustomSnapshotDefinitionSpec{
				APIVersion: crdReturnAPIGroup,
				Kind:       crdReturnKind,
				Source: storagev1alpha1.SnapshotGVKRef{
					APIVersion: crdReturnAPIGroup,
					Kind:       crdReturnKind,
				},
			},
		}
		Expect(k8sClient.Create(ctx, def)).To(Succeed())
		expectCRDReturnAccepted(metav1.ConditionTrue)

		deleteCRDReturnSnapshotCRD()
		expectCRDReturnAccepted(metav1.ConditionFalse)

		createCRDReturnSnapshotCRD()
		expectCRDReturnAccepted(metav1.ConditionTrue)
	})
})
