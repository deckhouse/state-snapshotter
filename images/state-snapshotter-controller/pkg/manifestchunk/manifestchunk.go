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
	"encoding/base64"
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
)

// TooLargeObject is an object that does not fit into a chunk even alone.
type TooLargeObject struct {
	Kind, Namespace, Name string
	// PayloadBytes is the size of its gzip payload.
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
