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
// Package manifestchunk knows how much one ManifestCheckpointContentChunk can hold. An object is never split
// between chunks, so this is also the largest object a snapshot can hold.
package manifestchunk

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"fmt"
)

const (
	// MaxDataLength is the maxLength of spec.data in the ManifestCheckpointContentChunk CRD: the API server
	// refuses a longer one.
	MaxDataLength = 1048576
	// MaxPayloadBytes is the largest gzip payload that fits into MaxDataLength once it is Base64-encoded.
	MaxPayloadBytes = MaxDataLength / 4 * 3

	// The message goes into an Event, whose note is limited to 1024 bytes, together with what the callers put
	// before it. One object with the longest possible name always fits.
	maxNamedObjects = 3
	maxMessageBytes = 900

	// At the default level gzip compresses blocks of blockBytes and keeps the last one until it is full or the end.
	// A block takes at most its own size, and blockOverhead covers the headers and what the writer has not passed on.
	blockBytes    = 65535
	blockOverhead = 1024
)

// Join returns the JSON array of the manifests, the same bytes as json.Marshal returns for them.
func Join(manifests []json.RawMessage) []byte {
	size := 2 + len(manifests)
	for _, manifest := range manifests {
		size += len(manifest)
	}
	joined := append(make([]byte, 0, size), '[')
	for i, manifest := range manifests {
		if i > 0 {
			joined = append(joined, ',')
		}
		joined = append(joined, manifest...)
	}
	return append(joined, ']')
}

// Fill returns how many of the first manifests go into one chunk with a payload of at most limit bytes: all before the
// first one that does not fit. A manifest that does not fit even alone gets a chunk of its own, so the result is 1.
//
// Compressing the chunk again after every manifest takes quadratic time. Here all manifests go through one stream, and
// the chunk is compressed separately only when the stream does not prove that it fits. Bisection could miss the first
// manifest that does not fit: a payload can get smaller when a manifest is added.
func Fill(manifests []json.RawMessage, limit int) (int, error) {
	var written countingWriter
	stream := gzip.NewWriter(&written)
	size := 0
	separator := []byte("[")
	for i, manifest := range manifests {
		for _, part := range [][]byte{separator, manifest} {
			if _, err := stream.Write(part); err != nil {
				return 0, fmt.Errorf("gzip write: %w", err)
			}
			size += len(part)
		}
		separator = []byte(",")
		// The closing bracket is not in the stream yet.
		if largestPayload(int(written), size)+1 <= limit {
			continue
		}
		payload, err := Compress(Join(manifests[:i+1]))
		if err != nil {
			return 0, err
		}
		if len(payload) > limit {
			return max(i, 1), nil
		}
	}
	return len(manifests), nil
}

// largestPayload limits the payload of size bytes of manifests after the stream of them has passed on written bytes.
func largestPayload(written, size int) int {
	return written + (size-1)%blockBytes + 1 + blockOverhead
}

type countingWriter int

func (w *countingWriter) Write(p []byte) (int, error) {
	*w += countingWriter(len(p))
	return len(p), nil
}

// Compress returns the gzip payload of a chunk. Objects are grouped into chunks by its size.
func Compress(manifests []byte) ([]byte, error) {
	return compress(manifests, gzip.DefaultCompression)
}

// CompressToFit is Compress for a finished chunk. A payload that does not fit, which only a single object can have, is
// compressed again at the best level. It takes several times longer and hardly helps ordinary manifests, but by default
// gzip gives up on Base64 of random data and stores it as is. The level depends on the manifests alone: a repeated
// capture gets the same payload. The result can still be larger than MaxPayloadBytes.
func CompressToFit(manifests []byte) ([]byte, error) {
	payload, err := Compress(manifests)
	if err != nil || len(payload) <= MaxPayloadBytes {
		return payload, err
	}
	return compress(manifests, gzip.BestCompression)
}

func compress(manifests []byte, level int) ([]byte, error) {
	var buf bytes.Buffer
	w, err := gzip.NewWriterLevel(&buf, level)
	if err != nil {
		return nil, fmt.Errorf("create a gzip writer: %w", err)
	}
	if _, err := w.Write(manifests); err != nil {
		return nil, fmt.Errorf("gzip write: %w", err)
	}
	if err := w.Close(); err != nil {
		return nil, fmt.Errorf("gzip close: %w", err)
	}
	return buf.Bytes(), nil
}

// TooLargeObject is an object that does not fit into a chunk even alone.
type TooLargeObject struct {
	Kind, Namespace, Name string
	// PayloadBytes is the size of its gzip payload at the best level.
	PayloadBytes int
}

// TooLargeError reports the objects that cannot be stored. It names them and their sizes and never quotes
// their content, which may be secret.
type TooLargeError struct {
	Objects []TooLargeObject
}

func (e *TooLargeError) Error() string {
	message := fmt.Sprintf("%d object(s) too large to be stored in a snapshot, the limit is %d bytes for a manifest compressed with gzip and encoded in Base64",
		len(e.Objects), MaxDataLength)
	for i, obj := range e.Objects {
		name := obj.Name
		if obj.Namespace != "" {
			name = obj.Namespace + "/" + name
		}
		separator := ", "
		if i == 0 {
			separator = ": "
		}
		next := fmt.Sprintf("%s%s %s (%d bytes)", separator, obj.Kind, name, base64.StdEncoding.EncodedLen(obj.PayloadBytes))
		if i == maxNamedObjects || i > 0 && len(message)+len(next) > maxMessageBytes {
			return message + fmt.Sprintf(" and %d more", len(e.Objects)-i)
		}
		message += next
	}
	return message
}
