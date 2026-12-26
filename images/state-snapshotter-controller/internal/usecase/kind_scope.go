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

package usecase

import (
	"context"
	"fmt"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/deckhouse/state-snapshotter/pkg/snapshotsdk/restoreapi"
)

// KindScope is where the cluster keeps objects of a kind.
type KindScope int

const (
	// KindUnknown is a kind the cluster does not serve, for example because its module is not installed.
	KindUnknown KindScope = iota
	KindNamespaced
	KindClusterScoped
)

// KindScopeLookup tells the scope of a kind. An error means the scope could not be read and the caller has
// to retry; it never stands for an unknown kind.
type KindScopeLookup func(ctx context.Context, gvk schema.GroupVersionKind) (KindScope, error)

// KindScopes starts the lookup of one request. A lookup remembers its answers, so it must not outlive the
// request: a CRD may be installed or replaced by one of another scope at any time.
type KindScopes func() KindScopeLookup

// KindDiscovery is the part of the discovery client the lookup needs. It must not be a cached one.
type KindDiscovery interface {
	ServerGroupsWithContext(ctx context.Context) (*metav1.APIGroupList, error)
	ServerResourcesForGroupVersionWithContext(ctx context.Context, groupVersion string) (*metav1.APIResourceList, error)
}

// kindDiscoveryTimeout bounds one discovery call, so that a hung one leaves time to answer the request.
const kindDiscoveryTimeout = 10 * time.Second

// NewKindScopes reads scopes from the API server.
func NewKindScopes(discovery KindDiscovery) KindScopes {
	return func() KindScopeLookup { return newKindScopeLookup(discovery).scope }
}

// KindResources starts the lookup of the resources of one request, with the lifetime of KindScopes.
type KindResources func() restoreapi.KindResourceLookup

// NewKindResources reads the namespaced resources of kinds from the API server.
func NewKindResources(discovery KindDiscovery) KindResources {
	return func() restoreapi.KindResourceLookup { return newKindScopeLookup(discovery).namespacedResources }
}

func newKindScopeLookup(discovery KindDiscovery) *kindScopeLookup {
	return &kindScopeLookup{discovery: discovery, resources: map[string][]metav1.APIResource{}, failed: map[string]error{}}
}

type kindScopeLookup struct {
	discovery KindDiscovery
	// resources holds what each group version serves, nothing for one that is not served.
	resources map[string][]metav1.APIResource
	// failed holds the errors of group versions, so that a hung API is waited for once per request.
	failed map[string]error
	// versions holds the served versions of each group. It is nil until it is needed.
	versions    map[string][]string
	versionsErr error
}

func (l *kindScopeLookup) scope(ctx context.Context, gvk schema.GroupVersionKind) (KindScope, error) {
	served, err := l.served(ctx, gvk)
	if err != nil || len(served) == 0 {
		return KindUnknown, err
	}
	for i := range served {
		if !served[i].Namespaced {
			return KindClusterScoped, nil
		}
	}
	return KindNamespaced, nil
}

func (l *kindScopeLookup) namespacedResources(ctx context.Context, gvk schema.GroupVersionKind) ([]string, error) {
	served, err := l.served(ctx, gvk)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(served))
	for i := range served {
		if !served[i].Namespaced {
			return nil, nil
		}
		names = append(names, served[i].Name)
	}
	return names, nil
}

// served returns the resources of a kind, nothing for a kind the cluster does not serve.
func (l *kindScopeLookup) served(ctx context.Context, gvk schema.GroupVersionKind) ([]metav1.APIResource, error) {
	if !validGroupVersion(gvk.GroupVersion()) {
		return nil, nil
	}
	served, err := l.servedInVersion(ctx, gvk)
	if err != nil || len(served) > 0 {
		return served, err
	}
	// The version may be retired while the kind is still served. Its scope is the same in all versions.
	versions, err := l.groupVersions(ctx, gvk.Group)
	if err != nil {
		return nil, err
	}
	for _, version := range versions {
		served, err := l.servedInVersion(ctx, gvk.GroupKind().WithVersion(version))
		if err != nil || len(served) > 0 {
			return served, err
		}
	}
	return nil, nil
}

func (l *kindScopeLookup) servedInVersion(ctx context.Context, gvk schema.GroupVersionKind) ([]metav1.APIResource, error) {
	gv := gvk.GroupVersion().String()
	if err := l.failed[gv]; err != nil {
		return nil, err
	}
	resources, ok := l.resources[gv]
	if !ok {
		ctx, cancel := context.WithTimeout(ctx, kindDiscoveryTimeout)
		defer cancel()
		list, err := l.discovery.ServerResourcesForGroupVersionWithContext(ctx, gv)
		if err != nil && !apierrors.IsNotFound(err) {
			l.failed[gv] = fmt.Errorf("discover the resources of %s: %w", gv, err)
			return nil, l.failed[gv]
		}
		if list != nil {
			resources = list.APIResources
		}
		l.resources[gv] = resources
	}
	var served []metav1.APIResource
	for i := range resources {
		if resources[i].Kind == gvk.Kind && !strings.Contains(resources[i].Name, "/") {
			served = append(served, resources[i])
		}
	}
	return served, nil
}

func (l *kindScopeLookup) groupVersions(ctx context.Context, group string) ([]string, error) {
	if l.versionsErr != nil {
		return nil, l.versionsErr
	}
	if l.versions == nil {
		ctx, cancel := context.WithTimeout(ctx, kindDiscoveryTimeout)
		defer cancel()
		groups, err := l.discovery.ServerGroupsWithContext(ctx)
		if err != nil {
			l.versionsErr = fmt.Errorf("discover API groups: %w", err)
			return nil, l.versionsErr
		}
		l.versions = map[string][]string{}
		for _, g := range groups.Groups {
			for _, v := range g.Versions {
				l.versions[g.Name] = append(l.versions[g.Name], v.Version)
			}
		}
	}
	return l.versions[group], nil
}

// validGroupVersion rejects what cannot be a group version, since it becomes a part of a request path.
func validGroupVersion(gv schema.GroupVersion) bool {
	return len(validation.IsDNS1035Label(gv.Version)) == 0 && (gv.Group == "" || len(validation.IsDNS1123Subdomain(gv.Group)) == 0)
}

// IsNamespaceObject reports whether obj is a core v1 Namespace.
func IsNamespaceObject(obj *unstructured.Unstructured) bool {
	return obj.GetAPIVersion() == "v1" && obj.GetKind() == "Namespace"
}
