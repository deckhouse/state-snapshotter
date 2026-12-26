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
	"context"
	"errors"
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/deckhouse/state-snapshotter/pkg/snapshotsdk/restoreapi"
	"github.com/deckhouse/state-snapshotter/pkg/snapshotsdk/transform"
)

// ReadableSplit separates the objects the caller may read directly from the rest.
type ReadableSplit func(ctx context.Context, objects []unstructured.Unstructured) (restoreapi.ReadableObjects, error)

// BuildReadableManifests is BuildManifestsWithDataRestoration for a caller who may read only a part of the
// namespace: if the output holds an object the caller cannot read directly, the request is refused, or the
// object is left out if the caller asked for that.
//
// The check runs on the compiled tree, so it covers the answers of other modules and the cached archives
// alike. Nothing the caller cannot read may show in a failure either: an error raised before the check is
// logged and replaced by one of the same status that names no object, and an object the filter addresses
// but the caller cannot read is reported exactly like an absent one, even when omitting: naming its kind as
// omitted would tell that the object exists.
func (s *Service) BuildReadableManifests(ctx context.Context, opts Options, split ReadableSplit) ([]byte, error) {
	root, err := s.resolveRoot(ctx, opts)
	if errors.Is(err, ErrNotFound) {
		// Only the requested snapshot itself is reported this way, by the name the caller gave.
		return nil, err
	}
	if err != nil {
		return nil, s.withoutDetails(opts, err)
	}

	result, err := s.compileNode(ctx, root, outputCheck{lookup: s.scopes(), opts: opts, keepUnserved: true})
	if err != nil {
		return nil, s.withoutDetails(opts, err)
	}

	if opts.FilterKind != "" {
		return s.readableObject(ctx, root, result.Objects, opts, split)
	}

	readable, err := split(ctx, result.Objects)
	if err != nil {
		return nil, s.withoutDetails(opts, err)
	}
	return encodeOutput(readable, opts)
}

// readableObject narrows the output to the object the filter addresses among those the caller may read.
func (s *Service) readableObject(ctx context.Context, root *RestoreNode, compiled []unstructured.Unstructured, opts Options, split ReadableSplit) ([]byte, error) {
	var matches []unstructured.Unstructured
	for i := range compiled {
		if transform.MatchesFilter(&compiled[i], opts) {
			matches = append(matches, compiled[i])
		}
	}
	readable, err := split(ctx, matches)
	if err != nil {
		return nil, s.withoutDetails(opts, err)
	}
	objects, err := transform.FilterSingleObject(readable.Objects, opts, restoreSubject(root))
	if errors.Is(err, ErrNotFound) {
		return nil, fmt.Errorf("%w, or you cannot read it", err)
	}
	if err != nil {
		return nil, err
	}
	return encodeOutput(restoreapi.ReadableObjects{Objects: objects}, opts)
}

// undetailedError keeps the status of an error and hides its text.
type undetailedError struct {
	cause error
	text  string
}

func (e *undetailedError) Error() string { return e.text }
func (e *undetailedError) Unwrap() error { return e.cause }

func (s *Service) withoutDetails(opts Options, err error) error {
	subject := fmt.Sprintf("snapshot %s/%s", opts.SnapshotNamespace, opts.SnapshotName)
	s.log.Warn("Refused a restoration read, the details are not shown to the caller", "snapshot", opts.SnapshotName, "namespace", opts.SnapshotNamespace, "error", err.Error())
	text := fmt.Sprintf("the content of %s cannot be prepared for restoration", subject)
	switch {
	case errors.Is(err, ErrUnavailable):
		text = fmt.Sprintf("%s: the content of %s could not be checked, retry later", ErrUnavailable, subject)
	case errors.Is(err, ErrNotReady):
		text = fmt.Sprintf("%s: %s cannot be read for restoration yet", ErrNotReady, subject)
	}
	return &undetailedError{cause: err, text: text + "; the details are in the log of the state-snapshotter controller"}
}
