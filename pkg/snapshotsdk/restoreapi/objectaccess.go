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
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"

	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/util/workqueue"

	"github.com/deckhouse/state-snapshotter/pkg/snapshotsdk/transform"
)

const (
	// maxNamesReviewedPerKind bounds the reviews spent on one kind the caller may not read as a whole. A
	// kind with more objects is unreadable without asking about any of them.
	maxNamesReviewedPerKind = 100
	// accessReviewWorkers is how many reviews of one request run at a time.
	accessReviewWorkers = 16
)

// AccessReviewer reports whether the caller of the request is allowed attrs. It must speak for the caller,
// not for the server, and be safe for concurrent use. An error means the answer is not known.
type AccessReviewer func(ctx context.Context, attrs authorizationv1.ResourceAttributes) (bool, error)

// KindResourceLookup returns the namespaced resources that serve a kind, and nothing for a kind the
// cluster does not serve. An error means the answer is not known.
type KindResourceLookup func(ctx context.Context, gvk schema.GroupVersionKind) ([]string, error)

// ReadableObjects is a restoration output split by what the caller may read directly.
type ReadableObjects struct {
	// Objects are the objects the caller may read, in their original order.
	Objects []unstructured.Unstructured
	// UnreadableKinds are the kinds with at least one object left out of Objects, sorted. Names and counts
	// are not kept: the caller is not entitled to them.
	UnreadableKinds []schema.GroupKind
}

// UnreadableKindsError refuses an output with objects the caller may not read (403).
type UnreadableKindsError struct {
	Kinds []schema.GroupKind
}

func (e *UnreadableKindsError) Error() string {
	kinds := make([]string, 0, len(e.Kinds))
	for _, kind := range e.Kinds {
		kinds = append(kinds, kind.String())
	}
	return "the snapshot contains objects of kinds you cannot read: " + strings.Join(kinds, ", ")
}

// objectName addresses the objects of one kind that share an access decision.
type objectName struct{ namespace, name string }

type kindAccess struct {
	gvk       schema.GroupVersionKind
	resources []string
	// names holds the decision per object. The empty name stands for the whole kind in a namespace.
	names map[objectName]bool
}

func (a *kindAccess) allows(obj *unstructured.Unstructured) bool {
	return a.names[objectName{namespace: obj.GetNamespace()}] ||
		a.names[objectName{namespace: obj.GetNamespace(), name: obj.GetName()}]
}

// SplitReadable checks that the caller may get every object directly, under its kind, namespace and name.
//
// A kind is asked about as a whole first, and by name only if that is refused, because a role may be
// limited to resourceNames. A kind the cluster does not serve is unreadable: there is no resource to ask
// about. Any failure to get an answer is an ErrUnavailable with no objects.
//
// The errors may name kinds the caller cannot read, so a server must not pass their text to the caller.
func SplitReadable(ctx context.Context, objects []unstructured.Unstructured, review AccessReviewer, lookup KindResourceLookup) (ReadableObjects, error) {
	if review == nil || lookup == nil {
		return ReadableObjects{}, fmt.Errorf("%w: access checks are not configured", transform.ErrUnavailable)
	}

	kinds := map[schema.GroupVersionKind]*kindAccess{}
	var wholeKinds []accessQuestion
	for i := range objects {
		gvk := objects[i].GroupVersionKind()
		access, ok := kinds[gvk]
		if !ok {
			resources, err := lookup(ctx, gvk)
			if err != nil {
				return ReadableObjects{}, fmt.Errorf("%w: find the resource of %s: %w", transform.ErrUnavailable, gvk, err)
			}
			access = &kindAccess{gvk: gvk, resources: resources, names: map[objectName]bool{}}
			kinds[gvk] = access
		}
		whole := objectName{namespace: objects[i].GetNamespace()}
		if _, asked := access.names[whole]; !asked {
			access.names[whole] = false
			wholeKinds = append(wholeKinds, accessQuestion{access: access, object: whole})
		}
	}
	if err := answer(ctx, wholeKinds, review); err != nil {
		return ReadableObjects{}, err
	}

	byName := map[*kindAccess][]accessQuestion{}
	for i := range objects {
		access := kinds[objects[i].GroupVersionKind()]
		object := objectName{namespace: objects[i].GetNamespace(), name: objects[i].GetName()}
		if _, asked := access.names[object]; asked || access.allows(&objects[i]) {
			continue
		}
		access.names[object] = false
		byName[access] = append(byName[access], accessQuestion{access: access, object: object})
	}
	var names []accessQuestion
	for _, questions := range byName {
		if len(questions) <= maxNamesReviewedPerKind {
			names = append(names, questions...)
		}
	}
	if err := answer(ctx, names, review); err != nil {
		return ReadableObjects{}, err
	}

	result := ReadableObjects{Objects: make([]unstructured.Unstructured, 0, len(objects))}
	unreadable := map[schema.GroupKind]struct{}{}
	for i := range objects {
		gvk := objects[i].GroupVersionKind()
		if kinds[gvk].allows(&objects[i]) {
			result.Objects = append(result.Objects, objects[i])
			continue
		}
		unreadable[gvk.GroupKind()] = struct{}{}
	}
	for kind := range unreadable {
		result.UnreadableKinds = append(result.UnreadableKinds, kind)
	}
	sort.Slice(result.UnreadableKinds, func(i, j int) bool {
		return result.UnreadableKinds[i].String() < result.UnreadableKinds[j].String()
	})
	return result, nil
}

type accessQuestion struct {
	access *kindAccess
	object objectName
}

// answer reviews the questions and records the answers. The first failure stops the rest.
func answer(ctx context.Context, questions []accessQuestion, review AccessReviewer) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		mu       sync.Mutex
		firstErr error
	)
	workqueue.ParallelizeUntil(ctx, accessReviewWorkers, len(questions), func(i int) {
		q := questions[i]
		allowed, err := reviewObject(ctx, q, review)
		mu.Lock()
		defer mu.Unlock()
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("%w: check access to %s: %w", transform.ErrUnavailable, q.access.gvk, err)
			}
			cancel()
			return
		}
		q.access.names[q.object] = allowed
	})
	if firstErr != nil {
		return firstErr
	}
	// A cancelled request leaves questions unanswered, and an unanswered one is not a refusal.
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%w: check access: %w", transform.ErrUnavailable, err)
	}
	return nil
}

// reviewObject requires access through every resource that serves the kind.
func reviewObject(ctx context.Context, q accessQuestion, review AccessReviewer) (bool, error) {
	for _, resource := range q.access.resources {
		allowed, err := review(ctx, authorizationv1.ResourceAttributes{
			Verb:      "get",
			Group:     q.access.gvk.Group,
			Version:   q.access.gvk.Version,
			Resource:  resource,
			Namespace: q.object.namespace,
			Name:      q.object.name,
		})
		if err != nil || !allowed {
			return false, err
		}
	}
	return len(q.access.resources) > 0, nil
}
