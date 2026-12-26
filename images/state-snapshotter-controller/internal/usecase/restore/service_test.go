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
	"errors"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/deckhouse/state-snapshotter/pkg/snapshotsdk/restoreapi"
)

func TestMarshalObjects_Duplicate(t *testing.T) {
	obj := unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]interface{}{
			"name":      "cm-1",
			"namespace": "default",
		},
	}}

	_, err := encodeOutput(restoreapi.ReadableObjects{Objects: []unstructured.Unstructured{obj, obj}}, Options{})
	if err == nil {
		t.Fatal("expected duplicate error")
	}
	if !errors.Is(err, ErrContractViolation) {
		t.Fatalf("expected ErrContractViolation, got %v", err)
	}
}

// Without unreadable=omit the caller's rights decide first, so that a duplicate among the readable objects does
// not turn the refusal into a 409.
func TestEncodeOutput_RefusalComesBeforeDuplicates(t *testing.T) {
	obj := unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]interface{}{"name": "a", "namespace": "ns"}}}
	output := restoreapi.ReadableObjects{Objects: []unstructured.Unstructured{obj, obj}, UnreadableKinds: []schema.GroupKind{{Kind: "Secret"}}}

	var refused *restoreapi.UnreadableKindsError
	if _, err := encodeOutput(output, Options{}); !errors.As(err, &refused) {
		t.Errorf("got %v, want a refusal for the unreadable kind", err)
	}
	if _, err := encodeOutput(output, Options{OmitUnreadable: true}); !errors.Is(err, ErrContractViolation) {
		t.Errorf("got %v when omitting, want ErrContractViolation", err)
	}
}
