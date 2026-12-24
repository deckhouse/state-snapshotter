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
package manifestchunk

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"math/rand"
	"os"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

func TestMaxDataLengthIsTheOneOfTheCRD(t *testing.T) {
	raw, err := os.ReadFile("../../../../crds/internal/state-snapshotter.deckhouse.io_manifestcheckpointcontentchunks.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var crd struct {
		Spec struct {
			Versions []struct {
				Schema struct {
					OpenAPIV3Schema struct {
						Properties map[string]struct {
							Properties map[string]struct {
								MaxLength int `json:"maxLength"`
							} `json:"properties"`
						} `json:"properties"`
					} `json:"openAPIV3Schema"`
				} `json:"schema"`
			} `json:"versions"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(raw, &crd); err != nil {
		t.Fatal(err)
	}
	if len(crd.Spec.Versions) == 0 {
		t.Fatal("the CRD has no versions")
	}
	for _, version := range crd.Spec.Versions {
		if got := version.Schema.OpenAPIV3Schema.Properties["spec"].Properties["data"].MaxLength; got != MaxDataLength {
			t.Errorf("maxLength of spec.data = %d, MaxDataLength = %d", got, MaxDataLength)
		}
	}
}

func TestTooLargeErrorNamesTheFirstObjects(t *testing.T) {
	object := func(name string) TooLargeObject {
		return TooLargeObject{Kind: "Secret", Namespace: "app", Name: name, PayloadBytes: 786433}
	}
	longest := TooLargeObject{Kind: strings.Repeat("K", 63), Namespace: strings.Repeat("s", 63), Name: strings.Repeat("n", 253), PayloadBytes: 9_999_999}
	for name, tc := range map[string]struct {
		objects []TooLargeObject
		end     string
	}{
		"one":           {[]TooLargeObject{object("one")}, ": Secret app/one (1048580 bytes)"},
		"cluster-wide":  {[]TooLargeObject{{Kind: "Namespace", Name: "app", PayloadBytes: 900000}}, ": Namespace app (1200000 bytes)"},
		"three":         {[]TooLargeObject{object("a"), object("b"), object("c")}, ", Secret app/c (1048580 bytes)"},
		"five":          {[]TooLargeObject{object("a"), object("b"), object("c"), object("d"), object("e")}, ", Secret app/c (1048580 bytes) and 2 more"},
		"longest names": {[]TooLargeObject{longest, longest, longest}, longest.Name + " (13333332 bytes) and 2 more"},
	} {
		t.Run(name, func(t *testing.T) {
			got := (&TooLargeError{Objects: tc.objects}).Error()
			if !strings.HasSuffix(got, tc.end) || !strings.Contains(got, "1048576 bytes") || len(got) > maxMessageBytes+50 {
				t.Errorf("%d bytes: %q, want it to end with %q", len(got), got, tc.end)
			}
		})
	}
}

func TestCompressToFit(t *testing.T) {
	random := make([]byte, 1000<<10)
	rand.New(rand.NewSource(1)).Read(random)
	for _, tc := range []struct {
		kib             int
		fits, isDefault bool
	}{
		{500, true, true},
		{570, true, true},
		{600, true, false},
		{760, true, false},
		{1000, false, false},
	} {
		t.Run(fmt.Sprintf("%d KiB", tc.kib), func(t *testing.T) {
			manifests := []byte(`[{"data":"` + base64.StdEncoding.EncodeToString(random[:tc.kib<<10]) + `"}]`)
			usual, err := Compress(manifests)
			if err != nil {
				t.Fatal(err)
			}
			got, err := CompressToFit(manifests)
			if err != nil {
				t.Fatal(err)
			}
			if fits := len(got) <= MaxPayloadBytes; fits != tc.fits || bytes.Equal(got, usual) != tc.isDefault {
				t.Errorf("%d bytes, %d at the default level; want it to fit: %v, to stay at the default level: %v", len(got), len(usual), tc.fits, tc.isDefault)
			}
		})
	}
}
