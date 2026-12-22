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

package handlers

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/slok/kubewebhook/v2/pkg/model"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"

	storagev1alpha1 "github.com/deckhouse/state-snapshotter/api/v1alpha1"
)

func FuzzMCRValidate(f *testing.F) {
	// Seed 1: valid namespaced ConfigMap target with SAR allowed.
	f.Add("default", "v1", "ConfigMap", "cm-1", "alice", true)
	// Seed 2: own-namespace Namespace target (allowed) and foreign-namespace Namespace target (must reject).
	f.Add("default", "v1", "Namespace", "default", "alice", true)
	f.Add("default", "v1", "Namespace", "kube-system", "alice", true)
	// Seed 3: cluster-scoped Node target (must reject) and denied RBAC SAR (must reject).
	f.Add("default", "v1", "Node", "worker-1", "alice", true)
	f.Add("default", "v1", "ConfigMap", "cm-1", "bob", false)
	// Seed 4: boundary / malformed inputs (empty namespace, invalid apiVersion, empty fields).
	f.Add("", "v1", "ConfigMap", "cm-1", "alice", true)
	f.Add("default", "a/b/c", "CustomKind", "obj", "alice", true)
	f.Add("default", "apps/v1", "Policy", "", "", false)

	var allowSAR atomic.Bool
	mockClient := fake.NewSimpleClientset()
	setDiscoveryResources(
		mockClient,
		metav1.APIResource{Name: "configmaps", Kind: "ConfigMap", Namespaced: true},
		metav1.APIResource{Name: "nodes", Kind: "Node", Namespaced: false},
	)
	mockClient.PrependReactor("create", "subjectaccessreviews", func(_ ktesting.Action) (bool, runtime.Object, error) {
		return true, &authorizationv1.SubjectAccessReview{
			Status: authorizationv1.SubjectAccessReviewStatus{
				Allowed: allowSAR.Load(),
				Reason:  "fuzz-sar",
			},
		}, nil
	})
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	dynClient := dynamicfake.NewSimpleDynamicClient(scheme, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "cm-1",
			Namespace: "default",
		},
	})
	SetKubernetesClient(mockClient)
	SetDynamicClient(dynClient)

	f.Fuzz(func(t *testing.T, mcrNamespace, apiVersion, kind, targetName, username string, allow bool) {
		defer func() {
			mockClient.ClearActions()
			dynClient.ClearActions()
		}()
		if len(mcrNamespace) > 256 || len(apiVersion) > 256 || len(kind) > 256 || len(targetName) > 256 || len(username) > 256 {
			return
		}

		allowSAR.Store(allow)

		if kind != "" && kindToResourceNameFallback(kind) == "" {
			t.Fatalf("kindToResourceNameFallback(%q) returned empty string", kind)
		}

		mcr := &storagev1alpha1.ManifestCaptureRequest{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "fuzz-mcr",
				Namespace: mcrNamespace,
			},
			Spec: storagev1alpha1.ManifestCaptureRequestSpec{
				Targets: []storagev1alpha1.ManifestTarget{
					{
						APIVersion: apiVersion,
						Kind:       kind,
						Name:       targetName,
					},
				},
			},
		}

		arReview := &model.AdmissionReview{
			Operation: model.OperationCreate,
			UserInfo: authenticationv1.UserInfo{
				Username: username,
				Groups:   []string{"system:authenticated"},
			},
		}

		res, err := MCRValidate(context.Background(), arReview, mcr)
		if err != nil {
			t.Fatalf("MCRValidate returned unexpected error: %v", err)
		}
		if res == nil {
			t.Fatal("MCRValidate returned nil ValidatorResult")
		}

		if mcrNamespace == "" && res.Valid {
			t.Fatal("MCRValidate admitted ManifestCaptureRequest with empty namespace")
		}
		if apiVersion == "v1" && kind == "Namespace" && targetName != "" && targetName != mcrNamespace && res.Valid {
			t.Fatalf("MCRValidate admitted foreign Namespace target %q from namespace %q", targetName, mcrNamespace)
		}
		if apiVersion == "v1" && kind == "Node" && res.Valid {
			t.Fatal("MCRValidate admitted cluster-scoped Node target")
		}
		if !allow && res.Valid {
			t.Fatalf("MCRValidate admitted target when SubjectAccessReview denied access: ns=%q gv=%q kind=%q name=%q", mcrNamespace, apiVersion, kind, targetName)
		}
	})
}
