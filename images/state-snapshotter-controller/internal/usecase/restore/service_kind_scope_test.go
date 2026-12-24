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

package restore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/deckhouse/sds-common-lib/logger"
	storagev1alpha1 "github.com/deckhouse/state-snapshotter/api/storage/v1alpha1"
	ssv1alpha1 "github.com/deckhouse/state-snapshotter/api/v1alpha1"
	"github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/internal/usecase"
	"github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/pkg/namespacemanifest"
)

// testKindScopes serves every kind as a namespaced one, except the few the scope tests are about.
func testKindScopes() usecase.KindScopeLookup {
	return func(_ context.Context, gvk schema.GroupVersionKind) (usecase.KindScope, error) {
		switch {
		case gvk.Kind == "Namespace" || gvk.Kind == "VolumeSnapshotContent" || strings.HasPrefix(gvk.Kind, "Cluster"):
			return usecase.KindClusterScoped, nil
		case gvk.Group == "absent.io":
			return usecase.KindUnknown, nil
		case gvk.Group == "broken.io":
			return usecase.KindUnknown, errors.New("discovery is down")
		}
		return usecase.KindNamespaced, nil
	}
}

func manifest(apiVersion, kind, name, namespace string) map[string]interface{} {
	metadata := map[string]interface{}{"name": name}
	if namespace != "" {
		metadata["namespace"] = namespace
	}
	return map[string]interface{}{"apiVersion": apiVersion, "kind": kind, "metadata": metadata}
}

const rbacV1 = "rbac.authorization.k8s.io/v1"

// TestRestore_DropsClusterScoped covers archives stored before uploads were checked, on both ways objects
// reach the output: compiled here and returned by another module, which sets a namespace on every object.
func TestRestore_DropsClusterScoped(t *testing.T) {
	list := manifest("v1", "ConfigMap", "list", "captured")
	list["items"] = []interface{}{manifest(rbacV1, "ClusterRoleBinding", "hidden", "")}
	bad := []map[string]interface{}{
		manifest("v1", "Namespace", "ns-extra", ""),
		manifest("v1", "Namespace", "ns-placed", "captured"),
		manifest(rbacV1, "ClusterRoleBinding", "crb-plain", ""),
		manifest(rbacV1, "ClusterRoleBinding", "crb-placed", "captured"),
		list,
		manifest("snapshot.storage.k8s.io/v1", "VolumeSnapshotContent", "machinery", "captured"),
	}
	dropped := []string{"machinery", "ns-extra", "ns-placed", "crb-plain", "crb-placed", "list"}

	for _, from := range []string{"own", "delegated"} {
		t.Run(from, func(t *testing.T) {
			own := []map[string]interface{}{manifest("v1", "Namespace", "ns-captured", ""), cmManifest("config")}
			delegate := &recordingDelegate{byName: map[string][]map[string]interface{}{
				"disk-snap": {manifest(demoGroupV, "DemoVirtualDisk", "disk", "")},
			}}
			if from == "own" {
				own = append(own, bad...)
			} else {
				delegate.byName["disk-snap"] = append(delegate.byName["disk-snap"], bad...)
			}
			svc := newServiceWithDelegate(t, materializeRoot(t, own, nil, []domainChild{{kind: "DemoVirtualDiskSnapshot", name: "disk-snap"}}, false), delegate)
			var buf bytes.Buffer
			log, err := logger.NewLoggerToWriter(&buf, "2")
			if err != nil {
				t.Fatal(err)
			}
			svc.log = log

			out, err := svc.BuildManifestsWithDataRestoration(context.Background(), Options{SnapshotName: "app", SnapshotNamespace: "source-ns"})
			if err != nil {
				t.Fatalf("such an archive must still be restorable: %v", err)
			}
			objects := decodeObjects(t, out)
			if len(objects) != 2 || !hasObj(objects, "ConfigMap", "config") || !hasObj(objects, "DemoVirtualDisk", "disk") {
				t.Fatalf("want only the ConfigMap and the disk, got %v", objects)
			}
			for _, name := range dropped {
				if strings.Count(buf.String(), `"`+name+`"`) != 1 {
					t.Errorf("dropping %s must be logged once, log:\n%s", name, buf.String())
				}
			}
			if strings.Contains(buf.String(), "ns-captured") {
				t.Errorf("the captured Namespace is expected and must not be logged:\n%s", buf.String())
			}
		})
	}
}

// TestRestore_UncheckedKinds pins that an object whose scope is not known is never emitted, and that a
// kind the cluster does not serve and a failed discovery are told apart.
func TestRestore_UncheckedKinds(t *testing.T) {
	for _, tc := range []struct {
		apiVersion string
		want       error
		message    []string
	}{
		{"absent.io/v1", ErrNotReady, []string{"Widget", "absent.io/v1", `"w"`}},
		{"broken.io/v1", ErrUnavailable, []string{"Widget", "discovery is down"}},
	} {
		for _, from := range []string{"own", "delegated"} {
			t.Run(tc.apiVersion+"/"+from, func(t *testing.T) {
				own := []map[string]interface{}{cmManifest("config")}
				delegate := &recordingDelegate{byName: map[string][]map[string]interface{}{}}
				widget := manifest(tc.apiVersion, "Widget", "w", "captured")
				node := "Snapshot source-ns/app"
				if from == "own" {
					own = append(own, widget)
				} else {
					delegate.byName["disk-snap"] = []map[string]interface{}{widget}
					node = "DemoVirtualDiskSnapshot source-ns/disk-snap"
				}
				svc := newServiceWithDelegate(t, materializeRoot(t, own, nil, []domainChild{{kind: "DemoVirtualDiskSnapshot", name: "disk-snap"}}, false), delegate)
				_, err := svc.BuildManifestsWithDataRestoration(context.Background(), Options{SnapshotName: "app", SnapshotNamespace: "source-ns"})
				if !errors.Is(err, tc.want) {
					t.Fatalf("got %v, want %v", err, tc.want)
				}
				for _, want := range append(tc.message, node) {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("message %q must contain %q", err, want)
					}
				}
			})
		}
	}
}

// scopeTree is a root Snapshot "app" with one delegated child "vm-snap", which has the child "disk-snap".
// Each of the three nodes is captured or imported on its own.
type scopeTree struct {
	rootCaptured, vmCaptured, diskCaptured bool
	own, delegated                         []map[string]interface{}
	// change is applied to the cluster after the delegate has answered for the given time.
	change      func(t *testing.T, cl client.Client)
	changeAfter int
}

func originLabels(captured bool) map[string]string {
	if captured {
		return map[string]string{namespacemanifest.SourceRequestLabelKey: "mcr"}
	}
	return map[string]string{usecase.ReconstructedManifestCheckpointLabelKey: "true"}
}

// demoNode is a domain snapshot with its content and checkpoint, linked as the controller links them.
func demoNode(kind, name, uid string, captured bool, children ...storagev1alpha1.SnapshotChildRef) []client.Object {
	contentName, mcp := name+"-content-"+uid, "mcp-"+name+"-"+uid
	objs := materializeMCP(mcp, nil)
	for _, obj := range objs {
		if cp, ok := obj.(*ssv1alpha1.ManifestCheckpoint); ok {
			cp.Labels = originLabels(captured)
		}
	}
	content := diskSnapBoundContent(contentName, mcp, name)
	content.UID = types.UID("content-" + uid)
	content.Spec.SnapshotRef.Kind = kind
	content.Spec.SnapshotRef.UID = types.UID(uid)

	refs := make([]interface{}, 0, len(children))
	for _, c := range children {
		refs = append(refs, map[string]interface{}{"apiVersion": c.APIVersion, "kind": c.Kind, "name": c.Name})
	}
	return append(objs, content, &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": demoGroupV, "kind": kind,
		"metadata": map[string]interface{}{"name": name, "namespace": "source-ns", "uid": uid},
		"status":   map[string]interface{}{"boundSnapshotContentName": contentName, "childrenSnapshotRefs": refs},
	}})
}

// replaceNode deletes the snapshot and creates another one under its name.
func replaceNode(t *testing.T, cl client.Client, objs []client.Object) {
	t.Helper()
	for _, obj := range objs {
		if u, ok := obj.(*unstructured.Unstructured); ok {
			if err := cl.Delete(context.Background(), u.DeepCopy()); err != nil {
				t.Fatal(err)
			}
		}
		if err := cl.Create(context.Background(), obj); err != nil {
			t.Fatal(err)
		}
	}
}

// changingDelegate runs change after the given number of answers.
type changingDelegate struct {
	recordingDelegate
	after  int
	change func()
}

func (d *changingDelegate) RestoreDomainSubtree(ctx context.Context, gvk schema.GroupVersionKind, namespace, name string) ([]unstructured.Unstructured, error) {
	out, err := d.recordingDelegate.RestoreDomainSubtree(ctx, gvk, namespace, name)
	if d.change != nil && len(d.calls) == d.after {
		d.change()
	}
	return out, err
}

func (tree scopeTree) restore(t *testing.T) (objects []map[string]interface{}, log string, err error) {
	t.Helper()
	objs := materializeRoot(t, append([]map[string]interface{}{cmManifest("config")}, tree.own...), nil,
		[]domainChild{{kind: "DemoVirtualMachineSnapshot", name: "vm-snap"}}, false)
	for _, obj := range objs {
		if cp, ok := obj.(*ssv1alpha1.ManifestCheckpoint); ok {
			cp.Labels = originLabels(tree.rootCaptured)
		}
	}
	objs = append(objs, demoNode("DemoVirtualMachineSnapshot", "vm-snap", "vm-1", tree.vmCaptured,
		storagev1alpha1.SnapshotChildRef{APIVersion: demoGroupV, Kind: "DemoVirtualDiskSnapshot", Name: "disk-snap"})...)
	objs = append(objs, demoNode("DemoVirtualDiskSnapshot", "disk-snap", "disk-1", tree.diskCaptured)...)

	delegate := &changingDelegate{after: tree.changeAfter}
	delegate.byName = map[string][]map[string]interface{}{"vm-snap": tree.delegated}
	svc := newServiceWithDelegate(t, objs, delegate)
	if tree.change != nil {
		delegate.change = func() { tree.change(t, svc.kubeClient) }
	}
	var buf bytes.Buffer
	if svc.log, err = logger.NewLoggerToWriter(&buf, "2"); err != nil {
		t.Fatal(err)
	}
	out, err := svc.BuildManifestsWithDataRestoration(context.Background(), Options{SnapshotName: "app", SnapshotNamespace: "source-ns"})
	if err != nil {
		return nil, buf.String(), err
	}
	return decodeObjects(t, out), buf.String(), nil
}

// TestRestore_OriginBelongsToTheAnswer pins that the answer of another module is trusted only while the nodes
// it was compiled from stay the captured ones that were checked.
func TestRestore_OriginBelongsToTheAnswer(t *testing.T) {
	recreate := func(kind, name string, captured bool) func(*testing.T, client.Client) {
		return func(t *testing.T, cl client.Client) { replaceNode(t, cl, demoNode(kind, name, name+"-2", captured)) }
	}
	remove := func(obj client.Object) func(*testing.T, client.Client) {
		return func(t *testing.T, cl client.Client) {
			if err := cl.Delete(context.Background(), obj); err != nil {
				t.Fatal(err)
			}
		}
	}
	content := func(name string) client.Object {
		return &storagev1alpha1.SnapshotContent{ObjectMeta: metav1.ObjectMeta{Name: name}}
	}
	for _, tc := range []struct {
		name   string
		after  int
		change func(*testing.T, client.Client)
		strict bool
	}{
		{name: "nothing changes"},
		{name: "recreated as imported before the check", after: 1, change: recreate("DemoVirtualMachineSnapshot", "vm-snap", false), strict: true},
		{name: "recreated as imported during the check", after: 2, change: recreate("DemoVirtualMachineSnapshot", "vm-snap", false), strict: true},
		{name: "recreated as captured during the check", after: 2, change: recreate("DemoVirtualDiskSnapshot", "disk-snap", true), strict: true},
		{name: "recreated as captured before the check", after: 1, change: recreate("DemoVirtualDiskSnapshot", "disk-snap", true)},
		{name: "deep content is gone", after: 1, change: remove(content("disk-snap-content-disk-1")), strict: true},
		{name: "bound to the content of another snapshot", after: 1, strict: true, change: func(t *testing.T, cl client.Client) {
			disk := demoNode("DemoVirtualDiskSnapshot", "disk-snap", "disk-3", true)
			vm := disk[len(disk)-1].(*unstructured.Unstructured)
			if err := unstructured.SetNestedField(vm.Object, "vm-snap-content-vm-1", "status", "boundSnapshotContentName"); err != nil {
				t.Fatal(err)
			}
			replaceNode(t, cl, disk)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			objects, log, err := scopeTree{
				rootCaptured: true, vmCaptured: true, diskCaptured: true, change: tc.change, changeAfter: tc.after,
				delegated: []map[string]interface{}{manifest("absent.io/v1", "Widget", "w", "captured")},
			}.restore(t)
			if tc.strict {
				if !errors.Is(err, ErrNotReady) {
					t.Fatalf("got %v, %v, want ErrNotReady", objects, err)
				}
				return
			}
			if err != nil || !hasObj(objects, "Widget", "w") {
				t.Fatalf("must be emitted, got %v, %v, log:\n%s", objects, err, log)
			}
		})
	}
}

// typedList has one item without apiVersion and kind, as a client gets it from the API server.
func typedList(apiVersion, kind string) map[string]interface{} {
	obj := manifest(apiVersion, kind, "l", "captured")
	obj["items"] = []interface{}{map[string]interface{}{"metadata": map[string]interface{}{"name": "x"}}}
	return obj
}

// TestItemKind_MatchesDecoder compares the kinds the check sees with the ones the standard decoder, which
// clients apply lists with, gives to the items.
func TestItemKind_MatchesDecoder(t *testing.T) {
	object := func(fields map[string]interface{}) map[string]interface{} {
		fields["metadata"] = map[string]interface{}{"name": "x"}
		return fields
	}
	for _, listKind := range []string{"ClusterRoleBindingList", "List"} {
		list := manifest(rbacV1, listKind, "l", "")
		list["items"] = []interface{}{object(map[string]interface{}{"apiVersion": "v1", "kind": "Secret"})}
		if listKind != "List" {
			list["items"] = append(list["items"].([]interface{}), object(map[string]interface{}{}))
		}
		raw, err := json.Marshal(list)
		if err != nil {
			t.Fatal(err)
		}
		decoded := &unstructured.UnstructuredList{}
		if err := decoded.UnmarshalJSON(raw); err != nil {
			t.Fatal(err)
		}
		for i, item := range list["items"].([]interface{}) {
			gvk, ok := itemKind(&unstructured.Unstructured{Object: list}, &unstructured.Unstructured{Object: item.(map[string]interface{})})
			if want := decoded.Items[i].GroupVersionKind(); !ok || gvk != want {
				t.Errorf("%s item %d: got %v, %t, the decoder gives %v", listKind, i, gvk, ok, want)
			}
		}
	}
}

// TestRestore_CapturedItems pins that a captured object with items is kept unless a client that applies it as
// a list would get an object of a cluster-scoped kind out of it.
func TestRestore_CapturedItems(t *testing.T) {
	list := func(kind string, items ...interface{}) map[string]interface{} {
		obj := manifest("v1", kind, "l", "captured")
		obj["items"] = items
		return obj
	}
	crb := manifest(rbacV1, "ClusterRoleBinding", "hidden", "")
	for _, tc := range []struct {
		name         string
		obj          map[string]interface{}
		kept, logged bool
	}{
		{name: "plain data", obj: list("ConfigMap", "a", map[string]interface{}{"k": "v"}), kept: true},
		{name: "namespaced objects", obj: list("ConfigMap", manifest("v1", "Secret", "s", "")), kept: true},
		{name: "unknown kind", obj: list("ConfigMap", manifest("absent.io/v1", "Widget", "w", "")), kept: true, logged: true},
		{name: "cluster-scoped", obj: list("ConfigMap", manifest("absent.io/v1", "Widget", "w", ""), crb), logged: true},
		{name: "cluster-scoped in a nested list", obj: list("ConfigMap", list("ConfigMap", crb)), logged: true},
		{name: "references", obj: list("ConfigMap", map[string]interface{}{"apiVersion": "v1", "kind": "Namespace", "name": "x"}), kept: true},
		{name: "typed list of a cluster-scoped kind", obj: typedList(rbacV1, "ClusterRoleBindingList"), logged: true},
		{name: "typed list of a namespaced kind", obj: typedList("served.io/v1", "WidgetList"), kept: true},
		{name: "typed list inside an object", obj: list("ConfigMap", typedList(rbacV1, "ClusterRoleBindingList")), logged: true},
		{name: "no apiVersion", obj: list("ConfigMap", map[string]interface{}{"kind": "ClusterRoleBinding", "metadata": map[string]interface{}{"name": "x"}}), kept: true},
		{name: "no kind", obj: list("ConfigMap", map[string]interface{}{"apiVersion": rbacV1, "metadata": map[string]interface{}{"name": "x"}}), kept: true},
		{name: "cluster-scoped in a list without metadata", obj: list("ConfigMap", map[string]interface{}{"apiVersion": "v1", "kind": "List", "items": []interface{}{crb}}), logged: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			objects, log, err := scopeTree{rootCaptured: true, own: []map[string]interface{}{tc.obj}}.restore(t)
			if err != nil {
				t.Fatal(err)
			}
			kind := (&unstructured.Unstructured{Object: tc.obj}).GetKind()
			if hasObj(objects, kind, "l") != tc.kept {
				t.Errorf("kept = %t, want %t", !tc.kept, tc.kept)
			}
			if strings.Contains(log, `"l"`) != tc.logged {
				t.Errorf("logged = %t, want %t, log:\n%s", !tc.logged, tc.logged, log)
			}
		})
	}
}

// TestRestore_CapturedAndImported pins that the strict rules apply to uploaded manifests only, and that the
// decision is made for each node: by its own checkpoint, or by all checkpoints of a delegated subtree.
func TestRestore_CapturedAndImported(t *testing.T) {
	unserved := manifest("absent.io/v1", "Widget", "unserved", "captured")
	undiscovered := manifest("broken.io/v1", "Widget", "undiscovered", "captured")
	withItems := manifest("v1", "ConfigMap", "with-items", "captured")
	withItems["items"] = []interface{}{map[string]interface{}{"k": "v"}}
	clusterScoped := manifest(rbacV1, "ClusterRoleBinding", "crb", "captured")

	for _, tc := range []struct {
		name            string
		root, vm, disk  bool
		ownStrict       bool
		delegatedStrict bool
	}{
		{name: "captured", root: true, vm: true, disk: true},
		{name: "imported", ownStrict: true, delegatedStrict: true},
		{name: "captured subtree in an imported root", vm: true, disk: true, ownStrict: true},
		{name: "imported subtree in a captured root", root: true, delegatedStrict: true},
		{name: "imported node deep in a captured subtree", root: true, vm: true, delegatedStrict: true},
	} {
		for _, from := range []string{"own", "delegated"} {
			strict := tc.ownStrict
			if from == "delegated" {
				strict = tc.delegatedStrict
			}
			restore := func(t *testing.T, objs ...map[string]interface{}) ([]map[string]interface{}, string, error) {
				tree := scopeTree{rootCaptured: tc.root, vmCaptured: tc.vm, diskCaptured: tc.disk}
				if from == "own" {
					tree.own = objs
				} else {
					tree.delegated = objs
				}
				return tree.restore(t)
			}
			t.Run(tc.name+"/"+from, func(t *testing.T) {
				for _, unchecked := range []struct {
					obj  map[string]interface{}
					want error
				}{{unserved, ErrNotReady}, {undiscovered, ErrUnavailable}} {
					name := (&unstructured.Unstructured{Object: unchecked.obj}).GetName()
					objects, log, err := restore(t, unchecked.obj)
					if strict {
						if !errors.Is(err, unchecked.want) {
							t.Errorf("%s: got %v, want %v", name, err, unchecked.want)
						}
						continue
					}
					if err != nil || !hasObj(objects, "Widget", name) || !hasObj(objects, "ConfigMap", "config") {
						t.Errorf("%s must be emitted, got %v, %v", name, objects, err)
					}
					if strings.Count(log, `"`+name+`"`) != 1 {
						t.Errorf("%s must be logged once, log:\n%s", name, log)
					}
				}

				objects, log, err := restore(t, withItems, clusterScoped)
				if err != nil {
					t.Fatal(err)
				}
				if hasObj(objects, "ConfigMap", "with-items") == strict {
					t.Errorf("object with items: strict=%t, got %v", strict, objects)
				}
				if strings.Contains(log, `"with-items"`) != strict {
					t.Errorf("object with items: strict=%t, log:\n%s", strict, log)
				}
				if hasObj(objects, "ClusterRoleBinding", "crb") || !strings.Contains(log, `"crb"`) {
					t.Errorf("a cluster-scoped object must be dropped and logged in both modes, got %v, log:\n%s", objects, log)
				}
			})
		}
	}
}

// TestRestore_FilterChecksOnlyTheAddressedObject pins that a kind the cluster does not serve does not get in
// the way of reading another object of the same node.
func TestRestore_FilterChecksOnlyTheAddressedObject(t *testing.T) {
	svc := newRootNodeServiceReady(t, []map[string]interface{}{
		cm("config"), manifest("absent.io/v1", "Widget", "w", "captured"), manifest("served.io/v1", "Widget", "w", "captured"), manifest(rbacV1, "ClusterRoleBinding", "crb", "captured"),
	}, nil, readyCondition())
	get := func(kind, name string) ([]byte, error) {
		return svc.BuildManifestsWithDataRestoration(context.Background(), Options{
			SnapshotName: "snap", SnapshotNamespace: "source-ns", Scope: ScopeNode, FilterKind: kind, FilterName: name,
		})
	}
	if out, err := get("ConfigMap", "config"); err != nil || len(decodeObjects(t, out)) != 1 {
		t.Fatalf("ConfigMap: %s, %v", out, err)
	}
	sameName, err := svc.BuildManifestsWithDataRestoration(context.Background(), Options{
		SnapshotName: "snap", SnapshotNamespace: "source-ns", Scope: ScopeNode, FilterKind: "Widget", FilterName: "w", FilterAPIVersion: "served.io",
	})
	if err != nil || len(decodeObjects(t, sameName)) != 1 {
		t.Fatalf("the kind of another group with the same name must not get in the way: %s, %v", sameName, err)
	}
	if _, err := get("Widget", "other"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Widget of another name: got %v, want ErrNotFound", err)
	}
	if _, err := get("Widget", "w"); !errors.Is(err, ErrNotReady) {
		t.Fatalf("Widget: got %v, want ErrNotReady", err)
	}
	if _, err := get("ClusterRoleBinding", "crb"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ClusterRoleBinding: got %v, want ErrNotFound", err)
	}
}
