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
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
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

// fillOneByOne is how versions up to 1.2.0 filled a chunk.
func fillOneByOne(t *testing.T, manifests []json.RawMessage, limit int) int {
	t.Helper()
	for count := 1; count <= len(manifests); count++ {
		payload, err := Compress(Join(manifests[:count]))
		if err != nil {
			t.Fatal(err)
		}
		if len(payload) > limit {
			return max(count-1, 1)
		}
	}
	return len(manifests)
}

func TestFillKeepsTheBoundariesOfEarlierVersions(t *testing.T) {
	for seed := range int64(40) {
		r := rand.New(rand.NewSource(seed))
		limit := []int{1, 500, 3000, 20000, 60000}[r.Intn(5)]
		largest := []int{1, 300, 5000, 40000}[r.Intn(4)]
		manifests := make([]json.RawMessage, r.Intn(80))
		for i := range manifests {
			data := make([]byte, r.Intn(largest))
			if r.Intn(2) == 0 {
				r.Read(data)
			} else {
				for j := range data {
					data[j] = byte(r.Intn(3))
				}
			}
			manifest, err := json.Marshal(map[string]any{"name": fmt.Sprint("<", i, ">"), "data": data})
			if err != nil {
				t.Fatal(err)
			}
			manifests[i] = manifest
		}
		for from := 0; from < len(manifests); {
			rest := manifests[from:]
			got, err := Fill(rest, limit)
			if err != nil {
				t.Fatal(err)
			}
			if want := fillOneByOne(t, rest, limit); got != want {
				t.Fatalf("seed %d, limit %d, from %d: %d manifests, want %d", seed, limit, from, got, want)
			}
			want, err := json.Marshal(rest[:got])
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(Join(rest[:got]), want) {
				t.Fatalf("seed %d: Join differs from json.Marshal", seed)
			}
			payload, err := Compress(want)
			if err != nil {
				t.Fatal(err)
			}
			if got > 1 && len(payload) > limit {
				t.Fatalf("seed %d, from %d: %d bytes, the limit is %d", seed, from, len(payload), limit)
			}
			from += got
		}
	}
	if got, err := Fill(nil, 100); got != 0 || err != nil {
		t.Errorf("Fill(nil) = %d, %v", got, err)
	}
}

// deBruijn returns a text without repeated groups of 4 characters: gzip finds no matches in it.
func deBruijn(length int) string {
	const letters, order = 32, 4
	var text []byte
	a := make([]int, letters*order)
	var add func(t, p int)
	add = func(t, p int) {
		if t > order {
			if order%p == 0 {
				for _, letter := range a[1 : p+1] {
					text = append(text, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdef"[letter])
				}
			}
			return
		}
		a[t] = a[t-p]
		add(t+1, p)
		for j := a[t-p] + 1; j < letters; j++ {
			a[t] = j
			add(t+1, t)
		}
	}
	add(1, 1)
	return string(text[:length])
}

// The third manifest does not fit, and with the fourth one the payload is much smaller again.
func TestFillStopsAtTheFirstManifestThatDoesNotFit(t *testing.T) {
	text := deBruijn(120_000)
	var manifests []json.RawMessage
	for i, data := range []string{"", text[:80_000], text[80_000:], strings.Repeat("q", 1500)} {
		manifests = append(manifests, json.RawMessage(fmt.Sprintf(`{"kind":"Thing","name":"%d","text":"%s"}`, i, data)))
	}
	var sizes []int
	for count := range manifests {
		payload, err := Compress(Join(manifests[:count+1]))
		if err != nil {
			t.Fatal(err)
		}
		sizes = append(sizes, len(payload))
	}
	if sizes[2]-sizes[3] < 10_000 {
		t.Fatalf("payloads %v, want the last one to be much smaller", sizes)
	}
	if got, err := Fill(manifests, sizes[2]-1); got != 2 || err != nil {
		t.Errorf("Fill() = %d, %v; want 2", got, err)
	}
}

// Fill relies on how gzip divides its input. A new Go version may change that.
func TestLargestPayload(t *testing.T) {
	text, random := deBruijn(300_000), make([]byte, 300_000)
	r := rand.New(rand.NewSource(1))
	r.Read(random)
	for name, data := range map[string][]byte{
		"no matches": []byte(text), "random": random, "Base64": []byte(base64.StdEncoding.EncodeToString(random)),
		"one letter": bytes.Repeat([]byte("a"), 300_000), "mixed": append(random[:100_000:100_000], text...),
	} {
		var written countingWriter
		w := gzip.NewWriter(&written)
		for size := 0; size < len(data); {
			// The last bytes of a block and the first ones of the next are the interesting ones.
			step := 1 + r.Intn(3000)
			if left := blockBytes - size%blockBytes; left > 3 && step > left-3 {
				step = left - 3
			} else if left <= 3 || left > blockBytes-3 {
				step = 1
			}
			step = min(step, len(data)-size)
			if _, err := w.Write(data[size : size+step]); err != nil {
				t.Fatal(err)
			}
			size += step
			payload, err := Compress(data[:size])
			if err != nil {
				t.Fatal(err)
			}
			if limit := largestPayload(int(written), size); len(payload) > limit || int(written) > len(payload) {
				t.Fatalf("%s, %d bytes: the payload has %d bytes, %d are written, the bound is %d", name, size, len(payload), written, limit)
			}
		}
	}
}

// The second manifest ends next to the end of a gzip block, which the stream may not have compressed yet.
func TestFillAtTheEndOfABlock(t *testing.T) {
	text, random := deBruijn(3*blockBytes), make([]byte, 3*blockBytes)
	rand.New(rand.NewSource(1)).Read(random)
	for name, data := range map[string]string{"no matches": text, "Base64": base64.StdEncoding.EncodeToString(random)} {
		for _, blocks := range []int{1, 2} {
			for shift := -3; shift <= 3; shift++ {
				first := json.RawMessage(`{"text":""}`)
				length := blocks*blockBytes + shift - len("[") - len(first) - len(",") - len(`{"text":""}`)
				manifests := []json.RawMessage{first, json.RawMessage(`{"text":"` + data[:length] + `"}`), first}
				payload, err := Compress(Join(manifests[:2]))
				if err != nil {
					t.Fatal(err)
				}
				for _, limit := range []int{len(payload) - 1, len(payload), len(payload) + 1} {
					got, err := Fill(manifests, limit)
					if want := fillOneByOne(t, manifests, limit); got != want || err != nil {
						t.Errorf("%s, %d blocks%+d, limit %d: Fill() = %d, %v; want %d", name, blocks, shift, limit, got, err, want)
					}
				}
			}
		}
	}
}
