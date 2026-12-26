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

package restoreapi

import (
	"errors"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/deckhouse/state-snapshotter/pkg/snapshotsdk/transform"
)

// The bodies are the wire contract, so they are compared as text.
func TestEncodeOutput(t *testing.T) {
	object := unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "ConfigMap"}}
	full := ReadableObjects{Objects: []unstructured.Unstructured{object}}
	partial := ReadableObjects{Objects: full.Objects, UnreadableKinds: []schema.GroupKind{{Group: "rbac.authorization.k8s.io", Kind: "Role"}, {Kind: "Secret"}}}
	const item = `{"apiVersion":"v1","kind":"ConfigMap"}`

	for _, tc := range []struct {
		name   string
		output ReadableObjects
		omit   bool
		want   string
	}{
		{name: "array", output: full, want: `[` + item + `]`},
		{name: "empty array", want: `[]`},
		{name: "complete", output: full, omit: true, want: `{"kind":"RestoreManifests","complete":true,"omitted":[],"items":[` + item + `]}`},
		{name: "partial", output: partial, omit: true, want: `{"kind":"RestoreManifests","complete":false,"omitted":[{"group":"rbac.authorization.k8s.io","kind":"Role"},{"group":"","kind":"Secret"}],"items":[` + item + `]}`},
		{name: "nothing readable", output: ReadableObjects{UnreadableKinds: []schema.GroupKind{{Kind: "Secret"}}}, omit: true, want: `{"kind":"RestoreManifests","complete":false,"omitted":[{"group":"","kind":"Secret"}],"items":[]}`},
		{name: "empty snapshot", omit: true, want: `{"kind":"RestoreManifests","complete":true,"omitted":[],"items":[]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := EncodeOutput(tc.output, transform.Options{OmitUnreadable: tc.omit})
			if err != nil || string(got) != tc.want {
				t.Fatalf("got %s, %v, want %s", got, err, tc.want)
			}
		})
	}

	var refused *UnreadableKindsError
	if got, err := EncodeOutput(partial, transform.Options{}); !errors.As(err, &refused) || got != nil {
		t.Fatalf("a partial output without the parameter: got %s, %v, want a refusal", got, err)
	}
}
