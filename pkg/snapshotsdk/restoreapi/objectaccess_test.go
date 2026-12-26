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
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"

	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/deckhouse/state-snapshotter/pkg/snapshotsdk/transform"
)

func accessObject(apiVersion, kind, name string) unstructured.Unstructured {
	obj := unstructured.Unstructured{}
	obj.SetAPIVersion(apiVersion)
	obj.SetKind(kind)
	obj.SetNamespace("ns1")
	obj.SetName(name)
	return obj
}

func accessLookup(_ context.Context, gvk schema.GroupVersionKind) ([]string, error) {
	return map[schema.GroupVersionKind][]string{
		{Version: "v1", Kind: "ConfigMap"}:                                {"configmaps"},
		{Version: "v1", Kind: "Secret"}:                                   {"secrets"},
		{Group: "rbac.authorization.k8s.io", Version: "v1", Kind: "Role"}: {"roles"},
		{Group: "twice.io", Version: "v1", Kind: "Widget"}:                {"widgets", "widgetviews"},
	}[gvk], nil
}

// accessRules allows "resource" as a whole or "resource/name", and records what it was asked.
type accessRules struct {
	allowed map[string]bool
	err     map[string]error

	mu    sync.Mutex
	asked []authorizationv1.ResourceAttributes
}

func (r *accessRules) review(_ context.Context, attrs authorizationv1.ResourceAttributes) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.asked = append(r.asked, attrs)
	key := attrs.Resource
	if attrs.Name != "" {
		key += "/" + attrs.Name
	}
	return r.allowed[key], r.err[key]
}

func TestSplitReadable(t *testing.T) {
	settings, database := accessObject("v1", "ConfigMap", "settings"), accessObject("v1", "Secret", "database")
	token, role := accessObject("v1", "Secret", "token"), accessObject("rbac.authorization.k8s.io/v1", "Role", "reader")
	widget, gone := accessObject("twice.io/v1", "Widget", "w"), accessObject("gone.io/v1", "Gadget", "g")
	secretKind := schema.GroupKind{Kind: "Secret"}

	for _, tc := range []struct {
		name       string
		objects    []unstructured.Unstructured
		allowed    []string
		want       []unstructured.Unstructured
		unreadable []schema.GroupKind
	}{
		{name: "nothing to check"},
		{name: "whole kinds", objects: []unstructured.Unstructured{token, settings, database}, allowed: []string{"configmaps", "secrets"}, want: []unstructured.Unstructured{token, settings, database}},
		{name: "all names of a kind", objects: []unstructured.Unstructured{database, token}, allowed: []string{"secrets/database", "secrets/token"}, want: []unstructured.Unstructured{database, token}},
		{name: "one name of a kind", objects: []unstructured.Unstructured{database, token}, allowed: []string{"secrets/database"}, want: []unstructured.Unstructured{database}, unreadable: []schema.GroupKind{secretKind}},
		{name: "a name of another kind", objects: []unstructured.Unstructured{database}, allowed: []string{"configmaps", "configmaps/database"}, unreadable: []schema.GroupKind{secretKind}},
		{name: "a kind that is not served", objects: []unstructured.Unstructured{settings, gone}, allowed: []string{"configmaps", ""}, want: []unstructured.Unstructured{settings}, unreadable: []schema.GroupKind{{Group: "gone.io", Kind: "Gadget"}}},
		{name: "one of two resources of a kind", objects: []unstructured.Unstructured{widget}, allowed: []string{"widgets"}, unreadable: []schema.GroupKind{{Group: "twice.io", Kind: "Widget"}}},
		{name: "both resources of a kind", objects: []unstructured.Unstructured{widget}, allowed: []string{"widgets", "widgetviews"}, want: []unstructured.Unstructured{widget}},
		{name: "kinds are sorted and not repeated", objects: []unstructured.Unstructured{database, role, token}, unreadable: []schema.GroupKind{{Group: "rbac.authorization.k8s.io", Kind: "Role"}, secretKind}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rules := &accessRules{allowed: map[string]bool{}}
			for _, key := range tc.allowed {
				rules.allowed[key] = true
			}
			got, err := SplitReadable(context.Background(), tc.objects, rules.review, accessLookup)
			if err != nil {
				t.Fatal(err)
			}
			if len(got.Objects) != len(tc.want) || (len(tc.want) > 0 && !reflect.DeepEqual(got.Objects, tc.want)) {
				t.Errorf("objects = %v, want %v", got.Objects, tc.want)
			}
			if !reflect.DeepEqual(got.UnreadableKinds, tc.unreadable) {
				t.Errorf("unreadable kinds = %v, want %v", got.UnreadableKinds, tc.unreadable)
			}
		})
	}
}

func TestSplitReadable_AsksToGetTheVeryObject(t *testing.T) {
	rules := &accessRules{allowed: map[string]bool{"roles/reader": true}}
	if _, err := SplitReadable(context.Background(), []unstructured.Unstructured{accessObject("rbac.authorization.k8s.io/v1", "Role", "reader")}, rules.review, accessLookup); err != nil {
		t.Fatal(err)
	}
	kind := authorizationv1.ResourceAttributes{Verb: "get", Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "roles", Namespace: "ns1"}
	named := kind
	named.Name = "reader"
	if want := []authorizationv1.ResourceAttributes{kind, named}; !reflect.DeepEqual(rules.asked, want) {
		t.Fatalf("asked %v, want %v", rules.asked, want)
	}
}

func TestSplitReadable_LimitsNamesPerKind(t *testing.T) {
	for _, tc := range []struct {
		count, wantReadable, wantReviews int
	}{
		{maxNamesReviewedPerKind, maxNamesReviewedPerKind, maxNamesReviewedPerKind + 1},
		{maxNamesReviewedPerKind + 1, 0, 1},
	} {
		rules := &accessRules{allowed: map[string]bool{}}
		var objects []unstructured.Unstructured
		for i := range tc.count {
			name := fmt.Sprintf("s%d", i)
			rules.allowed["secrets/"+name] = true
			objects = append(objects, accessObject("v1", "Secret", name))
		}
		got, err := SplitReadable(context.Background(), objects, rules.review, accessLookup)
		if err != nil || len(got.Objects) != tc.wantReadable || len(rules.asked) != tc.wantReviews {
			t.Errorf("%d objects: %d readable after %d reviews, %v; want %d after %d", tc.count, len(got.Objects), len(rules.asked), err, tc.wantReadable, tc.wantReviews)
		}
	}
}

// An unknown answer is neither a permission nor a refusal.
func TestSplitReadable_UnknownAnswerIsUnavailable(t *testing.T) {
	down := errors.New("the server is down")
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	allowAll := func(context.Context, authorizationv1.ResourceAttributes) (bool, error) { return true, nil }

	for name, tc := range map[string]struct {
		ctx    context.Context
		review AccessReviewer
		lookup KindResourceLookup
	}{
		"review of the kind": {review: (&accessRules{err: map[string]error{"secrets": down}}).review, lookup: accessLookup},
		"review of a name":   {review: (&accessRules{err: map[string]error{"secrets/token": down}}).review, lookup: accessLookup},
		"discovery":          {review: allowAll, lookup: func(context.Context, schema.GroupVersionKind) ([]string, error) { return nil, down }},
		"cancelled request":  {ctx: cancelled, review: allowAll, lookup: accessLookup},
		"no reviewer":        {lookup: accessLookup},
		"no lookup":          {review: allowAll},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := tc.ctx
			if ctx == nil {
				ctx = context.Background()
			}
			got, err := SplitReadable(ctx, []unstructured.Unstructured{accessObject("v1", "ConfigMap", "c"), accessObject("v1", "Secret", "token")}, tc.review, tc.lookup)
			if !errors.Is(err, transform.ErrUnavailable) || got.Objects != nil {
				t.Fatalf("got %v, %v, want ErrUnavailable and no objects", got, err)
			}
		})
	}
}

func TestWriteError_ListsUnreadableKinds(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteError(rec, fmt.Errorf("wrapped: %w", &UnreadableKindsError{Kinds: []schema.GroupKind{{Group: "rbac.authorization.k8s.io", Kind: "Role"}, {Kind: "Secret"}}}))

	var status metav1.Status
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusForbidden || status.Reason != metav1.StatusReasonForbidden {
		t.Fatalf("got %d/%s, want 403/Forbidden", rec.Code, status.Reason)
	}
	want := []metav1.StatusCause{{Type: "UnreadableKind", Message: "Role.rbac.authorization.k8s.io"}, {Type: "UnreadableKind", Message: "Secret"}}
	if status.Details == nil || !reflect.DeepEqual(status.Details.Causes, want) {
		t.Fatalf("details = %v, want causes %v", status.Details, want)
	}
}
