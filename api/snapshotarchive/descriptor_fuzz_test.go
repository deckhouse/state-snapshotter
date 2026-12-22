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

package snapshotarchive

import (
	"bytes"
	"strings"
	"testing"
)

func FuzzUnmarshalAndValidateDescriptor(f *testing.F) {
	// Seed 1: minimal sealed v4 non-data descriptor (YAML).
	nonData := Descriptor{
		APIVersion: "state-snapshotter.deckhouse.io/v1alpha1",
		Kind:       "Snapshot",
		Name:       "snap-root",
		Namespace:  "default",
		Checksum:   validChecksum(),
	}
	if sealedYAML, err := MarshalDescriptor(nonData); err == nil {
		f.Add(sealedYAML)
	}

	// Seed 2: realistic sealed v4 data descriptor with Filesystem volume.
	dataNode := Descriptor{
		APIVersion: "snapshot.storage.k8s.io/v1",
		Kind:       "VolumeSnapshot",
		Name:       "vs-data",
		Namespace:  "app",
		UID:        "11111111-2222-3333-4444-555555555555",
		SourceName: "pvc-1",
		Checksum:   validChecksum(),
		Volumes:    []VolumeInfo{validVolume(VolumeModeFilesystem)},
	}
	if sealedDataYAML, err := MarshalDescriptor(dataNode); err == nil {
		f.Add(sealedDataYAML)
	}

	// Seed 3: legacy unversioned descriptor (must be rejected under default ReadOptions).
	f.Add([]byte(`apiVersion: state-snapshotter.deckhouse.io/v1alpha1
kind: Snapshot
name: legacy-snap
checksum:
  algorithm: sha256
  hex: ` + strings.Repeat("a", 64) + `
  short: aaaaaaaa
childrenChecksum:
  algorithm: sha256
  hex: ` + EmptyChildrenChecksum().Hex + `
  short: ` + EmptyChildrenChecksum().Short + "\n"))

	// Seed 4: boundary empty / malformed inputs.
	f.Add([]byte(`{}`))
	f.Add([]byte(``))
	f.Add([]byte(`formatVersion: 4
apiVersion: [invalid`))

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64*1024 {
			return
		}

		// Strict default envelope decoding must fail closed on legacy or tampered descriptors.
		if d, err := UnmarshalDescriptor(data, ReadOptions{}); err == nil {
			if d.FormatVersion < FormatVersionAuthenticatedChildren {
				t.Fatalf("strict UnmarshalDescriptor accepted unauthenticated formatVersion %d", d.FormatVersion)
			}
			if d.ChildrenChecksum == nil || d.MetadataChecksum == nil {
				t.Fatalf("strict UnmarshalDescriptor returned nil checksums: %+v", d)
			}
			if err := ValidateEnvelope(d, ReadOptions{}); err != nil {
				t.Fatalf("ValidateEnvelope failed after UnmarshalDescriptor succeeded: %v", err)
			}

			for _, flags := range [][2]bool{{false, false}, {true, false}, {false, true}} {
				if err := ValidateDescriptor(d, flags[0], flags[1], ReadOptions{}); err == nil {
					reencoded, err := MarshalDescriptor(d)
					if err != nil {
						t.Fatalf("MarshalDescriptor failed for validated descriptor: %v", err)
					}
					roundTripped, err := UnmarshalDescriptor(reencoded, ReadOptions{})
					if err != nil {
						t.Fatalf("round-trip UnmarshalDescriptor failed: %v", err)
					}
					if roundTripped.MetadataChecksum == nil || roundTripped.MetadataChecksum.Hex != d.MetadataChecksum.Hex {
						t.Fatalf("round-trip metadataChecksum mismatch: got %+v want %+v", roundTripped.MetadataChecksum, d.MetadataChecksum)
					}
				}
			}
		}

		// Legacy compatibility mode must never panic and must still enforce ChildrenChecksum.
		if d, err := UnmarshalDescriptor(data, ReadOptions{AllowUnauthenticatedLegacy: true}); err == nil {
			if d.ChildrenChecksum == nil {
				t.Fatalf("legacy UnmarshalDescriptor accepted missing childrenChecksum")
			}
			_ = ValidateDescriptor(d, false, false, ReadOptions{AllowUnauthenticatedLegacy: true})
		}
	})
}

func FuzzComputeChildrenChecksumAt(f *testing.F) {
	goodHex := strings.Repeat("a", 64)
	otherHex := strings.Repeat("b", 64)
	emptyHex := EmptyChildrenChecksum().Hex

	// Seed 1: valid v4 child commitments.
	f.Add(FormatVersionCurrent, "state-snapshotter.deckhouse.io/v1alpha1", "Snapshot", "ns", "child-a", "uid-1", goodHex, emptyHex, otherHex, "manifests/a.yaml", []byte("kind: ConfigMap"))
	// Seed 2: valid v2 child commitments.
	f.Add(FormatVersionAuthenticatedChildren, "snapshot.storage.k8s.io/v1", "VolumeSnapshot", "ns", "vs-1", "", otherHex, emptyHex, "", "data.bin", []byte("payload"))
	// Seed 3: boundary delimiter bytes in identity fields.
	f.Add(FormatVersionCurrent, "v1\x1fextra", "Kind", "ns\x00", "name", "uid", goodHex, emptyHex, goodHex, "a/b\x00c", []byte{})
	// Seed 4: unsupported version and malformed hex.
	f.Add(99, "v1", "Kind", "", "name", "", "not-hex", "short", "bad", "", []byte{0xff})

	f.Fuzz(func(t *testing.T, formatVersion int, apiVersion, kind, namespace, name, uid, nodeHex, childrenHex, metaHex, filePath string, fileBody []byte) {
		if len(fileBody) > 32*1024 {
			return
		}

		c1 := ChildCommitment{
			APIVersion:       apiVersion,
			Kind:             kind,
			Namespace:        namespace,
			Name:             name,
			UID:              uid,
			NodeChecksum:     NodeChecksum{Algorithm: ChecksumAlgorithmSHA256, Hex: nodeHex, Short: ShortChecksum(nodeHex)},
			ChildrenChecksum: NodeChecksum{Algorithm: ChecksumAlgorithmSHA256, Hex: childrenHex, Short: ShortChecksum(childrenHex)},
			MetadataChecksum: NodeChecksum{Algorithm: ChecksumAlgorithmSHA256, Hex: metaHex, Short: ShortChecksum(metaHex)},
			FormatVersion:    formatVersion,
		}
		c2 := ChildCommitment{
			APIVersion:       "v1",
			Kind:             "Snapshot",
			Namespace:        "default",
			Name:             "peer-child",
			UID:              "peer-uid",
			NodeChecksum:     validChecksum(),
			ChildrenChecksum: EmptyChildrenChecksum(),
			MetadataChecksum: validChecksum(),
			FormatVersion:    FormatVersionCurrent,
		}

		sumForward, err := ComputeChildrenChecksumAt(formatVersion, []ChildCommitment{c1, c2})
		if err == nil {
			if err := ValidateChecksum(sumForward); err != nil {
				t.Fatalf("ComputeChildrenChecksumAt returned invalid checksum: %v", err)
			}
			sumReversed, err := ComputeChildrenChecksumAt(formatVersion, []ChildCommitment{c2, c1})
			if err != nil {
				t.Fatalf("reversed ComputeChildrenChecksumAt failed: %v", err)
			}
			if sumForward.Hex != sumReversed.Hex {
				t.Fatalf("ComputeChildrenChecksumAt is order-dependent: %s != %s", sumForward.Hex, sumReversed.Hex)
			}
		}

		fd1, err := ComputeFileDigest(filePath, bytes.NewReader(fileBody))
		if err != nil {
			t.Fatalf("ComputeFileDigest failed: %v", err)
		}
		fd2, err := ComputeFileDigest("manifests/fixed.yaml", bytes.NewReader([]byte("fixed")))
		if err != nil {
			t.Fatalf("ComputeFileDigest failed: %v", err)
		}
		contentForward, err := ComputeContentChecksum([]FileDigest{fd1, fd2})
		if err == nil {
			if err := ValidateChecksum(contentForward); err != nil {
				t.Fatalf("ComputeContentChecksum returned invalid checksum: %v", err)
			}
			contentReversed, err := ComputeContentChecksum([]FileDigest{fd2, fd1})
			if err != nil {
				t.Fatalf("reversed ComputeContentChecksum failed: %v", err)
			}
			if contentForward.Hex != contentReversed.Hex {
				t.Fatalf("ComputeContentChecksum is order-dependent: %s != %s", contentForward.Hex, contentReversed.Hex)
			}
		}
	})
}
