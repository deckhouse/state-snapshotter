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

package csd

import (
	"context"
	"testing"

	extv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	storagev1alpha1 "github.com/deckhouse/state-snapshotter/api/v1alpha1"
)

func newCRDWatchReconciler(t *testing.T, objs ...client.Object) (*CustomSnapshotDefinitionReconciler, client.Client) {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, extv1.AddToScheme, storagev1alpha1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatalf("scheme: %v", err)
		}
	}
	mapper := meta.NewDefaultRESTMapper(nil)
	for _, gvk := range []schema.GroupVersionKind{domainSourceGVK, domainSnapshotGVK, configMapGVK, daemonSetGVK} {
		mapper.Add(gvk, meta.RESTScopeNamespace)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).
		WithStatusSubresource(&storagev1alpha1.CustomSnapshotDefinition{}).Build()
	return &CustomSnapshotDefinitionReconciler{Client: c, Scheme: scheme, RESTMapper: mapper}, c
}

func acceptedOf(t *testing.T, c client.Client, name string) *metav1.Condition {
	t.Helper()
	d := &storagev1alpha1.CustomSnapshotDefinition{}
	if err := c.Get(context.Background(), client.ObjectKey{Name: name}, d); err != nil {
		t.Fatalf("get CSD %s: %v", name, err)
	}
	return meta.FindStatusCondition(d.Status.Conditions, CSDConditionAccepted)
}

func crdMetadata(name string) *metav1.PartialObjectMetadata {
	return &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{Name: name}}
}

func TestCRDEventEnqueuesCSDsOfItsGroup(t *testing.T) {
	otherSourceGVK := schema.GroupVersionKind{Group: "other.deckhouse.io", Version: "v1", Kind: "Volume"}
	r, _ := newCRDWatchReconciler(t,
		definition("by-snapshot", configMapGVK, domainSnapshotGVK),
		definition("by-source", domainSourceGVK, daemonSetGVK),
		definition("unrelated", otherSourceGVK, configMapGVK),
	)

	got := r.requestsForCRD(context.Background(), crdMetadata("disksnapshots."+domainSnapshotGVK.Group))
	want := map[types.NamespacedName]bool{{Name: "by-snapshot"}: true, {Name: "by-source"}: true}
	if len(got) != len(want) {
		t.Fatalf("requests %v, want exactly %v", got, want)
	}
	for _, req := range got {
		if !want[req.NamespacedName] {
			t.Errorf("unexpected request %v", req)
		}
	}

	for _, name := range []string{"widgets.unknown.deckhouse.io", "nodot"} {
		if got := r.requestsForCRD(context.Background(), crdMetadata(name)); len(got) != 0 {
			t.Errorf("%s: requests %v, want none", name, got)
		}
	}
}

func TestCSDAcceptedAgainWhenSnapshotCRDReturns(t *testing.T) {
	ctx := context.Background()
	r, c := newCRDWatchReconciler(t, definition("domain", domainSourceGVK, domainSnapshotGVK))

	if _, err := r.Reconcile(ctx, reconcile.Request{}); err != nil {
		t.Fatalf("reconcile without CRD: %v", err)
	}
	if got := acceptedOf(t, c, "domain"); got == nil || got.Status != metav1.ConditionFalse || got.Reason != CSDReasonSnapshotKindNotCustomResource {
		t.Fatalf("Accepted without CRD is %v, want False with reason %s", got, CSDReasonSnapshotKindNotCustomResource)
	}

	crd := domainSnapshotCRD()
	if err := c.Create(ctx, crd); err != nil {
		t.Fatalf("create CRD: %v", err)
	}
	requests := r.requestsForCRD(ctx, crdMetadata(crd.Name))
	if len(requests) != 1 || requests[0].Name != "domain" {
		t.Fatalf("CRD %s enqueued %v, want the CSD domain", crd.Name, requests)
	}
	if _, err := r.Reconcile(ctx, requests[0]); err != nil {
		t.Fatalf("reconcile after CRD returned: %v", err)
	}
	if got := acceptedOf(t, c, "domain"); got == nil || got.Status != metav1.ConditionTrue {
		t.Fatalf("Accepted after CRD returned is %v, want True", got)
	}
}
