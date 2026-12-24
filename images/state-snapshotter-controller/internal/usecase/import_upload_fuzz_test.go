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
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"testing"

	"github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/pkg/manifestchunk"
)

func FuzzValidateUploadPayload(f *testing.F) {
	// Seed 1: valid upload payload with manifests and direct childRefs.
	f.Add([]byte(`{"manifests":[{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"cm1","namespace":"default"}}],"childRefs":[{"apiVersion":"snapshot.storage.k8s.io/v1","kind":"VolumeSnapshot","name":"vs-1"}]}`))
	// Seed 2: valid leaf upload with empty manifests array and no childRefs.
	f.Add([]byte(`{"manifests":[],"childRefs":[]}`))
	// Seed 3: boundary invalid shapes (null manifests, object instead of array, incomplete childRef).
	f.Add([]byte(`{"manifests":null}`))
	f.Add([]byte(`{"manifests":{"kind":"ConfigMap"}}`))
	f.Add([]byte(`{"manifests":[],"childRefs":[{"apiVersion":"v1","kind":"","name":"x"}]}`))
	// Seed 4: malformed JSON.
	f.Add([]byte(`{"manifests":[`))

	f.Fuzz(func(t *testing.T, body []byte) {
		if len(body) > 64*1024 {
			return
		}

		var payload ManifestsAndChildrenUpload
		if err := json.Unmarshal(body, &payload); err != nil {
			return
		}

		validatedManifests, manifestsErr := validateUploadManifests(payload.Manifests)
		childRefsErr := validateUploadChildRefs(payload.ChildRefs)

		if childRefsErr == nil {
			for i, ref := range payload.ChildRefs {
				if ref.APIVersion == "" || ref.Kind == "" || ref.Name == "" {
					t.Fatalf("validateUploadChildRefs accepted incomplete ref[%d]: %+v", i, ref)
				}
			}
		}

		if manifestsErr != nil {
			return
		}

		var objects []json.RawMessage
		if err := json.Unmarshal(validatedManifests, &objects); err != nil {
			t.Fatalf("validated manifests failed JSON array unmarshal: %v", err)
		}
		if len(objects) > 64 {
			return
		}

		groups := groupObjectsBySize(objects)
		for idx, group := range groups {
			groupJSON, err := json.Marshal(group)
			if err != nil {
				t.Fatalf("marshal group %d failed: %v", idx, err)
			}
			gz, err := manifestchunk.Compress(groupJSON)
			if err != nil {
				t.Fatalf("gzipBytes group %d failed: %v", idx, err)
			}
			sum := sha256.Sum256(gz)
			checksum := hex.EncodeToString(sum[:])
			encoded := base64.StdEncoding.EncodeToString(gz)

			decoded, err := decodeReconstructedChunk(encoded, checksum, "fuzz-chunk")
			if err == nil && len(decoded) != len(group) {
				t.Fatalf("decoded object count mismatch: got %d want %d", len(decoded), len(group))
			}
		}
	})
}
