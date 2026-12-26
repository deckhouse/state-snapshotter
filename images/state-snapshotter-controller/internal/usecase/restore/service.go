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
	"fmt"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/deckhouse/sds-common-lib/logger"
	storagev1alpha1 "github.com/deckhouse/state-snapshotter/api/storage/v1alpha1"
	"github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/internal/usecase"
	"github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/pkg/snapshot"
	"github.com/deckhouse/state-snapshotter/pkg/snapshotsdk/restoreapi"
	"github.com/deckhouse/state-snapshotter/pkg/snapshotsdk/transform"
)

type Service struct {
	resolver   *Resolver
	loader     *Loader
	kubeClient client.Client
	// domainRestorer delegates the restore of domain snapshot subtrees to the domain controller's
	// aggregated apiserver. Nil means no domain delegation is configured: encountering a domain node
	// then fails closed (a domain subtree would otherwise be silently dropped). Core stays domain-free.
	domainRestorer DomainSubtreeRestorer
	// scopes tells namespaced kinds, the only ones a restore may emit, from the rest.
	scopes usecase.KindScopes
	log    logger.Logger
}

// NewService builds the restore compiler. domainRestorer delegates domain snapshot subtrees to the
// domain controller's aggregated apiserver (nil disables delegation); isDomainKind reports which
// snapshot kinds are domain-owned so the resolver stops at them and compileNode delegates (nil treats
// every kind as generic). Both are nil in focused tests and the generic-only path.
func NewService(kubeClient client.Client, archiveService *usecase.ArchiveService, domainRestorer DomainSubtreeRestorer, isDomainKind func(kind string) bool, scopes usecase.KindScopes, log logger.Logger) *Service {
	resolver := NewResolver(kubeClient)
	resolver.isDomainKind = isDomainKind
	return &Service{
		resolver:       resolver,
		loader:         NewLoader(kubeClient, archiveService),
		kubeClient:     kubeClient,
		domainRestorer: domainRestorer,
		scopes:         scopes,
		log:            log,
	}
}

// BuildManifestsWithDataRestoration is the restore compiler: it walks the Snapshot run tree and
// compiles apply-ready manifests bottom-up (post-order), rewriting data references so the output can
// be applied directly into the namespace of the addressed Snapshot. It never emits VolumeRestoreRequest
// or other control-plane objects.
//
// opts.Scope selects the depth: ScopeSubtree (default) walks the whole run-tree; ScopeNode resolves and
// compiles ONLY the root node (children are not read). An object filter (opts.FilterKind/Name) further
// narrows the output to a single object (valid only with ScopeNode; enforced by the handler).
//
// The output is not checked against the rights of the caller: it is for a caller who may download the
// manifests of the snapshot anyway. Everyone else is served by BuildReadableManifests.
func (s *Service) BuildManifestsWithDataRestoration(ctx context.Context, opts Options) ([]byte, error) {
	root, err := s.resolveRoot(ctx, opts)
	if err != nil {
		return nil, err
	}

	result, err := s.compileNode(ctx, root, outputCheck{lookup: s.scopes(), opts: opts})
	if err != nil {
		return nil, err
	}

	objects := result.Objects
	if opts.FilterKind != "" {
		objects, err = transform.FilterSingleObject(objects, opts, restoreSubject(root))
		if err != nil {
			return nil, err
		}
	}

	return encodeOutput(restoreapi.ReadableObjects{Objects: objects}, opts)
}

// resolveRoot resolves the addressed root node at the depth opts.Scope asks for: ScopeNode reads the
// addressed node alone, anything else walks the whole run tree.
func (s *Service) resolveRoot(ctx context.Context, opts Options) (*RestoreNode, error) {
	if opts.Scope == ScopeNode {
		return s.resolver.ResolveRestoreNodeOnlyRoot(ctx, opts.SnapshotNamespace, opts.SnapshotName)
	}
	return s.resolver.ResolveRestoreTree(ctx, opts.SnapshotNamespace, opts.SnapshotName)
}

// restoreSubject renders the addressed node identity ("<namespace>/<name>") for filter error messages.
func restoreSubject(root *RestoreNode) string {
	return fmt.Sprintf("%s/%s", root.SnapshotRef.Namespace, root.SnapshotRef.Name)
}

// compileNode compiles a RestoreNode in post-order: children are compiled first so their objects are
// emitted before the parent, then this node's manifests are loaded and compiled. A domain node is not
// compiled in-process: its whole subtree is delegated to the domain controller's aggregated apiserver.
func (s *Service) compileNode(ctx context.Context, node *RestoreNode, check outputCheck) (NodeResult, error) {
	if node.Domain {
		return s.compileCheckedDomainNode(ctx, node, check)
	}

	childObjects := make([]unstructured.Unstructured, 0)
	for _, child := range node.Children {
		childResult, err := s.compileNode(ctx, child, check)
		if err != nil {
			return NodeResult{}, err
		}
		childObjects = append(childObjects, childResult.Objects...)
	}

	raw, err := s.loader.LoadManifests(ctx, node.ManifestCheckpointName)
	if err != nil {
		return NodeResult{}, err
	}
	s.logSanitized(node, raw)
	nodeObjects, err := transformNodeObjects(node, raw)
	if err != nil {
		return NodeResult{}, err
	}
	captured := false
	if check.needsOrigin(ctx, nodeObjects) {
		captured, err = usecase.IsCapturedCheckpoint(ctx, s.kubeClient, node.ManifestCheckpointName)
		if err != nil {
			return NodeResult{}, err
		}
	}
	nodeObjects, err = s.keepNamespaced(ctx, node, nodeObjects, check, captured)
	if err != nil {
		return NodeResult{}, err
	}

	// Emit children before the parent (post-order output): leaf data objects (e.g. a disk) come
	// before objects that depend on them (e.g. a VM), which is friendlier for a straight apply.
	objects := make([]unstructured.Unstructured, 0, len(nodeObjects)+len(childObjects))
	objects = append(objects, childObjects...)
	objects = append(objects, nodeObjects...)
	return NodeResult{Node: node, Objects: objects}, nil
}

// outputCheck is the state of the scope check that belongs to one request.
type outputCheck struct {
	lookup usecase.KindScopeLookup
	opts   Options
	// keepUnserved leaves an object of a kind the cluster does not serve to the access check that follows,
	// which refuses it without naming it.
	keepUnserved bool
}

// skips reports whether the object filter discards obj later, so that it must not fail the request.
func (c outputCheck) skips(obj *unstructured.Unstructured) bool {
	return c.opts.FilterKind != "" && !transform.MatchesFilter(obj, c.opts)
}

// needsOrigin reports whether what to do with some of the objects depends on where they come from.
func (c outputCheck) needsOrigin(ctx context.Context, objects []unstructured.Unstructured) bool {
	for i := range objects {
		if c.skips(&objects[i]) {
			continue
		}
		scope, err := c.lookup(ctx, objects[i].GroupVersionKind())
		if err != nil || scope == usecase.KindUnknown || objects[i].IsList() {
			return true
		}
	}
	return false
}

// itemsScope returns KindClusterScoped if a client that applies obj as a list would apply an object of a
// cluster-scoped kind, and otherwise KindUnknown if the scope of some item is not known.
func (c outputCheck) itemsScope(ctx context.Context, obj *unstructured.Unstructured) usecase.KindScope {
	items, _ := obj.Object["items"].([]interface{})
	result := usecase.KindNamespaced
	for _, raw := range items {
		fields, ok := raw.(map[string]interface{})
		if !ok {
			continue
		}
		item := &unstructured.Unstructured{Object: fields}
		scope := usecase.KindNamespaced
		if gvk, ok := itemKind(obj, item); ok {
			var err error
			if scope, err = c.lookup(ctx, gvk); err != nil {
				scope = usecase.KindUnknown
			}
		}
		if scope != usecase.KindClusterScoped && item.IsList() {
			if nested := c.itemsScope(ctx, item); nested != usecase.KindNamespaced {
				scope = nested
			}
		}
		switch scope {
		case usecase.KindClusterScoped:
			return scope
		case usecase.KindUnknown:
			result = scope
		}
	}
	return result
}

// itemKind returns the kind a client applies an item of list as, and false if the item is not a Kubernetes
// object but other data, such as a reference to an object: that one has a kind but no metadata, and no client
// can apply it. The items of a typed list, such as RoleList, may omit both apiVersion and kind: the standard
// decoder takes them from the list.
func itemKind(list, item *unstructured.Unstructured) (schema.GroupVersionKind, bool) {
	if _, ok := item.Object["metadata"].(map[string]interface{}); !ok {
		return schema.GroupVersionKind{}, false
	}
	if item.GetAPIVersion() == "" && item.GetKind() == "" {
		kind, typed := strings.CutSuffix(list.GetKind(), "List")
		return schema.FromAPIVersionAndKind(list.GetAPIVersion(), kind), typed && kind != ""
	}
	return item.GroupVersionKind(), item.GetAPIVersion() != "" && item.GetKind() != ""
}

// keepNamespaced drops objects of cluster-scoped kinds from the compiled objects of a node, whatever node
// they come from: a namespace restore must not emit them. It covers the answers of other modules too, since
// they do not check scopes themselves. An archive stored before uploads were checked may hold such objects,
// so they are logged and dropped rather than failing the whole restore.
//
// What else is not emitted depends on where the manifests come from. An uploaded archive is not trusted: a
// list is dropped, because a client would apply its items unchecked, and an object whose scope is not known
// fails the request. The objects of a snapshot captured in this cluster were checked by the capture, so they
// are emitted with a warning: the removed CRD of one kind must not close access to the rest of the snapshot.
// The capture does not look inside an object, so the items of a captured one are checked here.
func (s *Service) keepNamespaced(ctx context.Context, node *RestoreNode, objects []unstructured.Unstructured, check outputCheck, captured bool) ([]unstructured.Unstructured, error) {
	kept := make([]unstructured.Unstructured, 0, len(objects))
	for i := range objects {
		obj := &objects[i]
		if check.skips(obj) {
			kept = append(kept, *obj)
			continue
		}
		gvk := obj.GroupVersionKind()
		scope, lookupErr := check.lookup(ctx, gvk)
		switch {
		case lookupErr == nil && scope == usecase.KindClusterScoped:
			s.logDropped(node, obj, "its kind is cluster-scoped")
			continue
		case lookupErr == nil && scope == usecase.KindNamespaced && !obj.IsList():
			kept = append(kept, *obj)
			continue
		case !captured && obj.IsList():
			s.logDropped(node, obj, "it is a list")
			continue
		case !captured && lookupErr != nil:
			return nil, fmt.Errorf("%w: cannot check %s %q of %s: %v", ErrUnavailable, gvk.Kind, obj.GetName(), nodeSubject(node), lookupErr)
		case !captured && check.keepUnserved:
			kept = append(kept, *obj)
			continue
		case !captured:
			return nil, fmt.Errorf(
				"%w: %s contains %s %q, but the cluster does not serve kind %s of %s: install the module or the CRD that provides it",
				ErrNotReady, nodeSubject(node), gvk.Kind, obj.GetName(), gvk.Kind, gvk.GroupVersion(),
			)
		}

		reason := ""
		if lookupErr != nil {
			reason = lookupErr.Error()
		} else if scope == usecase.KindUnknown {
			reason = "the cluster does not serve the kind"
		}
		if obj.IsList() {
			switch check.itemsScope(ctx, obj) {
			case usecase.KindClusterScoped:
				s.logDropped(node, obj, "its items contain an object of a cluster-scoped kind")
				continue
			case usecase.KindUnknown:
				if reason == "" {
					reason = "the scope of the kind of an item is not known"
				}
			}
		}
		if reason != "" {
			s.log.Warn("Emitted a captured object without checking the scope of its kind", "node", nodeSubject(node),
				"apiVersion", obj.GetAPIVersion(), "kind", obj.GetKind(), "name", obj.GetName(), "reason", reason)
		}
		kept = append(kept, *obj)
	}
	return kept, nil
}

// compileCheckedDomainNode delegates the node and checks the scopes of the answer.
//
// If the check depends on the origin of the objects, the answer has to be tied to the nodes whose origin is
// read: a snapshot may be recreated under the same name in between. So the subtree is asked for again, and
// the second answer is trusted only if the nodes are the same captured ones before and after it.
func (s *Service) compileCheckedDomainNode(ctx context.Context, node *RestoreNode, check outputCheck) (NodeResult, error) {
	result, err := s.compileDomainNode(ctx, node)
	if err != nil {
		return NodeResult{}, err
	}
	captured := false
	if check.needsOrigin(ctx, result.Objects) {
		before, err := s.capturedSubtree(ctx, node)
		if err != nil {
			return NodeResult{}, err
		}
		if before != nil {
			if result, err = s.compileDomainNode(ctx, node); err != nil {
				return NodeResult{}, err
			}
			after, err := s.capturedSubtree(ctx, node)
			if err != nil {
				return NodeResult{}, err
			}
			captured = slices.Equal(before, after)
		}
	}
	result.Objects, err = s.keepNamespaced(ctx, node, result.Objects, check, captured)
	return result, err
}

// capturedSubtree returns the identities of all nodes of a delegated subtree if every one of them was
// captured in this cluster, and nil otherwise. The answer of another module does not tell which node an
// object comes from, so one imported or missing node is enough for the subtree not to be trusted.
//
// It follows the same links as the module that compiles the subtree: the snapshot, the content it is bound
// to, which must point back at it, and the declared children. The origin is read from the checkpoint: only
// the controller writes it, and only the capture executor labels it as captured.
func (s *Service) capturedSubtree(ctx context.Context, node *RestoreNode) ([]string, error) {
	var identities []string
	visited := map[snapshot.ObjectRef]struct{}{}
	queue := []snapshot.ObjectRef{{APIVersion: node.SnapshotRef.APIVersion, Kind: node.SnapshotRef.Kind, Name: node.SnapshotRef.Name}}
	for len(queue) > 0 {
		ref := queue[0]
		queue = queue[1:]
		if _, ok := visited[ref]; ok {
			return nil, nil
		}
		visited[ref] = struct{}{}

		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(schema.FromAPIVersionAndKind(ref.APIVersion, ref.Kind))
		if found, err := s.getForOrigin(ctx, node.SnapshotRef.Namespace, ref.Name, obj); !found {
			return nil, err
		}
		contentName, _, _ := unstructured.NestedString(obj.Object, "status", "boundSnapshotContentName")
		if contentName == "" {
			return nil, nil
		}
		content := &storagev1alpha1.SnapshotContent{}
		if found, err := s.getForOrigin(ctx, "", contentName, content); !found {
			return nil, err
		}
		owner := content.Spec.SnapshotRef
		if owner == nil || owner.UID == "" || owner.UID != obj.GetUID() || owner.APIVersion != ref.APIVersion || owner.Kind != ref.Kind ||
			owner.Namespace != node.SnapshotRef.Namespace || owner.Name != ref.Name {
			return nil, nil
		}
		captured, err := usecase.IsCapturedCheckpoint(ctx, s.kubeClient, content.Status.ManifestCheckpointName)
		if err != nil || !captured {
			return nil, err
		}
		identities = append(identities, strings.Join([]string{string(obj.GetUID()), string(content.UID), content.Status.ManifestCheckpointName}, "/"))
		queue = append(queue, childSnapshotRefs(obj)...)
	}
	return identities, nil
}

// getForOrigin reports whether the object exists. One of a kind the cluster does not serve does not.
func (s *Service) getForOrigin(ctx context.Context, namespace, name string, obj client.Object) (bool, error) {
	err := s.kubeClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, obj)
	if err == nil {
		return true, nil
	}
	if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
		return false, nil
	}
	return false, fmt.Errorf("find out whether %s is captured or imported: %v", name, err)
}

// logSanitized logs the stored objects the restore sanitizer drops. The
// Namespace that capture itself puts into a Snapshot node is expected there and is not logged.
func (s *Service) logSanitized(node *RestoreNode, stored []unstructured.Unstructured) {
	expected := true
	for i := range stored {
		obj := &stored[i]
		switch {
		case usecase.IsNamespaceObject(obj):
			if expected && obj.GetNamespace() == "" {
				expected = false
				continue
			}
			s.logDropped(node, obj, "an extra Namespace")
		case obj.GetNamespace() == "":
			s.logDropped(node, obj, "it has no namespace")
		case transform.IsControlPlaneKind(obj.GetKind()):
			s.logDropped(node, obj, "it is a part of the snapshot machinery")
		}
	}
}

func (s *Service) logDropped(node *RestoreNode, obj *unstructured.Unstructured, reason string) {
	s.log.Warn("Dropped an object from the restore manifests", "reason", reason, "node", nodeSubject(node),
		"apiVersion", obj.GetAPIVersion(), "kind", obj.GetKind(), "name", obj.GetName())
}

func nodeSubject(node *RestoreNode) string {
	return fmt.Sprintf("%s %s/%s", node.SnapshotRef.Kind, node.SnapshotRef.Namespace, node.SnapshotRef.Name)
}

// compileDomainNode delegates a domain snapshot subtree to the domain controller's aggregated
// apiserver (it resolves and compiles its own subtree, fetching base manifests from core). The
// returned objects are already apply-ready; they are spliced as this node's result. It fails closed
// when no delegate is configured rather than silently dropping the subtree.
func (s *Service) compileDomainNode(ctx context.Context, node *RestoreNode) (NodeResult, error) {
	if s.domainRestorer == nil {
		return NodeResult{}, fmt.Errorf(
			"%w: domain snapshot %s %s/%s requires the domain restore delegate, which is not configured",
			ErrContractViolation, node.SnapshotRef.Kind, node.SnapshotRef.Namespace, node.SnapshotRef.Name,
		)
	}
	gvk := schema.FromAPIVersionAndKind(node.SnapshotRef.APIVersion, node.SnapshotRef.Kind)
	objects, err := s.domainRestorer.RestoreDomainSubtree(ctx, gvk, node.SnapshotRef.Namespace, node.SnapshotRef.Name)
	if err != nil {
		return NodeResult{}, fmt.Errorf(
			"delegate domain restore for %s %s/%s: %w",
			node.SnapshotRef.Kind, node.SnapshotRef.Namespace, node.SnapshotRef.Name, err,
		)
	}
	return NodeResult{Node: node, Objects: objects}, nil
}

func encodeOutput(output restoreapi.ReadableObjects, opts Options) ([]byte, error) {
	if len(output.UnreadableKinds) > 0 && !opts.OmitUnreadable {
		// Refused for the caller's rights whatever else is wrong with the output.
		return restoreapi.EncodeOutput(output, opts)
	}
	seen := make(map[string]struct{})
	for i := range output.Objects {
		obj := &output.Objects[i]
		namespace := obj.GetNamespace()
		if namespace == "" {
			namespace = "_cluster"
		}
		key := fmt.Sprintf("%s|%s|%s|%s", obj.GetAPIVersion(), obj.GetKind(), namespace, obj.GetName())
		if _, exists := seen[key]; exists {
			return nil, fmt.Errorf("%w: duplicate object %s", ErrContractViolation, key)
		}
		seen[key] = struct{}{}
	}
	return restoreapi.EncodeOutput(output, opts)
}
