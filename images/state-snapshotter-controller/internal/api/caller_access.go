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

package api //nolint:revive // package name matches internal/api directory

import (
	"context"
	"errors"
	"net/http"

	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	"k8s.io/apiserver/pkg/endpoints/request"

	"github.com/deckhouse/state-snapshotter/pkg/snapshotsdk/restoreapi"
)

var errNoCaller = errors.New("the caller of the request is not known")

type authorizerContextKey struct{}

// WithAuthorizer lets the handlers behind next ask authz about the caller of the request. It is a wrapper
// because the authorizer exists only once the generic apiserver is configured, after the handlers are built.
func WithAuthorizer(next http.Handler, authz authorizer.UnconditionalAuthorizer) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), authorizerContextKey{}, authz)))
	})
}

// callerAccess returns the reviewer that speaks for the caller of the request. The caller is the one the
// generic apiserver authenticated, with impersonation applied, and never a header read here.
func callerAccess(ctx context.Context) (restoreapi.AccessReviewer, error) {
	caller, ok := request.UserFrom(ctx)
	if !ok || caller == nil {
		return nil, errNoCaller
	}
	authz, ok := ctx.Value(authorizerContextKey{}).(authorizer.UnconditionalAuthorizer)
	if !ok || authz == nil {
		return nil, errors.New("no authorizer is configured")
	}
	return func(ctx context.Context, attrs authorizationv1.ResourceAttributes) (bool, error) {
		return authorize(ctx, authz, caller, attrs)
	}, nil
}

func authorize(ctx context.Context, authz authorizer.UnconditionalAuthorizer, caller user.Info, attrs authorizationv1.ResourceAttributes) (bool, error) {
	decision, _, err := authz.Authorize(ctx, authorizer.AttributesRecord{
		User:            caller,
		Verb:            attrs.Verb,
		Namespace:       attrs.Namespace,
		APIGroup:        attrs.Group,
		APIVersion:      attrs.Version,
		Resource:        attrs.Resource,
		Subresource:     attrs.Subresource,
		Name:            attrs.Name,
		ResourceRequest: true,
	})
	if decision == authorizer.DecisionAllow {
		return true, nil
	}
	return false, err
}
