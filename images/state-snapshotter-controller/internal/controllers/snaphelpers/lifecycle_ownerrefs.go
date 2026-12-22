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

package snaphelpers

import (
	"context"
	"fmt"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/deckhouse/state-snapshotter/api/names"
	storagev1alpha1 "github.com/deckhouse/state-snapshotter/api/storage/v1alpha1"
	deckhousev1alpha1 "github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/internal/deckhouseio/v1alpha1"
	"github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/pkg/config"
	"github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/pkg/snapshot"
)

// RootObjectKeeperName returns the deterministic root ObjectKeeper name for a snapshot object, keyed by
// its UID (unified scheme, see api/names). The OK is looked up after the Snapshot is gone by
// listing ObjectKeepers and matching FollowObjectRef (see aggregated retained-content lookup), so the
// name need not be derivable from namespace/name.
func RootObjectKeeperName(snapshotUID types.UID) string {
	return names.ObjectKeeperName(snapshotUID)
}

// RootObjectKeeperTTL returns the configured retention, including zero.
// A nil config or negative value uses the default.
func RootObjectKeeperTTL(cfg *config.Options) time.Duration {
	if cfg != nil && cfg.SnapshotTTLAfterDelete >= 0 {
		return cfg.SnapshotTTLAfterDelete
	}
	return config.DefaultSnapshotTTLAfterDelete
}

// EnsureRootObjectKeeperWithTTL creates the root ObjectKeeper with the configured retention.
// Existing keepers retain their mode and TTL when configuration changes.
func EnsureRootObjectKeeperWithTTL(
	ctx context.Context,
	c client.Client,
	apiReader client.Reader,
	cfg *config.Options,
	snapshotObj client.Object,
	snapshotGVK schema.GroupVersionKind,
) (*deckhousev1alpha1.ObjectKeeper, ctrl.Result, error) {
	if snapshotObj.GetUID() == "" {
		return nil, ctrl.Result{RequeueAfter: RequeueAfterWrite}, nil
	}
	name := RootObjectKeeperName(snapshotObj.GetUID())
	want := deckhousev1alpha1.ObjectKeeperSpec{
		Mode: ObjectKeeperModeFollowObject,
		FollowObjectRef: &deckhousev1alpha1.FollowObjectRef{
			APIVersion: snapshotGVK.GroupVersion().String(),
			Kind:       snapshotGVK.Kind,
			Namespace:  snapshotObj.GetNamespace(),
			Name:       snapshotObj.GetName(),
			UID:        string(snapshotObj.GetUID()),
		},
	}

	ok := new(deckhousev1alpha1.ObjectKeeper)
	err := c.Get(ctx, client.ObjectKey{Name: name}, ok)
	if err == nil {
		if err := validateRootObjectKeeper(name, ok, want); err != nil {
			return nil, ctrl.Result{}, err
		}
		return ok, ctrl.Result{}, nil
	}
	if client.IgnoreNotFound(err) != nil {
		return nil, ctrl.Result{}, err
	}

	ok = &deckhousev1alpha1.ObjectKeeper{
		TypeMeta: metav1.TypeMeta{
			APIVersion: DeckhouseAPIVersion,
			Kind:       KindObjectKeeper,
		},
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       want,
	}
	return createRootObjectKeeperWithTTL(ctx, c, apiReader, cfg, ok)
}

func createRootObjectKeeperWithTTL(
	ctx context.Context,
	c client.Client,
	apiReader client.Reader,
	cfg *config.Options,
	ok *deckhousev1alpha1.ObjectKeeper,
) (*deckhousev1alpha1.ObjectKeeper, ctrl.Result, error) {
	if ttl := RootObjectKeeperTTL(cfg); ttl > 0 {
		ok.Spec.Mode = ObjectKeeperModeFollowObjectWithTTL
		ok.Spec.TTL = &metav1.Duration{Duration: ttl}
	}
	if err := c.Create(ctx, ok); err != nil && !apierrors.IsAlreadyExists(err) {
		return nil, ctrl.Result{}, err
	}
	reader := apiReader
	if reader == nil {
		reader = c
	}
	stored := new(deckhousev1alpha1.ObjectKeeper)
	if err := reader.Get(ctx, client.ObjectKeyFromObject(ok), stored); err != nil {
		return nil, ctrl.Result{RequeueAfter: 200 * time.Millisecond}, nil
	}
	if err := validateRootObjectKeeper(ok.Name, stored, ok.Spec); err != nil {
		return nil, ctrl.Result{}, err
	}
	return stored, ctrl.Result{}, nil
}

func validateRootObjectKeeper(name string, ok *deckhousev1alpha1.ObjectKeeper, want deckhousev1alpha1.ObjectKeeperSpec) error {
	if ok.Spec.FollowObjectRef == nil || want.FollowObjectRef == nil {
		return fmt.Errorf("ObjectKeeper %s has no FollowObjectRef", name)
	}
	gotRef := ok.Spec.FollowObjectRef
	wantRef := want.FollowObjectRef
	if gotRef.APIVersion != wantRef.APIVersion ||
		gotRef.Kind != wantRef.Kind ||
		gotRef.Namespace != wantRef.Namespace ||
		gotRef.Name != wantRef.Name ||
		gotRef.UID != wantRef.UID {
		return fmt.Errorf("ObjectKeeper %s belongs to another snapshot-run", name)
	}
	return nil
}

func RootObjectKeeperOwnerReference(ok *deckhousev1alpha1.ObjectKeeper) metav1.OwnerReference {
	controller := true
	return metav1.OwnerReference{
		APIVersion: DeckhouseAPIVersion,
		Kind:       KindObjectKeeper,
		Name:       ok.Name,
		UID:        ok.UID,
		Controller: &controller,
	}
}

func SnapshotContentOwnerReference(content *storagev1alpha1.SnapshotContent) metav1.OwnerReference {
	controller := true
	return metav1.OwnerReference{
		APIVersion: storagev1alpha1.SchemeGroupVersion.String(),
		Kind:       "SnapshotContent",
		Name:       content.Name,
		UID:        content.UID,
		Controller: &controller,
	}
}

func EnsureLifecycleOwnerRef(ctx context.Context, c client.Client, obj client.Object, desired metav1.OwnerReference) (bool, error) {
	refs, changed, err := lifecycleOwnerRefs(obj.GetOwnerReferences(), desired)
	if err != nil {
		return false, fmt.Errorf("%s/%s: %w", obj.GetNamespace(), obj.GetName(), err)
	}
	if !changed {
		return false, nil
	}
	base := obj.DeepCopyObject().(client.Object)
	obj.SetOwnerReferences(refs)
	return true, c.Patch(ctx, obj, client.MergeFrom(base))
}

func lifecycleOwnerRefs(existing []metav1.OwnerReference, desired metav1.OwnerReference) ([]metav1.OwnerReference, bool, error) {
	out := make([]metav1.OwnerReference, 0, len(existing)+1)
	desiredSet := false
	for _, ref := range existing {
		if isLifecycleOwnerRef(ref) {
			if ownerRefSameIdentity(ref, desired) {
				if !desiredSet {
					out = append(out, desired)
					desiredSet = true
				}
				continue
			}
			return nil, false, fmt.Errorf("conflicting lifecycle ownerRef %s/%s", ref.Kind, ref.Name)
		}
		out = append(out, ref)
	}
	if !desiredSet {
		out = append(out, desired)
	}
	return out, !OwnerReferencesEqual(existing, out), nil
}

// isLifecycleOwnerRef reports whether a reference is one of the kinds that own an object's lifetime, as
// opposed to the unrelated references this module preserves untouched. It decides two things at once: which
// existing reference a new lifecycle owner replaces, and which one conflicts with it.
//
// KindVolumeSnapshotContent is on the list because the content of a snapshot this module did not create is
// owned by that snapshot's artifact (genericbinder.isArtifactOwnedRoot). Leaving it off would not merely
// misclassify it — the reference would be read as unrelated and kept, and the next lifecycle owner would be
// appended beside it, giving the object two references with controller=true, which the API server rejects.
func isLifecycleOwnerRef(ref metav1.OwnerReference) bool {
	if ref.Kind == KindObjectKeeper || ref.Kind == "SnapshotContent" || ref.Kind == snapshot.KindVolumeSnapshotContent {
		return true
	}
	return strings.HasSuffix(ref.Kind, "Snapshot")
}

func ownerRefSameIdentity(ref, desired metav1.OwnerReference) bool {
	return ref.APIVersion == desired.APIVersion &&
		ref.Kind == desired.Kind &&
		ref.Name == desired.Name &&
		(ref.UID == "" || desired.UID == "" || ref.UID == desired.UID)
}

func SnapshotParentOwnerRef(obj client.Object) *metav1.OwnerReference {
	for _, ref := range obj.GetOwnerReferences() {
		if strings.HasSuffix(ref.Kind, "Snapshot") {
			refCopy := ref
			return &refCopy
		}
	}
	return nil
}

// ResolveParentSnapshotContent returns the SnapshotContent bound to the parent snapshot of child: the
// content a child content is owned by, and the one it inherits spec.deletionPolicy from. It returns nil
// without an error when child has no parent snapshot, and pending=true while the parent has not bound a
// content yet.
func ResolveParentSnapshotContent(ctx context.Context, c client.Client, child client.Object) (*storagev1alpha1.SnapshotContent, bool, error) {
	parentRef := SnapshotParentOwnerRef(child)
	if parentRef == nil {
		return nil, false, nil
	}

	var parentContentName string
	switch {
	case parentRef.APIVersion == storagev1alpha1.SchemeGroupVersion.String() && parentRef.Kind == KindSnapshot:
		parent := &storagev1alpha1.Snapshot{}
		if err := c.Get(ctx, client.ObjectKey{Namespace: child.GetNamespace(), Name: parentRef.Name}, parent); err != nil {
			return nil, false, err
		}
		if parentRef.UID != "" && parent.UID != parentRef.UID {
			return nil, false, fmt.Errorf("parent Snapshot %s/%s UID mismatch", child.GetNamespace(), parentRef.Name)
		}
		parentContentName = parent.Status.BoundSnapshotContentName
	default:
		gv, err := schema.ParseGroupVersion(parentRef.APIVersion)
		if err != nil {
			return nil, false, err
		}
		parent := &unstructured.Unstructured{}
		parent.SetGroupVersionKind(gv.WithKind(parentRef.Kind))
		if err := c.Get(ctx, client.ObjectKey{Namespace: child.GetNamespace(), Name: parentRef.Name}, parent); err != nil {
			return nil, false, err
		}
		if parentRef.UID != "" && parent.GetUID() != parentRef.UID {
			return nil, false, fmt.Errorf("parent %s %s/%s UID mismatch", parentRef.Kind, child.GetNamespace(), parentRef.Name)
		}
		name, _, err := unstructured.NestedString(parent.Object, "status", "boundSnapshotContentName")
		if err != nil {
			return nil, false, err
		}
		parentContentName = name
	}
	if parentContentName == "" {
		return nil, true, nil
	}
	parentContent := &storagev1alpha1.SnapshotContent{}
	if err := c.Get(ctx, client.ObjectKey{Name: parentContentName}, parentContent); err != nil {
		return nil, false, err
	}
	return parentContent, false, nil
}

func OwnerReferencesEqual(left, right []metav1.OwnerReference) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i].APIVersion != right[i].APIVersion ||
			left[i].Kind != right[i].Kind ||
			left[i].Name != right[i].Name ||
			left[i].UID != right[i].UID {
			return false
		}
		leftController := left[i].Controller != nil && *left[i].Controller
		rightController := right[i].Controller != nil && *right[i].Controller
		if leftController != rightController {
			return false
		}
	}
	return true
}
