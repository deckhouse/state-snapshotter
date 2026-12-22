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
	"errors"
	"net/http"
	"net/url"
	"testing"

	"github.com/deckhouse/state-snapshotter/pkg/snapshotsdk/transform"
)

func FuzzParseQueryOptionsAndRejectForeignNamespace(f *testing.F) {
	// Seed 1: minimal valid subtree query.
	f.Add("", "default")
	f.Add("scope=subtree", "default")
	// Seed 2: realistic single-object node filter query.
	f.Add("scope=node&kind=ConfigMap&name=app-cfg&apiVersion=v1", "prod")
	// Seed 3: boundary same-namespace and repeated foreign targetNamespace smuggling.
	f.Add("targetNamespace=prod", "prod")
	f.Add("targetNamespace=prod&targetNamespace=kube-system", "prod")
	// Seed 4: malformed / adversarial query parameters.
	f.Add("scope=node&kind=Secret", "default")
	f.Add("scope=subtree&kind=Secret&name=s", "default")
	f.Add("scope=unknown&apiVersion=v1&targetNamespace=%ZZ", "default")

	f.Fuzz(func(t *testing.T, rawQuery, snapshotNamespace string) {
		if len(rawQuery) > 8*1024 || len(snapshotNamespace) > 1024 {
			return
		}

		req := &http.Request{
			Method: http.MethodGet,
			URL: &url.URL{
				Path:     "/apis/subresources.state-snapshotter.deckhouse.io/v1alpha1/namespaces/ns/snapshots/snap/manifests-with-data-restoration",
				RawQuery: rawQuery,
			},
		}

		opts, err := ParseQueryOptions(req)
		if err != nil {
			if !errors.Is(err, transform.ErrBadRequest) {
				t.Fatalf("ParseQueryOptions returned non-ErrBadRequest error: %v", err)
			}
		} else {
			if opts.Scope != transform.ScopeSubtree && opts.Scope != transform.ScopeNode {
				t.Fatalf("unexpected scope %q", opts.Scope)
			}
			hasFilter := opts.FilterKind != "" || opts.FilterName != "" || opts.FilterAPIVersion != ""
			if hasFilter {
				if opts.Scope != transform.ScopeNode {
					t.Fatalf("object filter accepted with non-node scope %q: %+v", opts.Scope, opts)
				}
				if opts.FilterKind == "" || opts.FilterName == "" {
					t.Fatalf("incomplete object filter accepted: %+v", opts)
				}
			}
		}

		nsErr := RejectForeignTargetNamespace(req, snapshotNamespace)
		hasForeign := false
		for _, v := range req.URL.Query()["targetNamespace"] {
			if v != "" && v != snapshotNamespace {
				hasForeign = true
				break
			}
		}
		if hasForeign {
			if nsErr == nil {
				t.Fatalf("foreign targetNamespace was not rejected for query %q (snapshotNamespace=%q)", rawQuery, snapshotNamespace)
			}
			if !errors.Is(nsErr, transform.ErrBadRequest) {
				t.Fatalf("RejectForeignTargetNamespace returned non-ErrBadRequest error: %v", nsErr)
			}
		} else if nsErr != nil {
			t.Fatalf("RejectForeignTargetNamespace rejected non-foreign query %q (snapshotNamespace=%q): %v", rawQuery, snapshotNamespace, nsErr)
		}
	})
}
