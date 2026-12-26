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

package api //nolint:revive // package name matches internal/api directory

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/apiserver/pkg/authentication/authenticator"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	"k8s.io/apiserver/pkg/endpoints/request"
	genericapiserver "k8s.io/apiserver/pkg/server"
	utilcompatibility "k8s.io/apiserver/pkg/util/compatibility"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/deckhouse/sds-common-lib/logger"
	storagev1alpha1 "github.com/deckhouse/state-snapshotter/api/storage/v1alpha1"
	"github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/internal/usecase"
	"github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/internal/usecase/restore"
	"github.com/deckhouse/state-snapshotter/pkg/snapshotsdk/restoreapi"
)

const downloadOfSnap = "ns1:subresources.state-snapshotter.deckhouse.io/snapshots/manifests-download/snap"

// grants is an authorizer that allows the listed "namespace:group/resource[/subresource][/name]" to be read.
// A grant without a name covers every name, as in RBAC.
type grants struct {
	allowed []string
	fail    string
}

func (g *grants) Authorize(_ context.Context, a authorizer.Attributes) (authorizer.Decision, string, error) {
	if a.GetVerb() != "get" || !a.IsResourceRequest() {
		return authorizer.DecisionNoOpinion, "", nil
	}
	whole := a.GetNamespace() + ":" + a.GetAPIGroup() + "/" + a.GetResource()
	if a.GetSubresource() != "" {
		whole += "/" + a.GetSubresource()
	}
	if g.fail != "" && strings.HasPrefix(whole, g.fail) {
		return authorizer.DecisionNoOpinion, "", errors.New("the review of secret-name failed")
	}
	for _, grant := range g.allowed {
		if grant == whole || (a.GetName() != "" && grant == whole+"/"+a.GetName()) {
			return authorizer.DecisionAllow, "", nil
		}
	}
	return authorizer.DecisionNoOpinion, "", nil
}

// asCaller puts next behind what the generic apiserver does before it: the caller and the authorizer.
func asCaller(next http.Handler, caller user.Info, authz authorizer.UnconditionalAuthorizer) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		WithAuthorizer(next, authz).ServeHTTP(w, r.WithContext(request.WithUser(r.Context(), caller)))
	})
}

// accessKinds are the kinds the cluster of these tests serves.
func accessKinds() restoreapi.KindResourceLookup {
	return func(_ context.Context, gvk schema.GroupVersionKind) ([]string, error) {
		return map[string][]string{
			"ConfigMap": {"configmaps"}, "Secret": {"secrets"}, "Role": {"roles"}, "Disk": {"disks"},
		}[gvk.Kind], nil
	}
}

func accessScopes() usecase.KindScopeLookup {
	lookup := accessKinds()
	return func(ctx context.Context, gvk schema.GroupVersionKind) (usecase.KindScope, error) {
		if served, _ := lookup(ctx, gvk); len(served) == 0 {
			return usecase.KindUnknown, nil
		}
		return usecase.KindNamespaced, nil
	}
}

type fakeDomain []unstructured.Unstructured

func (d fakeDomain) RestoreDomainSubtree(context.Context, schema.GroupVersionKind, string, string) ([]unstructured.Unstructured, error) {
	return d, nil
}

func accessManifest(apiVersion, kind, name string) map[string]interface{} {
	return map[string]interface{}{
		"apiVersion": apiVersion, "kind": kind,
		"metadata": map[string]interface{}{"name": name, "namespace": "ns1"},
		"data":     map[string]interface{}{"value": "hidden-content"},
	}
}

// newAccessRoutes serves the snapshot "snap" of ns1 with the given objects and, if domain is not empty, a
// child compiled by another module.
func newAccessRoutes(t *testing.T, kinds usecase.KindResources, domain fakeDomain, objects ...map[string]interface{}) http.Handler {
	t.Helper()
	cl := fake.NewClientBuilder().WithScheme(coreSnapshotScheme()).Build()
	seedCoreRootReadySnapshot(t, cl, objects)
	if len(domain) > 0 {
		snap := &storagev1alpha1.Snapshot{}
		if err := cl.Get(context.Background(), client.ObjectKey{Namespace: "ns1", Name: "snap"}, snap); err != nil {
			t.Fatal(err)
		}
		snap.Status.ChildrenSnapshotRefs = []storagev1alpha1.SnapshotChildRef{{APIVersion: "disks.io/v1", Kind: "DiskSnapshot", Name: "disk"}}
		if err := cl.Update(context.Background(), snap); err != nil {
			t.Fatal(err)
		}
		child := &unstructured.Unstructured{}
		child.SetAPIVersion("disks.io/v1")
		child.SetKind("DiskSnapshot")
		child.SetNamespace("ns1")
		child.SetName("disk")
		if err := cl.Create(context.Background(), child); err != nil {
			t.Fatal(err)
		}
	}
	return accessRoutes(cl, kinds, domain)
}

func accessRoutes(cl client.Client, kinds usecase.KindResources, domain fakeDomain) http.Handler {
	log := logger.NewNop()
	arch := usecase.NewArchiveService(cl, cl, log)
	service := restore.NewService(cl, arch, domain, func(kind string) bool { return kind == "DiskSnapshot" }, accessScopes, log)
	mux := http.NewServeMux()
	NewRestoreHandler(cl, service, log, usecase.NewAggregatedNamespaceManifests(cl, arch, nil), usecase.NewImportUploadService(cl, accessScopes), kinds).SetupRoutes(mux)
	return mux
}

func readRestoration(t *testing.T, handler http.Handler, query string) (int, string) {
	t.Helper()
	srv := httptest.NewServer(handler)
	defer srv.Close()
	resp, err := http.Get(srv.URL + coreRestoreBase + query)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(body)
}

func restoredNames(t *testing.T, body string) []string {
	t.Helper()
	var objects []unstructured.Unstructured
	if err := json.Unmarshal([]byte(body), &objects); err != nil {
		t.Fatalf("not an array of objects: %v: %s", err, body)
	}
	names := []string{}
	for i := range objects {
		names = append(names, objects[i].GetName())
	}
	return names
}

func unreadableKinds(t *testing.T, body string) []string {
	t.Helper()
	var status metav1.Status
	if err := json.Unmarshal([]byte(body), &status); err != nil {
		t.Fatalf("not a Status: %v: %s", err, body)
	}
	var kinds []string
	if status.Details != nil {
		for _, cause := range status.Details.Causes {
			if cause.Type == restoreapi.CauseTypeUnreadableKind {
				kinds = append(kinds, cause.Message)
			}
		}
	}
	return kinds
}

func TestRestoration_ChecksEveryObject(t *testing.T) {
	settings, database := accessManifest("v1", "ConfigMap", "settings"), accessManifest("v1", "Secret", "database")
	token, gadget := accessManifest("v1", "Secret", "token"), accessManifest("gone.io/v1", "Gadget", "gadget")
	disk := fakeDomain{{Object: accessManifest("disks.io/v1", "Disk", "data")}, {Object: accessManifest("v1", "Secret", "disk-key")}}
	const configMaps, secrets, disks = "ns1:/configmaps", "ns1:/secrets", "ns1:disks.io/disks"

	for _, tc := range []struct {
		name       string
		objects    []map[string]interface{}
		domain     fakeDomain
		query      string
		allowed    []string
		wantNames  []string
		wantStatus int
		unreadable []string
	}{
		{name: "download right of this snapshot", objects: []map[string]interface{}{settings, database}, domain: disk, allowed: []string{downloadOfSnap}, wantNames: []string{"data", "disk-key", "settings", "database"}},
		{name: "download right of another snapshot", objects: []map[string]interface{}{database}, allowed: []string{downloadOfSnap + "-2"}, unreadable: []string{"Secret"}},
		{name: "download right in another namespace", objects: []map[string]interface{}{database}, allowed: []string{strings.Replace(downloadOfSnap, "ns1:", "ns2:", 1)}, unreadable: []string{"Secret"}},
		{name: "all kinds readable", objects: []map[string]interface{}{settings, database}, allowed: []string{configMaps, secrets}, wantNames: []string{"settings", "database"}},
		{name: "one kind not readable", objects: []map[string]interface{}{settings, database}, allowed: []string{configMaps}, unreadable: []string{"Secret"}},
		{name: "kind readable in another namespace", objects: []map[string]interface{}{database}, allowed: []string{"ns2:/secrets"}, unreadable: []string{"Secret"}},
		{name: "all names readable", objects: []map[string]interface{}{database, token}, allowed: []string{secrets + "/database", secrets + "/token"}, wantNames: []string{"database", "token"}},
		{name: "one name not readable", objects: []map[string]interface{}{database, token}, allowed: []string{secrets + "/token"}, unreadable: []string{"Secret"}},
		{name: "subtree of another module readable", objects: []map[string]interface{}{settings}, domain: disk, allowed: []string{configMaps, secrets, disks}, wantNames: []string{"data", "disk-key", "settings"}},
		{name: "subtree of another module not readable", objects: []map[string]interface{}{settings}, domain: disk, allowed: []string{configMaps, disks}, unreadable: []string{"Secret"}},
		{name: "scope=node leaves the subtree out", objects: []map[string]interface{}{settings}, domain: disk, query: "?scope=node", allowed: []string{configMaps}, wantNames: []string{"settings"}},
		{name: "scope=node not readable", objects: []map[string]interface{}{settings, database}, query: "?scope=node", allowed: []string{configMaps}, unreadable: []string{"Secret"}},
		{name: "kind that is not served", objects: []map[string]interface{}{settings, gadget}, allowed: []string{configMaps}, unreadable: []string{"Gadget.gone.io"}},
		{name: "kind that is not served, download right", objects: []map[string]interface{}{settings, gadget}, allowed: []string{downloadOfSnap}, wantStatus: http.StatusConflict},
		{name: "filter: readable by name", objects: []map[string]interface{}{settings, database}, query: "?scope=node&kind=Secret&name=database", allowed: []string{secrets + "/database"}, wantNames: []string{"database"}},
		{name: "filter: not readable", objects: []map[string]interface{}{settings, database}, query: "?scope=node&kind=Secret&name=database", allowed: []string{configMaps}, wantStatus: http.StatusNotFound},
		{name: "filter: ambiguity does not show the object that is not readable", objects: []map[string]interface{}{accessManifest("v1", "Secret", "same"), accessManifest("other.io/v1", "Secret", "same")}, query: "?scope=node&kind=Secret&name=same", allowed: []string{secrets}, wantNames: []string{"same"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler := asCaller(newAccessRoutes(t, accessKinds, tc.domain, tc.objects...), &user.DefaultInfo{Name: "editor"}, &grants{allowed: tc.allowed})
			status, body := readRestoration(t, handler, tc.query)

			if tc.wantNames != nil {
				if status != http.StatusOK || !reflect.DeepEqual(restoredNames(t, body), tc.wantNames) {
					t.Fatalf("got %d %s, want %v", status, body, tc.wantNames)
				}
				return
			}
			want := tc.wantStatus
			if want == 0 {
				want = http.StatusForbidden
			}
			if status != want || !reflect.DeepEqual(unreadableKinds(t, body), tc.unreadable) {
				t.Fatalf("got %d %s, want %d and unreadable kinds %v", status, body, want, tc.unreadable)
			}
			if tc.unreadable != nil {
				for _, hidden := range []string{"database", "token", "disk-key", "gadget", "hidden-content"} {
					if strings.Contains(body, hidden) {
						t.Errorf("the refusal shows %q: %s", hidden, body)
					}
				}
			}
		})
	}
}

func TestRestoration_OmitsUnreadableOnRequest(t *testing.T) {
	settings, database := accessManifest("v1", "ConfigMap", "settings"), accessManifest("v1", "Secret", "database")
	token, gadget := accessManifest("v1", "Secret", "token"), accessManifest("gone.io/v1", "Gadget", "gadget")
	disk := fakeDomain{{Object: accessManifest("disks.io/v1", "Disk", "data")}, {Object: accessManifest("v1", "Secret", "disk-key")}}
	const configMaps, secrets, disks = "ns1:/configmaps", "ns1:/secrets", "ns1:disks.io/disks"
	secret, unserved := restoreapi.OmittedKind{Kind: "Secret"}, restoreapi.OmittedKind{Group: "gone.io", Kind: "Gadget"}

	for _, tc := range []struct {
		name        string
		objects     []map[string]interface{}
		domain      fakeDomain
		query       string
		allowed     []string
		wantNames   []string
		wantOmitted []restoreapi.OmittedKind
		wantStatus  int
	}{
		{name: "everything readable", objects: []map[string]interface{}{settings, database}, allowed: []string{configMaps, secrets}, wantNames: []string{"settings", "database"}},
		{name: "download right", objects: []map[string]interface{}{settings, database}, domain: disk, allowed: []string{downloadOfSnap}, wantNames: []string{"data", "disk-key", "settings", "database"}},
		{name: "a kind", objects: []map[string]interface{}{settings, database, token}, allowed: []string{configMaps}, wantNames: []string{"settings"}, wantOmitted: []restoreapi.OmittedKind{secret}},
		{name: "a part of a kind", objects: []map[string]interface{}{database, token}, allowed: []string{secrets + "/token"}, wantNames: []string{"token"}, wantOmitted: []restoreapi.OmittedKind{secret}},
		{name: "objects of a child node", objects: []map[string]interface{}{settings}, domain: disk, allowed: []string{configMaps, disks}, wantNames: []string{"data", "settings"}, wantOmitted: []restoreapi.OmittedKind{secret}},
		{name: "scope=node says nothing about child nodes", objects: []map[string]interface{}{settings}, domain: disk, query: "&scope=node", allowed: []string{configMaps}, wantNames: []string{"settings"}},
		{name: "a kind that is not served", objects: []map[string]interface{}{settings, gadget}, allowed: []string{configMaps}, wantNames: []string{"settings"}, wantOmitted: []restoreapi.OmittedKind{unserved}},
		{name: "a kind that is not served, download right", objects: []map[string]interface{}{settings, gadget}, allowed: []string{downloadOfSnap}, wantStatus: http.StatusConflict},
		{name: "everything", objects: []map[string]interface{}{database}, wantNames: []string{}, wantOmitted: []restoreapi.OmittedKind{secret}},
		{name: "single object", objects: []map[string]interface{}{settings, database}, query: "&scope=node&kind=ConfigMap&name=settings", allowed: []string{configMaps}, wantNames: []string{"settings"}},
		{name: "single object that is not readable", objects: []map[string]interface{}{settings, database}, query: "&scope=node&kind=Secret&name=database", allowed: []string{configMaps}, wantStatus: http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler := asCaller(newAccessRoutes(t, accessKinds, tc.domain, tc.objects...), &user.DefaultInfo{Name: "editor"}, &grants{allowed: tc.allowed})
			status, body := readRestoration(t, handler, "?unreadable=omit"+tc.query)
			if tc.wantStatus != 0 {
				if status != tc.wantStatus {
					t.Fatalf("got %d %s, want %d", status, body, tc.wantStatus)
				}
				return
			}
			var got restoreapi.RestoreManifests
			if err := json.Unmarshal([]byte(body), &got); err != nil || status != http.StatusOK {
				t.Fatalf("got %d %s, %v", status, body, err)
			}
			names := []string{}
			for _, item := range got.Items {
				names = append(names, (&unstructured.Unstructured{Object: item}).GetName())
			}
			if !reflect.DeepEqual(names, tc.wantNames) || got.Complete != (tc.wantOmitted == nil) || len(got.Omitted) != len(tc.wantOmitted) ||
				(tc.wantOmitted != nil && !reflect.DeepEqual(got.Omitted, tc.wantOmitted)) {
				t.Fatalf("got %s, want %v without %v", body, tc.wantNames, tc.wantOmitted)
			}
			if tc.wantOmitted == nil {
				return
			}
			for _, name := range []string{"database", "token", "disk-key", "gadget"} {
				if !slices.Contains(tc.wantNames, name) && strings.Contains(body, name) {
					t.Errorf("the answer shows %q: %s", name, body)
				}
			}
		})
	}
}

// An object the caller cannot read is reported like an absent one, whatever kind the caller asks for.
func TestRestoration_FilterDoesNotTellWhetherObjectExists(t *testing.T) {
	for _, query := range []string{"?scope=node&kind=Secret&name=database", "?scope=node&kind=Secret&name=database&unreadable=omit"} {
		t.Run(query, func(t *testing.T) { filterDoesNotTellWhetherObjectExists(t, query) })
	}
}

func filterDoesNotTellWhetherObjectExists(t *testing.T, query string) {
	t.Helper()
	var answers []string
	for _, objects := range [][]map[string]interface{}{
		{accessManifest("v1", "ConfigMap", "settings"), accessManifest("v1", "Secret", "database")},
		{accessManifest("v1", "ConfigMap", "settings")},
	} {
		handler := asCaller(newAccessRoutes(t, accessKinds, nil, objects...), &user.DefaultInfo{Name: "editor"}, &grants{allowed: []string{"ns1:/configmaps"}})
		status, body := readRestoration(t, handler, query)
		if status != http.StatusNotFound {
			t.Fatalf("got %d %s, want 404", status, body)
		}
		answers = append(answers, body)
	}
	if answers[0] != answers[1] {
		t.Fatalf("the answers differ:\n%s\n%s", answers[0], answers[1])
	}
}

// The archive is cached without a caller, so the check has to run on every read.
func TestRestoration_ChecksCachedArchive(t *testing.T) {
	routes := newAccessRoutes(t, accessKinds, nil, accessManifest("v1", "Secret", "database"))
	if status, body := readRestoration(t, asCaller(routes, &user.DefaultInfo{Name: "admin"}, &grants{allowed: []string{downloadOfSnap}}), ""); status != http.StatusOK {
		t.Fatalf("admin: %d %s", status, body)
	}
	if status, body := readRestoration(t, asCaller(routes, &user.DefaultInfo{Name: "editor"}, &grants{}), ""); status != http.StatusForbidden {
		t.Fatalf("editor after admin: %d %s, want 403", status, body)
	}
}

func TestRestoration_FailedCheckIsUnavailable(t *testing.T) {
	broken := func() restoreapi.KindResourceLookup {
		return func(context.Context, schema.GroupVersionKind) ([]string, error) {
			return nil, errors.New("discovery of secret-name failed")
		}
	}
	for name, tc := range map[string]struct {
		kinds usecase.KindResources
		authz authorizer.UnconditionalAuthorizer
		query string
	}{
		"review of the download right": {kinds: accessKinds, authz: &grants{allowed: []string{"ns1:/secrets"}, fail: "ns1:subresources"}},
		"review of an object":          {kinds: accessKinds, authz: &grants{fail: "ns1:/secrets"}},
		"review when omitting":         {kinds: accessKinds, authz: &grants{fail: "ns1:/secrets"}, query: "?unreadable=omit"},
		"discovery when omitting":      {kinds: broken, authz: &grants{}, query: "?unreadable=omit"},
		"review of a filtered object":  {kinds: accessKinds, authz: &grants{fail: "ns1:/secrets"}, query: "?scope=node&kind=Secret&name=database"},
		"discovery":                    {kinds: broken, authz: &grants{allowed: []string{"ns1:/secrets"}}},
		"no discovery":                 {authz: &grants{allowed: []string{"ns1:/secrets"}}},
		"no authorizer":                {kinds: accessKinds},
	} {
		t.Run(name, func(t *testing.T) {
			handler := asCaller(newAccessRoutes(t, tc.kinds, nil, accessManifest("v1", "Secret", "database")), &user.DefaultInfo{Name: "editor"}, tc.authz)
			status, body := readRestoration(t, handler, tc.query)
			if status != http.StatusServiceUnavailable || strings.Contains(body, "database") || strings.Contains(body, "secret-name") {
				t.Fatalf("got %d %s, want 503 without details", status, body)
			}
		})
	}
}

// The tree is resolved before anything is checked, so its failures must not name what the caller did not ask
// for: the content, the child snapshots, or the snapshot a content really belongs to.
func TestRestoration_TreeFailureNamesOnlyTheRequest(t *testing.T) {
	for name, tc := range map[string]struct {
		damage     func(t *testing.T, cl client.Client)
		backRef    string
		wantStatus int
	}{
		"content of another snapshot": {backRef: "hidden-snapshot", wantStatus: http.StatusForbidden},
		"content is not ready": {backRef: "snap", wantStatus: http.StatusConflict, damage: func(t *testing.T, cl client.Client) {
			content := &storagev1alpha1.SnapshotContent{}
			if err := cl.Get(context.Background(), client.ObjectKey{Name: "root-content"}, content); err != nil {
				t.Fatal(err)
			}
			content.Status.Conditions = nil
			if err := cl.Update(context.Background(), content); err != nil {
				t.Fatal(err)
			}
		}},
		"missing child": {backRef: "snap", wantStatus: http.StatusConflict, damage: func(t *testing.T, cl client.Client) {
			snap := &storagev1alpha1.Snapshot{}
			if err := cl.Get(context.Background(), client.ObjectKey{Namespace: "ns1", Name: "snap"}, snap); err != nil {
				t.Fatal(err)
			}
			snap.Status.ChildrenSnapshotRefs = []storagev1alpha1.SnapshotChildRef{{APIVersion: "disks.io/v1", Kind: "OtherSnapshot", Name: "hidden-child"}}
			if err := cl.Update(context.Background(), snap); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			cl := fake.NewClientBuilder().WithScheme(coreSnapshotScheme()).Build()
			seedCoreRootSnapshotWithContentBackRef(t, cl, []map[string]interface{}{accessManifest("v1", "Secret", "database")}, tc.backRef)
			if tc.damage != nil {
				tc.damage(t, cl)
			}
			status, body := readRestoration(t, asCaller(accessRoutes(cl, accessKinds, nil), &user.DefaultInfo{Name: "editor"}, &grants{}), "")
			if status != tc.wantStatus || strings.Contains(body, "hidden-") || strings.Contains(body, "root-content") {
				t.Fatalf("got %d %s, want %d naming only the requested snapshot", status, body, tc.wantStatus)
			}
		})
	}
}

func TestRestoration_RefusesUnknownCaller(t *testing.T) {
	routes := newAccessRoutes(t, accessKinds, nil, accessManifest("v1", "Secret", "database"))
	status, body := readRestoration(t, WithAuthorizer(routes, &grants{allowed: []string{downloadOfSnap}}), "")
	if status != http.StatusForbidden || strings.Contains(body, "database") {
		t.Fatalf("got %d %s, want 403", status, body)
	}
}

// The check must use the authorizer of the server and the caller it authenticated: with every attribute, and
// with impersonation applied.
func TestRestoration_ReviewsTheAuthenticatedCaller(t *testing.T) {
	token := &user.DefaultInfo{Name: "alice", UID: "42", Groups: []string{"dev", user.AllAuthenticated}, Extra: map[string][]string{"scope": {"a"}}}
	for _, tc := range []struct {
		name    string
		headers map[string]string
		want    user.Info
	}{
		{name: "own identity", want: token},
		{name: "forged proxy headers", headers: map[string]string{"X-Remote-User": "admin", "X-Remote-Group": "system:masters"}, want: token},
		{name: "impersonation", headers: map[string]string{"Impersonate-User": "bob"}, want: &user.DefaultInfo{Name: "bob", Groups: []string{user.AllAuthenticated}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var objectCallers []user.Info
			var mu sync.Mutex
			authz := authorizer.AuthorizerFunc(func(_ context.Context, a authorizer.Attributes) (authorizer.Decision, string, error) {
				if a.GetResource() == "secrets" {
					mu.Lock()
					objectCallers = append(objectCallers, a.GetUser())
					mu.Unlock()
				}
				if a.GetSubresource() == "manifests-download" {
					return authorizer.DecisionNoOpinion, "", nil
				}
				return authorizer.DecisionAllow, "", nil
			})

			scheme := runtime.NewScheme()
			metav1.AddToGroupVersion(scheme, schema.GroupVersion{Version: "v1"})
			config := genericapiserver.NewConfig(serializer.NewCodecFactory(scheme))
			config.EffectiveVersion = utilcompatibility.DefaultBuildEffectiveVersion()
			config.ExternalAddress = "127.0.0.1:8443"
			config.LoopbackClientConfig = &rest.Config{Host: "https://127.0.0.1:8443"}
			config.Authentication.Authenticator = authenticator.RequestFunc(func(*http.Request) (*authenticator.Response, bool, error) {
				return &authenticator.Response{User: token}, true, nil
			})
			config.Authorization.Authorizer = authz
			server, err := newAggregatedServer(config.Complete(nil), apiServerName, newAccessRoutes(t, accessKinds, nil, accessManifest("v1", "Secret", "database")))
			if err != nil {
				t.Fatal(err)
			}

			req := httptest.NewRequest(http.MethodGet, coreRestoreBase, nil)
			for name, value := range tc.headers {
				req.Header.Set(name, value)
			}
			rec := httptest.NewRecorder()
			server.Handler.FullHandlerChain.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK || len(objectCallers) != 1 {
				t.Fatalf("got %d %s after %d object reviews, want 200 after one", rec.Code, rec.Body.String(), len(objectCallers))
			}
			got := objectCallers[0]
			if got.GetName() != tc.want.GetName() || got.GetUID() != tc.want.GetUID() || !reflect.DeepEqual(got.GetGroups(), tc.want.GetGroups()) || !reflect.DeepEqual(got.GetExtra(), tc.want.GetExtra()) {
				t.Fatalf("reviewed %#v, want %#v", got, tc.want)
			}
		})
	}
}
