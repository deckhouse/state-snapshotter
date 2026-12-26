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
	"context"
	"errors"
	"slices"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// fakeDiscovery serves the resources it holds, answers 404 for other group versions and fails with err for
// the ones listed in it.
type fakeDiscovery struct {
	served map[string][]metav1.APIResource
	err    map[string]error
	// groupsErr fails the list of groups.
	groupsErr error
	calls     int
}

func (d *fakeDiscovery) ServerResourcesForGroupVersionWithContext(ctx context.Context, gv string) (*metav1.APIResourceList, error) {
	d.calls++
	if _, ok := ctx.Deadline(); !ok {
		return nil, errors.New("a discovery call must have a deadline")
	}
	if err := d.err[gv]; err != nil {
		return nil, err
	}
	res, ok := d.served[gv]
	if !ok {
		return nil, apierrors.NewNotFound(schema.GroupResource{}, gv)
	}
	return &metav1.APIResourceList{GroupVersion: gv, APIResources: res}, nil
}

func (d *fakeDiscovery) ServerGroupsWithContext(ctx context.Context) (*metav1.APIGroupList, error) {
	if _, ok := ctx.Deadline(); !ok {
		return nil, errors.New("a discovery call must have a deadline")
	}
	if d.groupsErr != nil {
		return nil, d.groupsErr
	}
	list := &metav1.APIGroupList{}
	for s := range d.served {
		gv, err := schema.ParseGroupVersion(s)
		if err != nil {
			return nil, err
		}
		list.Groups = append(list.Groups, metav1.APIGroup{Name: gv.Group, Versions: []metav1.GroupVersionForDiscovery{{GroupVersion: s, Version: gv.Version}}})
	}
	return list, nil
}

func testDiscovery() *fakeDiscovery {
	return &fakeDiscovery{
		served: map[string][]metav1.APIResource{
			"v1": {
				{Name: "configmaps", Kind: "ConfigMap", Namespaced: true},
				{Name: "persistentvolumeclaims", Kind: "PersistentVolumeClaim", Namespaced: true},
				{Name: "namespaces", Kind: "Namespace"},
				{Name: "pods/eviction", Kind: "Eviction", Namespaced: true},
			},
			"rbac.authorization.k8s.io/v1": {
				{Name: "clusterrolebindings", Kind: "ClusterRoleBinding"},
				{Name: "rolebindings", Kind: "RoleBinding", Namespaced: true},
			},
		},
		err: map[string]error{"broken.io/v1": errors.New("the server is currently unable to handle the request")},
	}
}

func TestKindScopes(t *testing.T) {
	ctx := context.Background()
	d := testDiscovery()
	scopes := NewKindScopes(d)
	lookup := scopes()
	for _, tc := range []struct {
		gv, kind string
		want     KindScope
	}{
		{"v1", "ConfigMap", KindNamespaced},
		{"v1", "Namespace", KindClusterScoped},
		{"v1", "Eviction", KindUnknown},
		{"rbac.authorization.k8s.io/v1", "ClusterRoleBinding", KindClusterScoped},
		{"absent.io/v1", "Widget", KindUnknown},
		{"rbac.authorization.k8s.io/v1beta1", "ClusterRoleBinding", KindClusterScoped},
		{"rbac.authorization.k8s.io/v1beta1", "RoleBinding", KindNamespaced},
		{"v1beta1", "Namespace", KindClusterScoped},
		{"../v1", "Widget", KindUnknown},
	} {
		gvk := schema.FromAPIVersionAndKind(tc.gv, tc.kind)
		if got, err := lookup(ctx, gvk); err != nil || got != tc.want {
			t.Errorf("%s: got %v, %v, want %v", gvk, got, err, tc.want)
		}
	}
	if d.calls != 5 {
		t.Errorf("a group version must be read once per request, got %d calls", d.calls)
	}
	if _, err := lookup(ctx, schema.FromAPIVersionAndKind("broken.io/v1", "Widget")); err == nil {
		t.Error("a discovery failure must not look like an unknown kind")
	}
	calls := d.calls
	if _, err := lookup(ctx, schema.FromAPIVersionAndKind("broken.io/v1", "Gadget")); err == nil || d.calls != calls {
		t.Errorf("a failure must be remembered for the request, got %v and %d more calls", err, d.calls-calls)
	}

	d.groupsErr = errors.New("discovery is down")
	if _, err := scopes()(ctx, schema.FromAPIVersionAndKind("absent.io/v1", "Widget")); err == nil {
		t.Error("a kind must not be reported unknown while its group could not be checked")
	}
	d.groupsErr = nil

	// The next request sees a CRD installed meanwhile.
	d.served["absent.io/v1"] = []metav1.APIResource{{Name: "widgets", Kind: "Widget"}}
	if got, err := scopes()(ctx, schema.FromAPIVersionAndKind("absent.io/v1", "Widget")); err != nil || got != KindClusterScoped {
		t.Errorf("new request: got %v, %v, want cluster-scoped", got, err)
	}
}

func TestKindResources(t *testing.T) {
	ctx := context.Background()
	d := testDiscovery()
	d.served["twice.io/v1"] = []metav1.APIResource{
		{Name: "widgets", Kind: "Widget", Namespaced: true},
		{Name: "widgets/status", Kind: "Widget", Namespaced: true},
		{Name: "widgetviews", Kind: "Widget", Namespaced: true},
	}
	lookup := NewKindResources(d)()
	for _, tc := range []struct {
		gv, kind string
		want     []string
	}{
		{"v1", "ConfigMap", []string{"configmaps"}},
		{"rbac.authorization.k8s.io/v1beta1", "RoleBinding", []string{"rolebindings"}},
		{"twice.io/v1", "Widget", []string{"widgets", "widgetviews"}},
		{"v1", "Namespace", nil},
		{"v1", "Eviction", nil},
		{"absent.io/v1", "Widget", nil},
		{"../v1", "Widget", nil},
	} {
		got, err := lookup(ctx, schema.FromAPIVersionAndKind(tc.gv, tc.kind))
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("%s %s: got %v, %v, want %v", tc.gv, tc.kind, got, err, tc.want)
		}
	}
	if got, err := lookup(ctx, schema.FromAPIVersionAndKind("broken.io/v1", "Widget")); err == nil || got != nil {
		t.Errorf("a discovery failure must not look like a kind that is not served, got %v", got)
	}
}
