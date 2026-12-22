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
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	storagev1alpha1 "github.com/deckhouse/state-snapshotter/api/storage/v1alpha1"
	deckhousev1alpha1 "github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/internal/deckhouseio/v1alpha1"
	"github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/pkg/config"
)

func TestRootObjectKeeperNameIsDNS1123Safe(t *testing.T) {
	uids := []types.UID{
		"snap-uid-1",
		"example.deckhouse.io/v1alpha1|WidgetSnapshot|ns1/snap",
	}
	for _, uid := range uids {
		got := RootObjectKeeperName(uid)
		if errs := validation.IsDNS1123Subdomain(got); len(errs) > 0 {
			t.Fatalf("RootObjectKeeperName(%q) produced invalid metadata.name %q: %v", uid, got, errs)
		}
	}
	// Deterministic per UID; distinct UIDs give distinct names.
	firstA := RootObjectKeeperName("a")
	secondA := RootObjectKeeperName("a")
	if firstA != secondA {
		t.Fatal("RootObjectKeeperName not deterministic")
	}
	if RootObjectKeeperName("a") == RootObjectKeeperName("b") {
		t.Fatal("RootObjectKeeperName collides for distinct UIDs")
	}
}

func TestLifecycleOwnerRefsPreservesUnrelatedRefs(t *testing.T) {
	unrelated := metav1.OwnerReference{APIVersion: "example.io/v1", Kind: "AuditAnchor", Name: "audit"}
	desired := metav1.OwnerReference{APIVersion: DeckhouseAPIVersion, Kind: KindObjectKeeper, Name: "ret-snap", Controller: boolPtr(true)}

	got, changed, err := lifecycleOwnerRefs([]metav1.OwnerReference{unrelated}, desired)
	if err != nil {
		t.Fatalf("lifecycleOwnerRefs failed: %v", err)
	}
	if !changed {
		t.Fatal("expected lifecycleOwnerRefs to report changed")
	}
	assertOwnerRefPresentInLifecycleTest(t, got, unrelated.APIVersion, unrelated.Kind, unrelated.Name)
	assertOwnerRefPresentInLifecycleTest(t, got, desired.APIVersion, desired.Kind, desired.Name)
}

func TestLifecycleOwnerRefsIsIdempotent(t *testing.T) {
	desired := metav1.OwnerReference{APIVersion: DeckhouseAPIVersion, Kind: KindObjectKeeper, Name: "ret-snap", UID: "ok-uid", Controller: boolPtr(true)}

	got, changed, err := lifecycleOwnerRefs([]metav1.OwnerReference{desired}, desired)
	if err != nil {
		t.Fatalf("lifecycleOwnerRefs failed: %v", err)
	}
	if changed {
		t.Fatalf("expected idempotent desired ownerRef, got changed refs %#v", got)
	}
}

func TestLifecycleOwnerRefsRejectsAnySnapshotOwnerForContentHandoff(t *testing.T) {
	existing := []metav1.OwnerReference{{
		APIVersion: "custom.deckhouse.io/v1",
		Kind:       "ArbitrarySnapshot",
		Name:       "child-snapshot",
		Controller: boolPtr(true),
	}}
	desired := metav1.OwnerReference{APIVersion: storagev1alpha1.SchemeGroupVersion.String(), Kind: "SnapshotContent", Name: "parent-content", Controller: boolPtr(true)}

	if _, _, err := lifecycleOwnerRefs(existing, desired); err == nil {
		t.Fatal("expected Snapshot -> SnapshotContent lifecycle handoff to fail closed")
	}
}

func TestLifecycleOwnerRefsRejectsConflictingObjectKeeper(t *testing.T) {
	existing := []metav1.OwnerReference{{
		APIVersion: DeckhouseAPIVersion,
		Kind:       KindObjectKeeper,
		Name:       "ret-old",
		UID:        "old-uid",
		Controller: boolPtr(true),
	}}
	desired := metav1.OwnerReference{APIVersion: DeckhouseAPIVersion, Kind: KindObjectKeeper, Name: "ret-new", UID: "new-uid", Controller: boolPtr(true)}

	if _, _, err := lifecycleOwnerRefs(existing, desired); err == nil {
		t.Fatal("expected conflicting ObjectKeeper ownerRef to fail closed")
	}
}

func TestLifecycleOwnerRefsRejectsConflictingParentSnapshotContent(t *testing.T) {
	existing := []metav1.OwnerReference{{
		APIVersion: storagev1alpha1.SchemeGroupVersion.String(),
		Kind:       "SnapshotContent",
		Name:       "old-parent",
		UID:        "old-uid",
		Controller: boolPtr(true),
	}}
	desired := metav1.OwnerReference{APIVersion: storagev1alpha1.SchemeGroupVersion.String(), Kind: "SnapshotContent", Name: "new-parent", UID: "new-uid", Controller: boolPtr(true)}

	if _, _, err := lifecycleOwnerRefs(existing, desired); err == nil {
		t.Fatal("expected conflicting parent SnapshotContent ownerRef to fail closed")
	}
}

// The content of a snapshot this module did not create is owned by that snapshot's CSI artifact, so a
// VolumeSnapshotContent reference counts as a lifecycle owner like any other. Were it read as unrelated, it
// would be kept and the next lifecycle owner appended beside it — two controller references on one object,
// which the API server rejects. Instead it is idempotent against itself and conflicts with a keeper.
func TestLifecycleOwnerRefsTreatsTheBoundArtifactAsALifecycleOwner(t *testing.T) {
	artifact := metav1.OwnerReference{
		APIVersion: "snapshot.storage.k8s.io/v1",
		Kind:       "VolumeSnapshotContent",
		Name:       "snapcontent-1",
		UID:        "snapcontent-1-uid",
		Controller: boolPtr(true),
	}

	got, changed, err := lifecycleOwnerRefs([]metav1.OwnerReference{artifact}, artifact)
	if err != nil {
		t.Fatalf("lifecycleOwnerRefs failed: %v", err)
	}
	if changed || len(got) != 1 {
		t.Fatalf("re-applying the artifact owner must be a no-op; changed=%v refs=%#v", changed, got)
	}

	keeper := metav1.OwnerReference{APIVersion: DeckhouseAPIVersion, Kind: KindObjectKeeper, Name: "ret-snap", UID: "ok-uid", Controller: boolPtr(true)}
	if _, _, err := lifecycleOwnerRefs([]metav1.OwnerReference{artifact}, keeper); err == nil {
		t.Fatal("expected a keeper over an artifact-owned content to fail closed rather than add a second controller ref")
	}
}

func TestLifecycleOwnerRefsAllowsSameOwnerUIDCompletion(t *testing.T) {
	existing := []metav1.OwnerReference{{
		APIVersion: DeckhouseAPIVersion,
		Kind:       KindObjectKeeper,
		Name:       "ret-snap",
		Controller: boolPtr(true),
	}}
	desired := metav1.OwnerReference{APIVersion: DeckhouseAPIVersion, Kind: KindObjectKeeper, Name: "ret-snap", UID: "ok-uid", Controller: boolPtr(true)}

	got, changed, err := lifecycleOwnerRefs(existing, desired)
	if err != nil {
		t.Fatalf("lifecycleOwnerRefs failed: %v", err)
	}
	if !changed {
		t.Fatal("expected UID completion to report changed")
	}
	if len(got) != 1 || got[0].UID != desired.UID {
		t.Fatalf("expected desired ownerRef with completed UID, got %#v", got)
	}
}

func assertOwnerRefPresentInLifecycleTest(t *testing.T, refs []metav1.OwnerReference, apiVersion, kind, name string) {
	t.Helper()
	for _, ref := range refs {
		if ref.APIVersion == apiVersion && ref.Kind == kind && ref.Name == name {
			return
		}
	}
	t.Fatalf("expected ownerRef %s/%s/%s in %#v", apiVersion, kind, name, refs)
}

func boolPtr(v bool) *bool {
	return &v
}

var _ = DescribeTable("root ObjectKeeper retention remains fixed after creation",
	func(ctx SpecContext, initial *config.Options, changedTTL time.Duration, wantMode string, wantTTL *metav1.Duration) {
		scheme := runtime.NewScheme()
		Expect(deckhousev1alpha1.AddToScheme(scheme)).To(Succeed())
		c := fake.NewClientBuilder().WithScheme(scheme).Build()
		snapshot := &storagev1alpha1.Snapshot{Name: "snapshot", Namespace: "test", UID: "snapshot-uid"}
		gvk := storagev1alpha1.SchemeGroupVersion.WithKind(KindSnapshot)

		original, result, err := EnsureRootObjectKeeperWithTTL(ctx, c, c, initial, snapshot, gvk)
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(BeZero())
		Expect(original.Spec.Mode).To(Equal(wantMode))
		Expect(original.Spec.TTL).To(Equal(wantTTL))
		Expect(original.Spec.FollowObjectRef).To(Equal(&deckhousev1alpha1.FollowObjectRef{
			APIVersion: gvk.GroupVersion().String(), Kind: gvk.Kind,
			Namespace: snapshot.Namespace, Name: snapshot.Name, UID: string(snapshot.UID),
		}))
		Expect(original.ResourceVersion).NotTo(BeEmpty())

		changed := &config.Options{SnapshotTTLAfterDelete: changedTTL}
		keeper, result, err := EnsureRootObjectKeeperWithTTL(ctx, c, c, changed, snapshot, gvk)
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(BeZero())
		Expect(keeper.Spec).To(Equal(original.Spec))

		stored := new(deckhousev1alpha1.ObjectKeeper)
		Expect(c.Get(ctx, client.ObjectKeyFromObject(original), stored)).To(Succeed())
		Expect(stored.Spec).To(Equal(original.Spec))
		Expect(stored.ResourceVersion).To(Equal(original.ResourceVersion))
	},
	Entry("disables retention without a config", (*config.Options)(nil), 48*time.Hour,
		ObjectKeeperModeFollowObject, (*metav1.Duration)(nil)),
	Entry("keeps retention disabled when a TTL is enabled", new(config.Options), 48*time.Hour,
		ObjectKeeperModeFollowObject, (*metav1.Duration)(nil)),
	Entry("keeps the original TTL when retention is disabled", &config.Options{SnapshotTTLAfterDelete: 168 * time.Hour}, time.Duration(0),
		ObjectKeeperModeFollowObjectWithTTL, &metav1.Duration{Duration: 168 * time.Hour}),
	Entry("keeps a custom TTL when the configured duration changes", &config.Options{SnapshotTTLAfterDelete: 48 * time.Hour}, 24*time.Hour,
		ObjectKeeperModeFollowObjectWithTTL, &metav1.Duration{Duration: 48 * time.Hour}),
)

var _ = DescribeTable("concurrent root keeper creators preserve the winner",
	func(ctx SpecContext, winnerUID string, wantErr bool) {
		scheme := runtime.NewScheme()
		Expect(storagev1alpha1.AddToScheme(scheme)).To(Succeed())
		Expect(deckhousev1alpha1.AddToScheme(scheme)).To(Succeed())
		root := &storagev1alpha1.Snapshot{Name: "snap", Namespace: "test", UID: "snapshot-uid"}
		var winner *deckhousev1alpha1.ObjectKeeper
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(root).WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				created, ok := obj.(*deckhousev1alpha1.ObjectKeeper)
				Expect(ok).To(BeTrue())
				keeper := created.DeepCopy()
				keeper.Spec.FollowObjectRef.UID = winnerUID
				keeper.Spec.Mode = ObjectKeeperModeFollowObjectWithTTL
				keeper.Spec.TTL = &metav1.Duration{Duration: 2 * time.Hour}
				Expect(c.Create(ctx, keeper)).To(Succeed())
				winner = keeper.DeepCopy()
				return c.Create(ctx, obj, opts...)
			},
		}).Build()
		got, _, err := EnsureRootObjectKeeperWithTTL(ctx, c, c, new(config.Options), root, storagev1alpha1.SchemeGroupVersion.WithKind(KindSnapshot))
		if wantErr {
			Expect(err).To(HaveOccurred())
			Expect(got).To(BeNil())
		}
		if !wantErr {
			Expect(err).NotTo(HaveOccurred())
			Expect(got).To(Equal(winner))
		}
		stored := new(deckhousev1alpha1.ObjectKeeper)
		Expect(c.Get(ctx, client.ObjectKeyFromObject(winner), stored)).To(Succeed())
		Expect(stored).To(Equal(winner))
	},
	Entry("AlreadyExists returns the matching winner", "snapshot-uid", false),
	Entry("AlreadyExists rejects a foreign winner without overwriting it", "foreign-uid", true),
)
