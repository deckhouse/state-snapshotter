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

package transform

import (
	"encoding/json"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func FuzzSanitizeForRestore(f *testing.F) {
	// Seed 1: realistic Pod with server/runtime fields and nodeName.
	f.Add([]byte(`{"apiVersion":"v1","kind":"Pod","metadata":{"name":"web","namespace":"src-ns","uid":"u1","resourceVersion":"42","ownerReferences":[{"apiVersion":"apps/v1","kind":"ReplicaSet","name":"rs","uid":"u0"}],"annotations":{"kubectl.kubernetes.io/last-applied-configuration":"{}","app":"web"}},"spec":{"nodeName":"node-1"},"status":{"phase":"Running"}}`), "src-ns", "dst-ns")
	// Seed 2: RoleBinding with same-namespace and foreign-namespace ServiceAccount subjects.
	f.Add([]byte(`{"apiVersion":"rbac.authorization.k8s.io/v1","kind":"RoleBinding","metadata":{"name":"rb","namespace":"src-ns"},"subjects":[{"kind":"ServiceAccount","name":"sa-local","namespace":"src-ns"},{"kind":"ServiceAccount","name":"sa-foreign","namespace":"other-ns"}]}`), "src-ns", "dst-ns")
	// Seed 3: Service with clusterIPs and nodePort, plus PVC with bind annotations.
	f.Add([]byte(`{"apiVersion":"v1","kind":"Service","metadata":{"name":"svc","namespace":"src-ns"},"spec":{"clusterIP":"10.0.0.1","ports":[{"port":80,"nodePort":30080}]}}`), "", "dst-ns")
	f.Add([]byte(`{"apiVersion":"v1","kind":"PersistentVolumeClaim","metadata":{"name":"data","namespace":"src-ns","annotations":{"pv.kubernetes.io/bind-completed":"yes","volume.kubernetes.io/selected-node":"n1"}},"spec":{"volumeName":"pv-1","dataSourceRef":{"kind":"VolumeSnapshot","name":"old"}}}`), "src-ns", "dst-ns")
	// Seed 4: control-plane / cluster-scoped / malformed inputs (must be dropped or ignored safely).
	f.Add([]byte(`{"apiVersion":"state-snapshotter.deckhouse.io/v1alpha1","kind":"Snapshot","metadata":{"name":"s1","namespace":"src-ns"}}`), "src-ns", "dst-ns")
	f.Add([]byte(`{"apiVersion":"rbac.authorization.k8s.io/v1","kind":"ClusterRole","metadata":{"name":"cr"}}`), "src-ns", "dst-ns")
	f.Add([]byte(`{invalid`), "src-ns", "dst-ns")

	f.Fuzz(func(t *testing.T, rawJSON []byte, sourceNS, targetNS string) {
		if len(rawJSON) > 64*1024 || len(sourceNS) > 256 || len(targetNS) > 256 {
			return
		}

		var m map[string]interface{}
		if err := json.Unmarshal(rawJSON, &m); err != nil || m == nil {
			return
		}

		obj := unstructured.Unstructured{Object: m}
		origNS := obj.GetNamespace()

		out, keep := SanitizeForRestore(obj, sourceNS, targetNS)
		if !keep {
			return
		}

		if IsControlPlaneKind(out.GetKind()) {
			t.Fatalf("control-plane kind %q was not dropped", out.GetKind())
		}
		if origNS == "" {
			t.Fatalf("cluster-scoped object (empty namespace) was not dropped")
		}
		if out.GetNamespace() != targetNS {
			t.Fatalf("namespace not rewritten: got %q want %q", out.GetNamespace(), targetNS)
		}
		if _, hasStatus := out.Object["status"]; hasStatus {
			t.Fatalf("status field survived sanitization")
		}
		if out.GetUID() != "" {
			t.Fatalf("metadata.uid survived sanitization: %q", out.GetUID())
		}
		if len(out.GetOwnerReferences()) != 0 {
			t.Fatalf("metadata.ownerReferences survived sanitization")
		}
		if obj.GetNamespace() != origNS {
			t.Fatalf("input object namespace was mutated: got %q want %q", obj.GetNamespace(), origNS)
		}

		// Exercise single-object filtering on the sanitized output.
		_, _ = FilterSingleObject([]unstructured.Unstructured{out}, Options{
			Scope:            ScopeNode,
			FilterKind:       out.GetKind(),
			FilterName:       out.GetName(),
			FilterAPIVersion: out.GetAPIVersion(),
		}, "ns/snap")
	})
}
