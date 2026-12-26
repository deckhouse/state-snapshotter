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

package manifestcapture

import (
	"bytes"
	"compress/gzip"
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"reflect"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/deckhouse/state-snapshotter/api/names"
	storagev1alpha1 "github.com/deckhouse/state-snapshotter/api/v1alpha1"
	"github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/pkg/config"
	"github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/pkg/manifestchunk"
)

// The objects and the chunks that createChunks of v1.2.0 has made of them with the limit of earlierLimit bytes.
//
//go:embed testdata/chunks-v1.2.0.json
var earlierCaptureJSON []byte

const earlierLimit = 3000

type earlierCapture struct {
	Objects []unstructured.Unstructured                          `json:"objects"`
	Infos   []storagev1alpha1.ChunkInfo                          `json:"infos"`
	Chunks  []storagev1alpha1.ManifestCheckpointContentChunkSpec `json:"chunks"`
}

func loadEarlierCapture(t *testing.T) earlierCapture {
	t.Helper()
	var capture earlierCapture
	if err := json.Unmarshal(earlierCaptureJSON, &capture); err != nil {
		t.Fatal(err)
	}
	if len(capture.Chunks) != 4 || len(capture.Objects) != 60 {
		t.Fatalf("%d chunks, %d objects", len(capture.Chunks), len(capture.Objects))
	}
	return capture
}

func storeChunks(t *testing.T, cl ctrlclient.Client, specs []storagev1alpha1.ManifestCheckpointContentChunkSpec) {
	t.Helper()
	for i, spec := range specs {
		chunk := &storagev1alpha1.ManifestCheckpointContentChunk{Spec: spec}
		chunk.Name = names.ChunkName("uid", i)
		if err := cl.Create(context.Background(), chunk); err != nil {
			t.Fatal(err)
		}
	}
}

// checkCapture checks that the chunks hold exactly the objects, in their order, and agree with infos.
func checkCapture(t *testing.T, r *ManifestCheckpointController, cl ctrlclient.Client, objects []unstructured.Unstructured, infos []storagev1alpha1.ChunkInfo) {
	t.Helper()
	var held []json.RawMessage
	for i, info := range infos {
		chunk := &storagev1alpha1.ManifestCheckpointContentChunk{}
		if err := cl.Get(context.Background(), ctrlclient.ObjectKey{Name: info.Name}, chunk); err != nil {
			t.Fatal(err)
		}
		manifests, size, err := decodeStoredChunk(chunk)
		if err != nil {
			t.Fatal(err)
		}
		if want := (storagev1alpha1.ChunkInfo{Name: names.ChunkName("uid", i), Index: chunk.Spec.Index, ObjectsCount: len(manifests), SizeBytes: size, Checksum: chunk.Spec.Checksum}); info != want || info.Index != i {
			t.Fatalf("chunk %d: info %+v, want %+v", i, info, want)
		}
		if len(chunk.Spec.Data) > manifestchunk.MaxDataLength {
			t.Fatalf("chunk %d has %d characters of data", i, len(chunk.Spec.Data))
		}
		held = append(held, manifests...)
	}
	want, err := r.marshalObjects(objects)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(manifestchunk.Join(held), manifestchunk.Join(want)) {
		t.Fatal("the chunks do not hold the objects in their order")
	}
	if stored := storedChunks(t, cl); len(stored) != len(infos) {
		t.Fatalf("%d chunks are stored, %d are listed", len(stored), len(infos))
	}
}

func TestCaptureStartedByAnEarlierVersionIsContinued(t *testing.T) {
	earlier := loadEarlierCapture(t)
	for stored := range len(earlier.Chunks) + 1 {
		// With another limit the new boundaries differ from the stored ones.
		for _, limit := range []int64{earlierLimit, 1500, config.DefaultMaxChunkSizeBytes} {
			t.Run(fmt.Sprintf("%d chunks, limit %d", stored, limit), func(t *testing.T) {
				r, cl := chunkLimitController(t, limit, interceptor.Funcs{})
				storeChunks(t, cl, earlier.Chunks[:stored])
				infos, err := r.createChunks(context.Background(), "cp", "uid", earlier.Objects)
				if err != nil {
					t.Fatal(err)
				}
				checkCapture(t, r, cl, earlier.Objects, infos)
				same := stored
				if limit == earlierLimit {
					same = len(earlier.Infos)
				}
				if len(infos) < same || !slices.Equal(infos[:same], earlier.Infos[:same]) || limit == earlierLimit && len(infos) != same {
					t.Errorf("chunks %+v, want the first %d as in the earlier version: %+v", infos, same, earlier.Infos)
				}
			})
		}
	}
}

// The controller may get chunks but not list them, so a read through the cache waits forever for its informer.
func TestStoredChunksAreReadPastTheCache(t *testing.T) {
	earlier := loadEarlierCapture(t)
	r, cl := chunkLimitController(t, earlierLimit, interceptor.Funcs{})
	storeChunks(t, cl, earlier.Chunks[:2])
	withWatch, ok := cl.(ctrlclient.WithWatch)
	if !ok {
		t.Fatalf("%T cannot be wrapped", cl)
	}
	r.Client = interceptor.NewClient(withWatch, interceptor.Funcs{
		Get: func(ctx context.Context, c ctrlclient.WithWatch, key ctrlclient.ObjectKey, obj ctrlclient.Object, opts ...ctrlclient.GetOption) error {
			if _, ok := obj.(*storagev1alpha1.ManifestCheckpointContentChunk); ok {
				t.Errorf("chunk %s is read through the cache", key.Name)
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	infos, err := r.createChunks(context.Background(), "cp", "uid", earlier.Objects)
	if err != nil {
		t.Fatal(err)
	}
	checkCapture(t, r, cl, earlier.Objects, infos)
}

// The same manifests compressed by another gzip version have another checksum.
func TestChunkOfAnotherGzipVersionIsKept(t *testing.T) {
	earlier := loadEarlierCapture(t)
	manifests, _, err := decodeStoredChunk(&storagev1alpha1.ManifestCheckpointContentChunk{Spec: earlier.Chunks[0]})
	if err != nil {
		t.Fatal(err)
	}
	var payload bytes.Buffer
	w, err := gzip.NewWriterLevel(&payload, gzip.BestSpeed)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(manifestchunk.Join(manifests)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	other := earlier.Chunks[0]
	other.Data, other.Checksum = base64.StdEncoding.EncodeToString(payload.Bytes()), payloadChecksum(payload.Bytes())
	if other.Checksum == earlier.Chunks[0].Checksum {
		t.Fatal("the payload is the same")
	}

	r, cl := chunkLimitController(t, earlierLimit, interceptor.Funcs{})
	storeChunks(t, cl, []storagev1alpha1.ManifestCheckpointContentChunkSpec{other})
	infos, err := r.createChunks(context.Background(), "cp", "uid", earlier.Objects)
	if err != nil {
		t.Fatal(err)
	}
	checkCapture(t, r, cl, earlier.Objects, infos)
	if infos[0].Checksum != other.Checksum {
		t.Error("the stored chunk is not kept")
	}
}

func TestStoredChunksWithOtherContentFailTheCapture(t *testing.T) {
	type change func(capture *earlierCapture)
	emptyChunk := func(t *testing.T) storagev1alpha1.ManifestCheckpointContentChunkSpec {
		r, cl := chunkLimitController(t, earlierLimit, interceptor.Funcs{})
		if _, err := r.createChunks(context.Background(), "cp", "uid", nil); err != nil {
			t.Fatal(err)
		}
		return storedChunks(t, cl)[0].Spec
	}
	for name, tc := range map[string]struct {
		change change
		want   string
	}{
		"object changed": {func(c *earlierCapture) { c.Objects[20].SetResourceVersion("2") }, "holds other manifests"},
		"object removed": {func(c *earlierCapture) { c.Objects = slices.Delete(c.Objects, 3, 4) }, "holds other manifests"},
		"object added": {func(c *earlierCapture) {
			c.Objects = slices.Insert(c.Objects, 0, *c.Objects[0].DeepCopy())
		}, "holds other manifests"},
		"fewer objects than stored": {func(c *earlierCapture) { c.Objects = c.Objects[:20] }, "holds other manifests"},
		"objects end at a boundary": {func(c *earlierCapture) { c.Objects = c.Objects[:c.Infos[0].ObjectsCount] }, "holds other manifests"},
		"no objects":                {func(c *earlierCapture) { c.Objects = nil }, "holds other manifests"},
		"empty chunk": {func(c *earlierCapture) {
			c.Chunks = []storagev1alpha1.ManifestCheckpointContentChunkSpec{emptyChunk(t)}
		}, "holds other manifests"},
		"wrong checksum":   {func(c *earlierCapture) { c.Chunks[1].Checksum = c.Chunks[0].Checksum }, "checksum mismatch"},
		"wrong count":      {func(c *earlierCapture) { c.Chunks[1].ObjectsCount++ }, "is damaged"},
		"not Base64":       {func(c *earlierCapture) { c.Chunks[1].Data = "?" }, "is damaged"},
		"other checkpoint": {func(c *earlierCapture) { c.Chunks[1].CheckpointName = "other" }, "belongs to checkpoint other"},
		"other index":      {func(c *earlierCapture) { c.Chunks[1].Index = 2 }, "with index 2"},
		"object too large": {func(c *earlierCapture) { c.Objects[20] = secretOf("grown", 1_100_000) }, "Secret app/grown"},
	} {
		t.Run(name, func(t *testing.T) {
			capture := loadEarlierCapture(t)
			capture.Chunks = capture.Chunks[:2]
			tc.change(&capture)
			r, cl := chunkLimitController(t, earlierLimit, interceptor.Funcs{})
			storeChunks(t, cl, capture.Chunks)
			before := storedChunks(t, cl)
			infos, err := r.createChunks(context.Background(), "cp", "uid", capture.Objects)
			if err == nil || !isTerminalCaptureError(err) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("createChunks() = %d chunks, %v; want a terminal error with %q", len(infos), err, tc.want)
			}
			if !reflect.DeepEqual(storedChunks(t, cl), before) {
				t.Error("the stored chunks have changed")
			}
		})
	}
}

// randomObjects returns objects of very different sizes; some do not compress, and some need a chunk of their own.
func randomObjects(r *rand.Rand) []unstructured.Unstructured {
	objects := make([]unstructured.Unstructured, r.Intn(40))
	for i := range objects {
		size := r.Intn(8000)
		if r.Intn(15) == 0 {
			size = 20_000 + r.Intn(880_000)
		}
		data := strings.Repeat(fmt.Sprintf("line %d\n", r.Intn(1000)), size/8)
		if r.Intn(2) == 0 {
			start := r.Intn(50_000)
			data = randomText[start : start+size]
		}
		objects[i] = unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "v1", "kind": "ConfigMap",
			"metadata": map[string]interface{}{"name": fmt.Sprintf("cm-%03d", i), "namespace": "app"},
			"data":     map[string]interface{}{"text": data},
		}}
	}
	return objects
}

var randomText = incompressible(1_000_000)

func TestInterruptedCaptureGivesTheSameChunks(t *testing.T) {
	ctx := context.Background()
	for seed := range int64(15) {
		random := rand.New(rand.NewSource(seed))
		objects := randomObjects(random)
		limit := []int64{1, 20_000, 200_000, config.DefaultMaxChunkSizeBytes, 5_000_000}[random.Intn(5)]
		whole, cl := chunkLimitController(t, limit, interceptor.Funcs{})
		want, err := whole.createChunks(ctx, "cp", "uid", objects)
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		checkCapture(t, whole, cl, objects, want)
		for _, info := range want {
			if hard := min(limit, manifestchunk.MaxPayloadBytes); info.ObjectsCount > 1 && info.SizeBytes > hard {
				t.Errorf("seed %d: %d objects in %d bytes, the limit is %d", seed, info.ObjectsCount, info.SizeBytes, hard)
			}
		}

		// Every second write fails, before the chunk is stored or after it.
		writes := 0
		r, cl := chunkLimitController(t, limit, interceptor.Funcs{
			Create: func(ctx context.Context, c ctrlclient.WithWatch, obj ctrlclient.Object, opts ...ctrlclient.CreateOption) error {
				if writes++; writes%2 == 0 {
					return c.Create(ctx, obj, opts...)
				}
				if writes%4 == 1 {
					if err := c.Create(ctx, obj, opts...); err != nil {
						return err
					}
				}
				return errors.New("connection lost")
			},
		})
		var got []storagev1alpha1.ChunkInfo
		for range len(want) + 1 {
			if got, err = r.createChunks(ctx, "cp", "uid", objects); err == nil {
				break
			}
			if isTerminalCaptureError(err) {
				t.Fatalf("seed %d: %v", seed, err)
			}
		}
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("seed %d: %v; chunks %+v, want %+v", seed, err, got, want)
		}
		checkCapture(t, r, cl, objects, got)
	}
}

// Another replica has stored the chunk after this one looked for it.
func TestChunkStoredByAnotherWriterIsComparedOnRetry(t *testing.T) {
	ctx := context.Background()
	earlier := loadEarlierCapture(t)
	for name, changed := range map[string]bool{"same objects": false, "other objects": true} {
		t.Run(name, func(t *testing.T) {
			raced := false
			r, cl := chunkLimitController(t, config.DefaultMaxChunkSizeBytes, interceptor.Funcs{
				Create: func(ctx context.Context, c ctrlclient.WithWatch, obj ctrlclient.Object, opts ...ctrlclient.CreateOption) error {
					if !raced {
						raced = true
						storeChunks(t, c, earlier.Chunks[:1])
					}
					return c.Create(ctx, obj, opts...)
				},
			})
			objects := loadEarlierCapture(t).Objects
			if changed {
				objects[0].SetResourceVersion("2")
			}
			if _, err := r.createChunks(ctx, "cp", "uid", objects); err == nil || isTerminalCaptureError(err) {
				t.Fatalf("error = %v, want a retry", err)
			}
			infos, err := r.createChunks(ctx, "cp", "uid", objects)
			if changed {
				if !isTerminalCaptureError(err) {
					t.Fatalf("error = %v, want a terminal one", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			checkCapture(t, r, cl, objects, infos)
		})
	}
}
