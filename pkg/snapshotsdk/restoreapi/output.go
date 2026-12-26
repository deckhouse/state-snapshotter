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
	"encoding/json"
	"fmt"

	"github.com/deckhouse/state-snapshotter/pkg/snapshotsdk/transform"
)

// restoreManifestsKind is the kind of RestoreManifests.
const restoreManifestsKind = "RestoreManifests"

// RestoreManifests is the answer to a request with unreadable=omit. Its form does not depend on whether
// anything was omitted, so that a client reads one form whoever calls it.
type RestoreManifests struct {
	Kind string `json:"kind"`
	// Complete is false if the caller may not read some of the objects the request addresses.
	Complete bool `json:"complete"`
	// Omitted lists the kinds of those objects. It never says which objects or how many.
	Omitted []OmittedKind `json:"omitted"`
	// Items are the objects a request without the parameter returns as a plain array.
	Items []map[string]any `json:"items"`
}

// OmittedKind is a kind with at least one object left out.
type OmittedKind struct {
	Group string `json:"group"`
	Kind  string `json:"kind"`
}

// EncodeOutput renders the successful answer to a request: a RestoreManifests if it asked to omit what the
// caller cannot read, and otherwise a plain array, which is refused with an UnreadableKindsError if anything
// had to be left out of it.
func EncodeOutput(output ReadableObjects, opts transform.Options) ([]byte, error) {
	items := make([]map[string]any, 0, len(output.Objects))
	for i := range output.Objects {
		items = append(items, output.Objects[i].Object)
	}

	var body any = items
	if opts.OmitUnreadable {
		omitted := make([]OmittedKind, 0, len(output.UnreadableKinds))
		for _, kind := range output.UnreadableKinds {
			omitted = append(omitted, OmittedKind{Group: kind.Group, Kind: kind.Kind})
		}
		body = RestoreManifests{Kind: restoreManifestsKind, Complete: len(omitted) == 0, Omitted: omitted, Items: items}
	} else if len(output.UnreadableKinds) > 0 {
		return nil, &UnreadableKindsError{Kinds: output.UnreadableKinds}
	}

	data, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("failed to serialize manifests: %w", err)
	}
	return data, nil
}
