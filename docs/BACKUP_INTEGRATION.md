---
title: "Backup integration"
description: "How to configure external-system access, create and download a backup, load it into a cluster, and restore state."
weight: 30
---

An external backup system uses the `state-snapshotter` module through the Kubernetes API server to create and upload
backups and restore state from an uploaded snapshot.

## Integration scope

This section lists what the integration described on this page covers and what it leaves to the external system or to
other documentation.

### What the integration covers

The integration consists of four operations:

1. [Create a snapshot](#creating-a-snapshot).
1. [Check that the snapshot succeeded](#checking-the-snapshot-state).
1. [Download the snapshot](#downloading-a-snapshot): node manifests and volume data.
1. [Load the snapshot back into a cluster](#loading-a-backup-into-a-cluster).

In addition, the module lets you read a snapshot subtree prepared for applying. This is described in
[Reading a snapshot for restoration](#reading-a-snapshot-for-restoration).

All operations are ordinary HTTP requests to the Kubernetes API server and ordinary Kubernetes objects. No client
library is required.

A namespace snapshot is created by a Snapshot object and captures the namespace in which the object is created, once. The Snapshot
spec is immutable: a new capture requires a new Snapshot. The external system addresses only namespaced objects and
their subresources, with two exceptions: it reads the cluster-scoped CustomSnapshotDefinition (CSD) objects to learn which
resources can be [captured individually](#snapshots-of-individual-resources), and it requests the API discovery of the
API group of a node kind, `GET /apis/{group}/{version}`, which every authenticated client may call without additional
roles.

### What the integration does not cover

The following is not part of the integration:

- **Applying restored objects.** The read described in
  [Reading a snapshot for restoration](#reading-a-snapshot-for-restoration) returns objects prepared for applying.
  The client applies the objects itself, chooses the order, and decides what to do with objects that already exist in
  the namespace. To restore the state without this logic, use the Deckhouse web UI or the `d8 snapshot restore`
  command.
- **The protocol for transferring volume bytes.** This page describes creating a DataExport or DataImport and tracking
  their state. The HTTP endpoints, the transfer modes, the `finished` call and the status fields with the address belong
  to the [`storage-foundation`](/modules/storage-foundation/) module and are described in
  [Export and import HTTP API](/modules/storage-foundation/advanced_usage.html#export-and-import-http-api).
- **The contents of nodes contributed by other modules.** A subtree created by another Deckhouse Platform module, for
  example virtual machines and their disks, is traversed, downloaded and loaded through the endpoint group of its kind,
  as described in [Snapshot tree and node API](#snapshot-tree-and-node-api) and [Nodes of kinds not known in
  advance](#nodes-of-kinds-not-known-in-advance), and its volume data is transferred in the same way as the data of a
  VolumeSnapshot node. What such nodes contain is described in the documentation of that module.
- **Renaming nodes while loading.** Load the tree under the node names it was captured with. Loading with other
  node names is not described.
- **The internal objects of the module.** The cluster-scoped objects that hold the captured data, their format and their
  cleanup can change in any version. The roles from
  [Configuring external-system access to the cluster](#configuring-external-system-access-to-the-cluster) do not grant
  access to them.
- **The storage format.** The operations above do not require a particular format: the external system can keep the
  transferred content in its own storage. The archive format shared by `d8` and the Deckhouse web UI is described in
  [Working with snapshot archives](snapshot_archives.html). If the external system stores snapshots in it, an archive
  it assembles can be uploaded with `d8` or the web UI, and an archive exported by them can be put into its storage as
  is.

## Configuring external-system access to the cluster

Create a dedicated ServiceAccount in every namespace the external system must access and bind the backup agent
ClusterRole to it with a RoleBinding. The RoleBinding limits the granted permissions to its namespace.

The ClusterRole name depends on the Deckhouse Platform version: use `d8:state-snapshotter:backup-agent` for version 1.78
and later, and `d8:use:capability:module:state-snapshotter:backup_agent` for versions 1.76.9 through 1.77.

Example for the `my-app` namespace:

```yaml
apiVersion: v1
kind: ServiceAccount
metadata:
  name: backup-agent
  namespace: my-app
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: backup-agent
  namespace: my-app
subjects:
  - kind: ServiceAccount
    name: backup-agent
    namespace: my-app
roleRef:
  kind: ClusterRole
  name: <BACKUP_AGENT_CLUSTER_ROLE>
  apiGroup: rbac.authorization.k8s.io
```

Replace `<BACKUP_AGENT_CLUSTER_ROLE>` with the ClusterRole name for the installed Deckhouse Platform version. This role
grants the `state-snapshotter` permissions to create and read snapshots, download and upload snapshot nodes, and read
snapshot contents for restoration. The role also grants the same permissions for snapshots of other kinds, such as
snapshots of virtual machines and their disks, if the modules that provide these snapshot kinds are enabled. Volume-data
transfer additionally requires the `storage-foundation` capability `transfer_volume_data` (a named set of module
permissions granted by a separate ClusterRole). If the external system needs only some operations, bind the individual
roles from the table:

| Rights | Deckhouse Platform 1.78 and later | Deckhouse Platform 1.76.9 through 1.77 |
|---|---|---|
| Read Snapshot, VolumeSnapshot and their statuses to walk the snapshot tree | `d8:namespace-capability:state-snapshotter:view_snapshots` | `d8:use:capability:module:state-snapshotter:view_snapshots` |
| Create and delete a Snapshot. Update is not supported because the Snapshot spec is immutable. Deleting a Snapshot deletes the whole snapshot tree | `d8:namespace-capability:state-snapshotter:manage_snapshots` | `d8:use:capability:module:state-snapshotter:manage_snapshots` |
| Read a node's manifests through the endpoints of both groups | `d8:namespace-capability:state-snapshotter:download_snapshots` | `d8:use:capability:module:state-snapshotter:download_snapshots` |
| Upload node manifests through the endpoints of both groups and create VolumeSnapshot objects for PVC snapshots and during import | `d8:namespace-capability:state-snapshotter:upload_snapshots` | `d8:use:capability:module:state-snapshotter:upload_snapshots` |
| Read a snapshot subtree for restoration through the endpoints of both groups | `d8:namespace-capability:state-snapshotter:restore_snapshots` | `d8:use:capability:module:state-snapshotter:restore_snapshots` |
| Create DataExport and DataImport objects and transfer volume data through their HTTP endpoints | `d8:namespace-capability:storage-foundation:transfer_volume_data` | `d8:use:capability:module:storage-foundation:transfer_volume_data` |

The `transfer_volume_data` capability is provided by the [`storage-foundation`](/modules/storage-foundation/) module.
In both role schemes it is aggregated into the backup agent ClusterRole. It is also part of the namespace `manager` and
`admin` roles (in Deckhouse Platform 1.76.9 through 1.77, the `manager` and `admin` use roles) and of the `Editor` and
higher access levels of the current role model. Downloading node manifests, uploading and restoring are part of the
namespace `admin` role and of the `Admin` and higher access levels; in Deckhouse Platform 1.76.9 through 1.77 the
namespace use roles do not include them. If such roles are used instead of the backup agent ClusterRole, bind the
missing roles from the table separately.

The namespace `manager` role and the `Editor` access level can also read a Snapshot for restoration, but only if the
subject can read every object in the response directly, see
[Reading a snapshot for restoration](#reading-a-snapshot-for-restoration). To grant only this right, bind the
`d8:namespace-capability:state-snapshotter:restore_readable_objects` ClusterRole (in Deckhouse Platform 1.76.9 through
1.77, `d8:use:capability:module:state-snapshotter:restore_readable_objects`). It does not cover the VolumeSnapshot
endpoints, but the response for a Snapshot includes its volume nodes.

After an upgrade to Deckhouse Platform 1.78, bindings to the former ClusterRole
`d8:use:capability:module:state-snapshotter:backup_agent` keep working as a deprecated alias. Use
`d8:state-snapshotter:backup-agent` for new bindings. The `roleRef` field of a RoleBinding cannot be changed, so to
switch to the new name, create a new RoleBinding and then delete the old one.

CustomSnapshotDefinition objects, used to [discover the resources that can be captured individually](#snapshots-of-individual-resources),
are cluster-scoped, and a RoleBinding does not grant access to them. Bind the `d8:state-snapshotter:backup-agent-system`
ClusterRole with a ClusterRoleBinding. It only grants reading CustomSnapshotDefinition objects, and its name is the
same in all supported Deckhouse Platform versions:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: backup-agent-system
subjects:
  - kind: ServiceAccount
    name: backup-agent
    namespace: my-app
roleRef:
  kind: ClusterRole
  name: d8:state-snapshotter:backup-agent-system
  apiGroup: rbac.authorization.k8s.io
```

{{< alert level="warning" >}}
Bind the roles only in the namespaces the external system must access, and only the roles it uses. The full set allows
deleting snapshots and creating objects in a live namespace, so every binding beyond what is needed is one more way to
lose data.
{{< /alert >}}

Obtain a ServiceAccount token, for example:

```shell
d8 k -n my-app create token backup-agent --duration=24h
```

Send the token in the `Authorization: Bearer <TOKEN>` header and validate the API server certificate against the cluster
CA. Responses can contain Secrets from the snapshot, so the external client must protect the received data in the same
way as data from the source namespace.

## Snapshot API

The snapshot API is intended for reading and transferring snapshot contents through aggregated Kubernetes API
endpoints. External backup systems and other clients that need to work with snapshot contents directly use it.

The external backup system must support creating, checking, downloading and uploading namespace snapshots (Snapshot),
individual PVC snapshots (VolumeSnapshot), and every snapshot kind advertised by a ready CustomSnapshotDefinition in
the connected cluster. Snapshot and VolumeSnapshot are built-in kinds: their support must not depend on finding them
in CustomSnapshotDefinition. The available domain kinds depend on the Deckhouse Platform and module versions and on
the enabled modules; discover them separately in each cluster and refresh discovery before an operation. Do not use a
fixed list of domain kinds or reuse one cluster's list in another cluster.

Creation of individual snapshots is described in [Snapshots of individual resources](#snapshots-of-individual-resources).
The backup system must also let the user select nodes and subtrees to upload, as specified in
[Selecting nodes and subtrees to upload](#selecting-nodes-and-subtrees-to-upload).

### Snapshot object operations

Create the root Snapshot and check its state through the Kubernetes resource API:

```text
POST /apis/state-snapshotter.deckhouse.io/v1alpha1/namespaces/{namespace}/snapshots?fieldValidation=Strict
GET  /apis/state-snapshotter.deckhouse.io/v1alpha1/namespaces/{namespace}/snapshots/{name}
```

Send a Snapshot JSON object with the `Content-Type: application/json` header in the `POST` request.
`{namespace}` is the namespace to capture and `{name}` is the name from `metadata.name`.
A Snapshot with `spec: {}` captures the namespace state once.
A Snapshot with `spec.mode: Import` accepts externally supplied data.
The spec is immutable after creation. Readiness is checked through the `status.conditions` field of the created object.

When creating a Snapshot, use the `fieldValidation=Strict` parameter in the `POST` request so that the API server
rejects unknown and repeated fields. Without strict validation, the API server discards a field with a typo in its
**name** (`mod: Import` instead of `mode: Import`). The Snapshot then captures the live namespace in the default
`Capture` mode. The CRD rejects invalid values such as `spec.mode: Imprt`. After creation, read back `spec.mode`
and check `status.conditions`.

### Snapshot tree and node API

A snapshot is a tree of linked nodes in one namespace. A namespace snapshot has a Snapshot root. The root of an
individual-resource snapshot or a selected subtree can be a VolumeSnapshot or a domain snapshot kind. Only the namespace
Snapshot node owns the Namespace manifest. Child nodes are created during state capture and are listed in
[`status.childrenSnapshotRefs`](cr.html#snapshot-v1alpha1-status-childrensnapshotrefs). All nodes in the tree are in the
same namespace, so a child reference contains only `apiVersion`, `kind`, and `name`. Nodes that contain the data of
regular PersistentVolumeClaim (PVC) objects are represented by VolumeSnapshot objects.

Each node contains its own captured manifests and may contain the data of one volume. Downloading is node-by-node:
`manifests-download` returns only the manifests of the addressed node, and the client traverses child nodes through
`status.childrenSnapshotRefs`. The restoration endpoint `manifests-with-data-restoration`, by contrast, returns the
whole subtree recursively.

Snapshot and VolumeSnapshot nodes use different API groups:

| Addressed object | API group | Version | Resource |
|---|---|---|---|
| Snapshot object | `state-snapshotter.deckhouse.io` | `v1alpha1` | `snapshots` |
| Snapshot subresources | `subresources.state-snapshotter.deckhouse.io` | `v1alpha1` | `snapshots` |
| VolumeSnapshot object | `snapshot.storage.k8s.io` | `v1` | `volumesnapshots` |
| VolumeSnapshot subresources | `subresources.storage-foundation.deckhouse.io` | `v1` | `volumesnapshots` |

The following node operations are available:

- `manifests-download` (`GET`): get the node's own manifests as captured.
- `manifests-and-children-refs-upload` (`POST`): upload the node's own manifests and the references to its direct child
  nodes during import.
- `manifests-with-data-restoration` (`GET`): get a subtree with manifests prepared for applying.

For nodes contributed by other Deckhouse Platform modules, the endpoint group is determined by the `apiVersion` of the
child node reference. For virtual machines, their disks, and other such nodes, the `subresources.` prefix is added to
the node's API group, and the version stays the same as the node's. The API resource of the node kind is found through
API discovery, as described in [Nodes of kinds not known in advance](#nodes-of-kinds-not-known-in-advance).

{{< alert level="warning" >}}
This rule does not apply to VolumeSnapshot. VolumeSnapshot belongs to the `snapshot.storage.k8s.io` API group, but its
endpoints are in the `subresources.storage-foundation.deckhouse.io/v1` group listed in the table above.
{{< /alert >}}

The following paths use the same node name and namespace but different API groups. The HTTP methods are part of the
contract:

```text
GET  /apis/subresources.state-snapshotter.deckhouse.io/v1alpha1/namespaces/{namespace}/snapshots/{name}/manifests-download
POST /apis/subresources.state-snapshotter.deckhouse.io/v1alpha1/namespaces/{namespace}/snapshots/{name}/manifests-and-children-refs-upload
GET  /apis/subresources.state-snapshotter.deckhouse.io/v1alpha1/namespaces/{namespace}/snapshots/{name}/manifests-with-data-restoration
GET  /apis/subresources.storage-foundation.deckhouse.io/v1/namespaces/{namespace}/volumesnapshots/{name}/manifests-download
POST /apis/subresources.storage-foundation.deckhouse.io/v1/namespaces/{namespace}/volumesnapshots/{name}/manifests-and-children-refs-upload
GET  /apis/subresources.storage-foundation.deckhouse.io/v1/namespaces/{namespace}/volumesnapshots/{name}/manifests-with-data-restoration
```

`{namespace}` is the namespace of the addressed node and `{name}` is that node's object name.

Request and response formats are specified in [Request and response bodies](#request-and-response-bodies), and error
codes in [Errors and retries](#errors-and-retries).

The cluster-scoped objects used to store snapshot content are an implementation detail. Read and transfer snapshots
through namespaced objects and their subresources instead of accessing SnapshotContent, ManifestCheckpoint, or other
internal objects directly.

## Creating a backup

To create a backup, [create a snapshot](#creating-a-snapshot), [check its state](#checking-the-snapshot-state), and
[download its contents](#downloading-a-snapshot).

### Creating a snapshot

Create a new Snapshot in the namespace whose state must be captured. Its spec is immutable and a snapshot captures that
namespace once. An empty spec selects `Capture` mode:

```yaml
apiVersion: state-snapshotter.deckhouse.io/v1alpha1
kind: Snapshot
metadata:
  name: my-namespace-snapshot
  namespace: my-app
spec: {}
```

Objects with the `state-snapshotter.deckhouse.io/exclude` label are excluded if the label is set before capture.
The selection rules are described in [What gets captured](user_guide.html#what-gets-captured).

### Deleting the snapshot after export

Delete the root Snapshot only after you have exported and verified the manifests of every node and the data of every
volume. The module removes the child nodes automatically. While the root SnapshotContent is retained, you can
still read the root manifests through `manifests-download`. Use a unique Snapshot name for each backup.

The [`snapshotTtlAfterDelete`](configuration.html#parameters-snapshotttlafterdelete) module parameter sets how long
to keep data after deletion in both `Capture` and `Import` modes, including snapshots created by backup systems.
By default (`0s`), cleanup starts immediately. The controller records the retention period when it creates the root ObjectKeeper.

The CSI driver deletes volume snapshots asynchronously. A VolumeSnapshot that existed before capture keeps the
deletion policy of its own class.

### Checking the snapshot state

Read the Snapshot `status.conditions` through the Kubernetes API. Treat the snapshot as successfully created only when
the condition is `Ready=True` with reason `Completed`. The table lists the terminal and recoverable reasons while
`Ready=False`:

| Reason | Class | Meaning |
|---|---|---|
| `ArtifactMissing` | Terminal | The artifact with the captured volume's data is missing or being deleted. The volume data cannot be restored from this snapshot |
| `ChildSnapshotLost` | Terminal | A node of the tree is irrecoverably lost |
| `ChildrenFailed` | Terminal | The capture of a child node failed with an error that is not retried. The cause is given in that node's reason |
| `CreateChildFailed` | Terminal | A node of the tree could not be created |
| `DomainCaptureFailed` | Terminal | The capture of a subtree contributed by another module failed. The cause returned by that module is given in the condition message |
| `DuplicateCoveredPVCUID` | Terminal | The same volume got into the capture plan twice, so the capture was refused |
| `GraphPlanningFailed` | Terminal | The snapshot tree could not be planned |
| `ListFailed` | Terminal | The list of namespace objects to capture could not be built because of an error that is not retried. An unreadable resource kind, for example without RBAC permissions, and temporary API server errors do not cause this reason. In these cases the capture waits and is retried |
| `ManifestCheckpointFailed` | Terminal | The captured manifests could not be stored |
| `NamespaceNotFound` | Terminal | The namespace being captured does not exist |
| `VolumeCaptureFailed` | Terminal | The volume data could not be captured |
| `ChildSnapshotDeleted` | Recoverable | The object of a tree node was deleted, but the stored data is not lost. The capture remains complete, but the node is no longer reachable in the namespace. Access to the node can only be restored manually |

Act according to the class of the reason:

- **Terminal.** The snapshot will no longer reach `Ready=True`. Stop polling and report the failure. To capture again,
  create a new snapshot.
- **Recoverable.** The captured data is preserved, but the object is in a degraded state, and further polling will not
  change it. The state can only be restored manually.
- **Values not listed in the table.** These are intermediate states or values returned by another module's controller.
  New values may appear without notice. Keep polling while at least one of the following changes:

  - The reason or the condition message
  - The `status.boundSnapshotContentName` field
  - The list of child nodes

  If nothing changes, stop polling after a timeout of your own and report the failure.

  A volume snapshot that the CSI driver refuses, for example for lack of free space in the storage pool, keeps the
  capture in such a state: the CSI snapshot controller retries it, and the condition message names the VolumeSnapshot
  and quotes the error it reports. Once only such volume snapshots are left, the message stops changing: report it as
  the cause when your timeout ends the polling.

### Downloading a snapshot

To download it, traverse the snapshot tree through
[`status.childrenSnapshotRefs`](cr.html#snapshot-v1alpha1-status-childrensnapshotrefs) and get each node's own manifests
through `manifests-download`. The addressing rules and endpoint methods are listed in
[Snapshot tree and node API](#snapshot-tree-and-node-api).

#### Reading node manifests

Captured manifests are read through the module's aggregated subresource. The raw data of the internal storage chunks is
not accessible directly. The following command gets the manifests of the root Snapshot node and prints their count:

```shell
d8 k get --raw "/apis/subresources.state-snapshotter.deckhouse.io/v1alpha1/namespaces/my-app/snapshots/my-namespace-snapshot/manifests-download" | jq 'length'
```

The `manifests-download` endpoint returns the manifests of its own node only and does not walk the snapshot tree. The
manifests are returned as they were captured, including `status` and other runtime fields.

The rest of the tree is read one request per node. The
[`status.childrenSnapshotRefs`](cr.html#snapshot-v1alpha1-status-childrensnapshotrefs) field of the node you read
contains references to its direct child nodes. Each child node is read the same way, through the aggregated API group of
its own kind, and its own `status.childrenSnapshotRefs` lets you continue the walk.

The API group and version of a child node depend on its kind, not on the API group of the parent node. For example, a
child node of kind CSI VolumeSnapshot that holds the data of a plain PVC is served by the
[`storage-foundation`](/modules/storage-foundation/) module. It uses the group
`subresources.storage-foundation.deckhouse.io`, version `v1` and resource `volumesnapshots`. The following command gets
the manifests of a child VolumeSnapshot node and prints their count:

```shell
d8 k get --raw "/apis/subresources.storage-foundation.deckhouse.io/v1/namespaces/my-app/volumesnapshots/<NODE_NAME>/manifests-download" | jq 'length'
```

where `<NODE_NAME>` is the name of the child node from the parent node's `status.childrenSnapshotRefs`.

The endpoint names are the same for Snapshot nodes and volume nodes, but the API group, version and resource differ.
Snapshot nodes use version `v1alpha1`, volume nodes use `v1`. A path with the wrong version is not served.

#### Nodes of kinds not known in advance

Besides Snapshot and VolumeSnapshot, a snapshot tree can contain nodes of the snapshot kinds of other Deckhouse Platform
modules, such as snapshots of virtual machines and their disks. A module can add a new snapshot kind in any release, and
from then on namespace snapshots contain nodes of that kind, with no change on the client side. Do not keep a list of
supported kinds in the client: process every child node by the same rules, using only the `apiVersion`, `kind` and
`name` of its reference in `status.childrenSnapshotRefs`.

For each child node reference:

1. Find the API resource of the node kind. Request the API discovery of the API group and version from the `apiVersion`
   of the reference, `GET /apis/{group}/{version}`, and take the `name` of the entry in `resources` whose `kind` equals
   the `kind` of the reference and whose `name` contains no `/`. An entry with a `/`, such as `{resource}/status`, is a
   subresource of the same kind. If the API group is not served or no entry matches, the kind is not served in the
   cluster: stop the download and report the node.
2. Read the node object: `GET /apis/{group}/{version}/namespaces/{namespace}/{resource}/{name}`. Its
   `status.childrenSnapshotRefs` field lists the child nodes of this node, and its `status.data` field is used in
   step 4. Before downloading, check this node's readiness and wait for the expected data descriptor as described in
   [Transferring volume data](#transferring-volume-data).
3. Get the manifests of the node through `manifests-download` in the endpoint group of the node, as described in
   [Snapshot tree and node API](#snapshot-tree-and-node-api), with the API resource found in step 1.
4. If the node kind requires volume data, wait for complete `status.data` and transfer its data as described in [Transferring volume
   data](#transferring-volume-data).
5. Process the child nodes from step 2 in the same way.

If one of these requests fails for a node with an error that [Errors and retries](#errors-and-retries) does not tell you
to retry, stop the download and report the node: the downloaded snapshot is incomplete without it.

The following example processes a child node of a fictional kind `DatabaseSnapshot` from the API group
`databases.example.com`, version `v1alpha1`. Its reference in `status.childrenSnapshotRefs` of the parent node:

```yaml
status:
  childrenSnapshotRefs:
    - apiVersion: databases.example.com/v1alpha1
      kind: DatabaseSnapshot
      name: <NODE_NAME>
```

The commands take only the values of the reference, so they work the same way for a node of any kind except
VolumeSnapshot:

```shell
NAMESPACE=my-app
API_VERSION=databases.example.com/v1alpha1
KIND=DatabaseSnapshot
NAME="<NODE_NAME>"

GROUP="${API_VERSION%/*}"
VERSION="${API_VERSION#*/}"

# Step 1: the API resource of the node kind, databasesnapshots in this example.
RESOURCE=$(d8 k get --raw "/apis/${GROUP}/${VERSION}" \
  | jq -r --arg kind "$KIND" '.resources[] | select(.kind == $kind and (.name | contains("/") | not)) | .name')

# Step 2: the child nodes and the volume data of the node.
d8 k get --raw "/apis/${GROUP}/${VERSION}/namespaces/${NAMESPACE}/${RESOURCE}/${NAME}" \
  | jq '{children: .status.childrenSnapshotRefs, data: .status.data}'

# Step 3: the manifests of the node.
d8 k get --raw "/apis/subresources.${GROUP}/${VERSION}/namespaces/${NAMESPACE}/${RESOURCE}/${NAME}/manifests-download" | jq 'length'
```

Replace `<NODE_NAME>` with the `name` of the reference. If the kind's CSD requires volume data, wait for complete
`data` in the output of step 2 and create a DataExport whose `targetRef` contains the group `databases.example.com`,
the kind `DatabaseSnapshot` and the name of the node. Repeat the commands for each reference in `children`, with the
values of that reference.

### Transferring volume data

Expected volume data is determined by the node kind: a VolumeSnapshot always carries volume data, a domain kind does
so when its CustomSnapshotDefinition has `requiresDataArtifact: true`, and a Snapshot has no volume data of its own.
The `status.data` field supplies parameters of the expected data; it does not determine whether the node has a volume.

Check every node before downloading it (`Ready=True` with reason `Completed`). For VolumeSnapshot and kinds with
`CustomSnapshotDefinition.spec.requiresDataArtifact: true`, also wait for a complete `status.data`, including `size`,
`volumeMode`, and `storageClassName`. A missing expected descriptor means preparation is incomplete or has failed;
it does not mean the node has no volume data.
Fail the operation on timeout.

Manifests are not enough for a node with volume data: transfer the
volume data through a DataExport from the `storage-foundation` module. Create a DataExport for the node, wait until it
is ready, and download the data from the address in the DataExport status. In `DataExport.spec.targetRef`, specify the
node itself, not the source PVC: the API group from the `apiVersion` of the node, its `kind` and its `name`. Example for
a VolumeSnapshot node:

```yaml
apiVersion: storage-foundation.deckhouse.io/v1alpha1
kind: DataExport
metadata:
  name: export-my-volume-node
  namespace: my-app
spec:
  ttl: 15m
  publish: false
  targetRef:
    group: snapshot.storage.k8s.io
    kind: VolumeSnapshot
    name: my-volume-node
```

The export addresses, the publication mode for access from outside the cluster and certificate validation are described
in [HTTP client authentication](/modules/storage-foundation/advanced_usage.html#http-client-authentication) in the
`storage-foundation` module documentation.

Save the volume size, mode and StorageClass from the node's `status.data.size`, `status.data.volumeMode` and
`status.data.storageClassName` fields: you will need them when loading the backup. The rules for determining the size
are described in [Volume size](#volume-size).

{{< alert level="warning" >}}
If the `storage-foundation` module is not enabled, the volume data of nodes cannot be downloaded or uploaded. Namespace
state snapshots without volumes remain available.
{{< /alert >}}

### Volume size

The size of a captured volume is needed when a snapshot is loaded into a cluster and when an archive is assembled. Take
it from the `status.data.size` field of the node that contains the volume data. The field is present on a VolumeSnapshot
node and on a node contributed by another module if that node has a volume of its own. Nodes without volume data, such
as the root Snapshot, have no `status.data` field.

The value is in Kubernetes quantity format and defines the capacity of the volume on the receiving side. The size is
compared, not its notation: for example, `10Gi` and `10240Mi` are considered equal.

Do not determine the size from the `PersistentVolumeClaim.spec.resources.requests.storage` field of the downloaded
manifest. It is the requested size of the volume, and it may be smaller than the provisioned one.

Save the size when you download the node, and when you load the backup, take the saved value: the source node may no
longer exist by then. In the archive format, the saved value is `volumes[].size` in `snapshot.yaml`. The value is
passed on unchanged and is never recomputed:

```text
status.data.size of the node  →  volumes[].size in snapshot.yaml  →  DataImport.spec.storageParams.size
```

On a VolumeSnapshot, the `status.data` field is a Deckhouse Platform extension that is absent from the CSI API. It
contains data from the SnapshotContent, which the client cannot access, and lets you get the description of a captured
volume with an ordinary `GET` request in the snapshot's namespace.

Archive assembly is described in [Working with snapshot archives](snapshot_archives.html).

### Snapshots of individual resources

#### Individual PVC: VolumeSnapshot without CustomSnapshotDefinition

VolumeSnapshot (`snapshot.storage.k8s.io/v1`) is not registered through CustomSnapshotDefinition. Offer PVC snapshots
as a separate option even when the CSD list is empty. This integration requires the `storage-foundation` module and
its extended VolumeSnapshot API, as well as a CSI driver with snapshot support.

Create a new VolumeSnapshot in the source PVC's namespace. Unlike domain kinds from CSD, it uses
`VolumeSnapshot.spec.source.persistentVolumeClaimName`, not `sourceRef`. Specify a VolumeSnapshotClass compatible with
the PVC's CSI driver; choosing the class is described in the `storage-foundation`
[snapshot usage documentation](/modules/storage-foundation/usage.html#using-snapshots).

```text
POST /apis/snapshot.storage.k8s.io/v1/namespaces/{namespace}/volumesnapshots?fieldValidation=Strict
GET  /apis/snapshot.storage.k8s.io/v1/namespaces/{namespace}/volumesnapshots/{name}
```

Example object (send its JSON representation in the POST request):

```yaml
apiVersion: snapshot.storage.k8s.io/v1
kind: VolumeSnapshot
metadata:
  name: my-pvc-snapshot
  namespace: my-app
spec:
  volumeSnapshotClassName: <VOLUME_SNAPSHOT_CLASS>
  source:
    persistentVolumeClaimName: my-pvc
```

Replace `<VOLUME_SNAPSHOT_CLASS>` with the chosen class. Create the object after enabling `storage-foundation`, and
ensure the source PVC does not carry the `state-snapshotter.deckhouse.io/exclude` label: an excluded PVC produces a
plain CSI snapshot without the manifest capture needed by this integration. For a standalone root, do not set an
`ownerReferences` entry that points to a snapshot node: the module treats it as a parent reference.
The `upload_snapshots` role in the role table grants `create` on `volumesnapshots` for both PVC snapshots and imports.
For backup readiness, wait for `Ready=True` with reason `Completed` in `status.conditions`; CSI `status.readyToUse`
alone does not confirm that the captured manifests are ready. Also wait for complete `status.data` as described in
[Transferring volume data](#transferring-volume-data). Download the node's manifests through
`subresources.storage-foundation.deckhouse.io/v1` and its data through DataExport, as described in
[Transferring volume data](#transferring-volume-data). Upload it as an independent VolumeSnapshot in import mode using
[the selected-node upload contract](#selecting-nodes-and-subtrees-to-upload).

#### Domain kinds from CustomSnapshotDefinition

Besides a whole namespace, other Deckhouse Platform modules can capture a single resource, for example a virtual
machine. Such a module registers the pair "resource kind → snapshot kind" with a cluster-scoped CustomSnapshotDefinition
object. Read the list of these objects to learn which resources can be captured individually, instead of hardcoding the
kinds in the external system:

```text
GET /apis/state-snapshotter.deckhouse.io/v1alpha1/customsnapshotdefinitions
```

The read requires the role described in
[Configuring external-system access to the cluster](#configuring-external-system-access-to-the-cluster).

| Field | Meaning |
|---|---|
| `CustomSnapshotDefinition.spec.source.apiVersion`, `CustomSnapshotDefinition.spec.source.kind` | The kind of the resource that can be captured |
| `CustomSnapshotDefinition.spec.apiVersion`, `CustomSnapshotDefinition.spec.kind` | The kind of its snapshot |
| `CustomSnapshotDefinition.spec.requiresDataArtifact` | When `true`, nodes of this kind carry volume data |

Use a definition only when `status.conditions[type=Ready].status` is `True` and
`status.conditions[type=Ready].observedGeneration` equals `metadata.generation`.

Example of a definition registered by the virtualization module:

```yaml
apiVersion: state-snapshotter.deckhouse.io/v1alpha1
kind: CustomSnapshotDefinition
metadata:
  name: virtualization-virtual-machine-snapshot
  generation: 1
spec:
  apiVersion: virtualization.deckhouse.io/v1alpha2
  kind: VirtualMachineSnapshot
  requiresDataArtifact: false
  source:
    apiVersion: virtualization.deckhouse.io/v1alpha2
    kind: VirtualMachine
status:
  conditions:
    - type: Ready
      status: "True"
      observedGeneration: 1
```

To capture a resource, create an object of the snapshot kind in the namespace of the resource. The API resource of the
snapshot kind, needed in the request path, is found as described in [Nodes of kinds not known in
advance](#nodes-of-kinds-not-known-in-advance), with the group, version and kind taken from
`CustomSnapshotDefinition.spec.apiVersion` and `CustomSnapshotDefinition.spec.kind`. Every snapshot kind registered with
a CustomSnapshotDefinition accepts the same spec: the `mode` field with the value `Capture` and the `sourceRef` field
with the `apiVersion`, `kind` and `name` of the resource from the same namespace. Other spec fields may not need explicit values,
but their defaults affect capture. For example, VirtualMachineSnapshot defaults to `requiredConsistency: true`:
a snapshot of a running machine without an agent is not created; the machine must be powered off or its agent must
successfully freeze it. Field meanings are described in the documentation of the module that owns the snapshot kind:

```yaml
apiVersion: virtualization.deckhouse.io/v1alpha2
kind: VirtualMachineSnapshot
metadata:
  name: my-vm-snapshot
  namespace: my-app
spec:
  mode: Capture
  sourceRef:
    apiVersion: virtualization.deckhouse.io/v1alpha2
    kind: VirtualMachine
    name: my-vm
```

Use the `fieldValidation=Strict` parameter when creating it, as for a Snapshot. The created object is the root node of
its own snapshot tree. Track its state and download it in the same way as a Snapshot: the condition `Ready=True` with
reason `Completed` in `status.conditions` means a completed capture, the child nodes are listed in
`status.childrenSnapshotRefs`, and the node endpoints are addressed as described in
[Snapshot tree and node API](#snapshot-tree-and-node-api).

A snapshot of an individual resource is loaded back in the same way as a namespace snapshot, as described in
[Loading a backup into a cluster](#loading-a-backup-into-a-cluster), except that the root node is an object of the
snapshot kind with `spec.mode: Import` instead of a Snapshot. The `d8 snapshot download` command does not download
such a snapshot yet, and `d8 snapshot upload` accepts only a Snapshot as the root of a whole archive: a node with volume data can be
uploaded as a root of its own only with `--node`.

## Selecting nodes and subtrees to upload

The backup system must let the user browse the saved snapshot tree and select any node as the root of an upload,
including a VolumeSnapshot, a virtual-machine snapshot, or another domain kind. In a graphical interface, provide
checkboxes or an equivalent explicit selection. Uploading the entire namespace tree must not be the only option.
Support selecting several independent subtrees in one operation as well.

A subtree consists of the selected node and all its descendants. Selecting a leaf uploads that node only; selecting
a non-leaf also selects all its descendants, including their volume data. Show this complete selection before starting
the upload. Selecting both an ancestor and its descendant must not upload the descendant twice. Unselected ancestors
and sibling branches are not uploaded. For example, selecting one virtual machine from a namespace backup uploads its
snapshot and its disk subtrees, without uploading the namespace Snapshot or other virtual machines; selecting one disk
uploads that disk's snapshot alone.

The target procedure for each selected subtree uses [Loading a backup into a cluster](#loading-a-backup-into-a-cluster)
with these rules:

1. Create the selected root in the target namespace with its saved `apiVersion`, `kind` and name and with
   `spec.mode: Import`. Do not carry over from the backup the fields that pointed to the captured object: `sourceRef`,
   `VolumeSnapshot.spec.source`, and for kinds of the virtualization module, `virtualMachineName` and `virtualDiskName`.
   An upload takes the data from the backup, not from a live object. Do not copy the original parent `ownerReferences`
   or create an artificial parent Snapshot.

   For example, the saved VirtualMachineSnapshot from the example above has `mode: Capture` and a `sourceRef` to the
   machine in its `spec`, while the object created for the upload has only `mode: Import`:

   ```yaml
   apiVersion: virtualization.deckhouse.io/v1alpha2
   kind: VirtualMachineSnapshot
   metadata:
     name: my-vm-snapshot
     namespace: my-app-restored
   spec:
     mode: Import
   ```

2. Recreate the descendants in the same namespace, with `ownerReferences` pointing to their newly created parents.
   Use the new parents' UIDs, not UIDs from the backup.
3. Upload each node's own saved manifests and its direct `childRefs`; upload volume data for every node with saved
   volume data. Preserve the selected subtree's internal links and names. Do not retain references to nodes outside
   the uploaded subtree, and do not omit a descendant while keeping a reference to it.
4. Wait for each selected root to reach `Ready=True` with reason `Completed`. Check every subtree node, including
   complete `status.data` for every node with saved volume data, as described in
   [Transferring volume data](#transferring-volume-data). Report an error or an incomplete upload explicitly for each
   subtree.

For example, create a standalone VolumeSnapshot root without `ownerReferences` or `VolumeSnapshot.spec.source`:

```yaml
apiVersion: snapshot.storage.k8s.io/v1
kind: VolumeSnapshot
metadata:
  name: standalone-volume
  namespace: my-app-restored
spec:
  mode: Import
```

Wait for the node to be bound and upload its own saved manifests with empty `childRefs`:

```text
POST /apis/subresources.storage-foundation.deckhouse.io/v1/namespaces/my-app-restored/volumesnapshots/standalone-volume/manifests-and-children-refs-upload
```

```json
{
  "manifests": [
    {"apiVersion": "v1", "kind": "PersistentVolumeClaim", "metadata": {"name": "my-pvc", "namespace": "my-app"}}
  ],
  "childRefs": []
}
```

The PVC manifest in the example is abbreviated. Set `manifests` to the complete unchanged array of objects from
this node's `manifests-download`.
Create one DataImport with `snapshotRef` pointing to this VolumeSnapshot:

```yaml
apiVersion: storage-foundation.deckhouse.io/v1alpha1
kind: DataImport
metadata:
  name: import-standalone-volume
  namespace: my-app-restored
spec:
  mode: PopulateData
  ttl: 1h
  snapshotRef:
    apiVersion: snapshot.storage.k8s.io/v1
    kind: VolumeSnapshot
    name: standalone-volume
  storageParams:
    storageClassName: my-storage-class
    size: 10Gi
    volumeMode: Block
```

Use the saved volume size and mode and a suitable StorageClass in the target cluster. Transfer data through the
`storage-foundation` HTTP API, call `finished` and wait for `DataImport.status.phase: Completed`, as described in
[Loading a backup into a cluster](#loading-a-backup-into-a-cluster). Then wait for `Ready=True` with reason `Completed`
and complete `status.data`, including `size`, `volumeMode` and `storageClassName`; fail the operation on timeout.
This example requires the extended VolumeSnapshot API from
`storage-foundation` described in the same section.

Selection operates on snapshot nodes, not on individual manifests inside a node. Do not trim a domain snapshot's
manifests or remove its required descendants to implement checkboxes: a virtual-machine snapshot may depend on its
disk snapshots. These requirements concern the backup system's integration through the node API; the archive commands
and their supported upload modes are documented separately in [Working with snapshot archives](snapshot_archives.html).

## Loading a backup into a cluster

Load the saved state into the target namespace before restoring it. In `Import` mode, the Snapshot is built from data
supplied by the external system and does not capture the live namespace.

1. Create the root Snapshot with `spec.mode: Import`:

   ```yaml
   apiVersion: state-snapshotter.deckhouse.io/v1alpha1
   kind: Snapshot
   metadata:
     name: my-namespace-snapshot
     namespace: my-app-restored
   spec:
     mode: Import
   ```

   For the create request and field validation, see [Snapshot object operations](#snapshot-object-operations).
   Before creating child nodes, verify that the stored `spec.mode` is `Import`.

1. Create objects for child nodes in the same namespace. For volume nodes, create a VolumeSnapshot in import mode and
   link it to the parent node through `ownerReferences`:

   ```yaml
   apiVersion: snapshot.storage.k8s.io/v1
   kind: VolumeSnapshot
   metadata:
     name: my-volume-node
     namespace: my-app-restored
     ownerReferences:
       - apiVersion: state-snapshotter.deckhouse.io/v1alpha1
         kind: Snapshot
         name: my-namespace-snapshot
         uid: <ROOT_SNAPSHOT_UID>
   spec:
     mode: Import
   ```

   Replace `<ROOT_SNAPSHOT_UID>` with the UID of the parent node. Through the `ownerReferences` entry, the Kubernetes
   garbage collector deletes the child nodes when the root Snapshot is deleted. Whether the stored data is deleted
   immediately or kept for a retention period depends on
   [`snapshotTtlAfterDelete`](configuration.html#parameters-snapshotttlafterdelete). A node without this reference is
   not deleted together with the tree and remains in the namespace.

   Leave the `VolumeSnapshot.spec.source` field empty, as in the example: the volume data is uploaded through a
   DataImport, so no data source is specified.

   {{< alert level="warning" >}}
   A VolumeSnapshot with an empty `VolumeSnapshot.spec.source` is supported only with the extended VolumeSnapshot CRD
   and `snapshot-controller` from the `storage-foundation` module. After the import is complete, the module binds the
   VolumeSnapshot to the VolumeSnapshotContent created during the import and records its name in
   `status.boundVolumeSnapshotContentName`. With the upstream `snapshot-controller`, which does not support `Import`
   mode, this scenario does not work.
   {{< /alert >}}

   For a node of another module, create an object of its kind in the same way: with `spec.mode: Import` and an
   `ownerReferences` entry pointing to its parent node. Every child node needs this entry, not only for deletion: the
   module uses it to link the node to its parent.
   Supply the new parent's `apiVersion`, `kind`, `name` and UID: a UID from the backup does not bind the node.
   A child without this entry is loaded as a standalone root; attaching its content to the parent is rejected.
   A fresh parent does not reach `Ready=True`, and deleting the parent does not delete such a child. The client must
   check the created nodes' `ownerReferences`: a successful upload and a previously published `Ready=True` do not
   confirm the correct structure. The API resource of the node kind, needed in the request path, is found as described in
   [Nodes of kinds not known in advance](#nodes-of-kinds-not-known-in-advance).

1. Upload each node's manifests and the references to its direct child nodes to `manifests-and-children-refs-upload`.
   The request body contains the JSON arrays `manifests` and `childRefs`. For a node without child nodes, `childRefs`
   is empty. The endpoint of the root Snapshot:

   ```text
   POST /apis/subresources.state-snapshotter.deckhouse.io/v1alpha1/namespaces/{namespace}/snapshots/{name}/manifests-and-children-refs-upload
   ```

   For a VolumeSnapshot, use the `subresources.storage-foundation.deckhouse.io/v1` group and the `volumesnapshots`
   resource. For a node of another module, use the API group of the node with the `subresources.` prefix, as described
   in [Snapshot tree and node API](#snapshot-tree-and-node-api), and the resource of its kind, found as described in
   [Nodes of kinds not known in advance](#nodes-of-kinds-not-known-in-advance). The request format is
   given in [Request and response bodies](#request-and-response-bodies). If the node
   is not bound to the stored content yet, the server may return `409`. Retry after a delay within a bounded waiting
   period; fail the upload on timeout.
   Uploading the same data again is allowed.

1. For each node with volume data, create one DataImport in the target namespace, then transfer its bytes through the
   `storage-foundation` HTTP API. For example, for a VolumeSnapshot child named `my-volume-node`:

   ```yaml
   apiVersion: storage-foundation.deckhouse.io/v1alpha1
   kind: DataImport
   metadata:
     name: import-my-volume-node
     namespace: my-app-restored
   spec:
     mode: PopulateData
     ttl: 1h
     snapshotRef:
       apiVersion: snapshot.storage.k8s.io/v1
       kind: VolumeSnapshot
       name: my-volume-node
     storageParams:
       storageClassName: my-storage-class
       size: 10Gi
       volumeMode: Block
   ```

   Requirements for the DataImport:

   - `DataImport.spec.snapshotRef` points to the imported node, not to the source PVC. For a node of another module,
     specify its `apiVersion`, `kind` and `name`.
   - Create only one DataImport per node. Several DataImports for the same node prevent the node from being linked to
     the imported data.
   - The `storageClassName` and `size` fields are required. Take the size saved when downloading the node, as described
     in [Volume size](#volume-size).
   - Preserve the original `volumeMode` (`Block` or `Filesystem`): take the value saved from the captured node's
     `status.data.volumeMode`, in the archive format `volumes[].volumeMode` in `snapshot.yaml`. The field is optional
     in the DataImport schema, but without it `Filesystem` is used. **For a block volume, always set `Block`
     explicitly.**
   - Choose a StorageClass in the target cluster that supports snapshots and has the
     `storage.deckhouse.io/volumesnapshotclass` annotation linking it to a VolumeSnapshotClass. The original
     StorageClass is the value saved from the captured node's `status.data.storageClassName`, in the archive format
     `volumes[].storageClassName` in `snapshot.yaml`. If it is unavailable, choose a suitable one. The configuration is
     described in the [storage-foundation documentation](/modules/storage-foundation/).

   After the data transfer, call the `finished` endpoint of the DataImport. Transferring the last byte does not by
   itself complete the import.
   Wait until `DataImport.status.phase` becomes `Completed`, then check the root Snapshot.
   The details of the HTTP upload, TTL and error handling are given in
   [HTTP API: data import](/modules/storage-foundation/advanced_usage.html#http-api-data-import).

1. Wait until the root Snapshot reaches `Ready=True` with reason `Completed`. Before verification by downloading,
   check every node's readiness and complete expected `status.data` as described in
   [Transferring volume data](#transferring-volume-data).

Before loading an archive compatible with `d8`, validate it according to
[Working with snapshot archives](snapshot_archives.html).

## Reading a snapshot for restoration

When integrating restoration through the API, request prepared manifests with `manifests-with-data-restoration`.
The response contains the manifests and volume references needed for restoration. Do not create internal module
objects such as VolumeRestoreRequest manually.

`manifests-download` returns objects as they were captured, including `status` and runtime metadata, and is not intended
to be applied directly. Use it to inspect or download the contents of a snapshot.

To get objects ready for applying, read the snapshot through the restoration endpoint
`/apis/subresources.state-snapshotter.deckhouse.io/v1alpha1/namespaces/{namespace}/snapshots/{name}/manifests-with-data-restoration`
(`GET`). By default, the endpoint is **recursive**: it returns the addressed node and its descendants in one response.
Unlike `manifests-download`, it prepares the manifests for restoration. For example:

```shell
d8 k get --raw "/apis/subresources.state-snapshotter.deckhouse.io/v1alpha1/namespaces/my-app/snapshots/my-namespace-snapshot/manifests-with-data-restoration" | jq .
```

Before they are returned, the manifests are prepared for applying:

- Runtime metadata (`uid`, `resourceVersion`, `ownerReferences`, `managedFields` and others) is removed.
- `status` is removed.
- Fields assigned by the cluster are removed, for example `clusterIP` on a Service and `nodeName` on a Pod.
- Objects are addressed into the namespace of the requested snapshot.
- Each PVC references its corresponding VolumeSnapshot through `PersistentVolumeClaim.spec.dataSourceRef`.

The endpoint cannot exclude volume snapshot references from the prepared manifests. A GET request only
reads and prepares the objects; it neither applies the manifests nor restores volume data.

The default subtree read crosses module boundaries, so it is enough to call the endpoint once for the Snapshot node.
Child nodes, including VolumeSnapshots, are processed by the corresponding modules and returned in the same response,
so you do not need to walk the tree yourself. The result is formed as a whole. If at least one node of the subtree is
not ready, the request fails without returning partial content.

All objects in the response are addressed into the namespace of the requested Snapshot, and a different target namespace
cannot be chosen. A request with a different namespace returns `400`. To restore the contents into another namespace,
first download the snapshot, load it into the required namespace and read it there. Volume data cannot be re-addressed
separately either. `PersistentVolumeClaim.spec.dataSourceRef` carries no namespace, so the PVC looks for the referenced
VolumeSnapshot in its own namespace, while the VolumeSnapshot stays in the snapshot's namespace.

The response contains only objects of namespaced kinds. If an archive uploaded earlier contains an extra Namespace or an
object of a cluster-scoped kind, the module leaves it out and writes a warning to the `state-snapshotter` controller log.
If the cluster does not serve the kind of an object in an imported node, the request fails with `409`, and the message
names the kind and its group. Install the module or the CRD that provides the kind and repeat the request. For a
snapshot captured in this cluster such an object is returned, and a warning is written to the controller log.

An object of an imported node that has an `items` list is left out with a warning, because a client may apply its items
as separate objects. For a snapshot captured in this cluster such an object is returned. The only exception is an object
whose `items` contain a Kubernetes object of a cluster-scoped kind, with `apiVersion`, `kind` and `metadata`: the whole
object is left out with a warning. In a typed list, such as ClusterRoleBindingList, the items may omit `apiVersion` and
`kind`: they are taken from the list. References to objects and other data in `items` do not affect the result.

By default, the response is a plain JSON array of objects, not a `List` object or a YAML stream. The client must process the
array elements and apply them itself instead of passing the whole response body directly to `apply -f -`.

The module only provides the prepared objects. Applying them is up to the client, see
[What the integration does not cover](#what-the-integration-does-not-cover).

Applying the returned objects requires permissions to create or modify objects of the relevant kinds. The
`restore_snapshots` role grants the right to read the prepared manifests but does not grant permission to apply them.
For the permissions needed by `d8 snapshot restore`, see
[Required permissions](user_guide.html#required-permissions).

{{< alert level="warning" >}}
The right to download manifests gives access to all snapshot content in the namespace, including objects the
ServiceAccount cannot read directly and the nodes of other Deckhouse Platform modules. The `download_snapshots` role and
the backup agent ClusterRole grant it. Bind them only in the namespaces whose content the external system needs access to.
{{< /alert >}}

### Access to the objects in the response

What the endpoint of a Snapshot returns depends on the rights of the caller:

- A caller with `get` on `snapshots/manifests-download` for this Snapshot gets the whole response. It can download the
  same objects anyway.
- For any other caller, the module checks the `get` right on every object of the response, including the objects of the
  child nodes, by kind, namespace and name. If at least one object cannot be read, the request fails with `403` and
  returns no objects.

The `403` message lists the kinds that cannot be read, without object names. The same kinds are listed in
`details.causes` with `reason: UnreadableKind`:

```json
{
  "kind": "Status",
  "apiVersion": "v1",
  "metadata": {},
  "status": "Failure",
  "message": "the snapshot contains objects of kinds you cannot read: Role.rbac.authorization.k8s.io, ServiceAccount",
  "reason": "Forbidden",
  "details": {
    "causes": [
      { "reason": "UnreadableKind", "message": "Role.rbac.authorization.k8s.io" },
      { "reason": "UnreadableKind", "message": "ServiceAccount" }
    ]
  },
  "code": 403
}
```

To get the response, obtain the right to read these kinds or the right to download the manifests of the snapshot. If a
part of the objects is enough, request an [incomplete response](#incomplete-response).

Specifics of the check:

- An object of a kind that the cluster does not serve cannot be read. The request fails with `403`, not `409`.
- If rights on a kind are granted only for individual names (`resourceNames`), the module checks up to 100 objects of
  this kind. If the snapshot contains more, the kind is considered unreadable.
- A request for a single object that the caller cannot read returns `404`, as if the object did not exist.
- If the rights could not be checked, the request fails with `503`.

### Incomplete response

With the query parameter `unreadable` set to `omit`, the endpoint of a Snapshot leaves out the objects the caller cannot
read instead of refusing the request:

```shell
d8 k get --raw "/apis/subresources.state-snapshotter.deckhouse.io/v1alpha1/namespaces/my-app/snapshots/my-namespace-snapshot/manifests-with-data-restoration?unreadable=omit" | jq .
```

The response is an object instead of an array:

```json
{
  "kind": "RestoreManifests",
  "complete": false,
  "omitted": [
    { "group": "rbac.authorization.k8s.io", "kind": "Role" },
    { "group": "", "kind": "ServiceAccount" }
  ],
  "items": [
    { "apiVersion": "v1", "kind": "ConfigMap", "metadata": { "name": "app-config", "namespace": "my-app" } }
  ]
}
```

- `complete`: `false` if at least one object is left out because of the caller's rights.
- `omitted`: the kinds of the objects left out, without their names and number. For the core API group, `group` is empty.
  A kind is listed even if only some of its objects are left out. The list is empty if `complete` is `true`.
- `items`: the objects the caller can read, prepared for applying in the same way as in the array.

The form is the same for every caller, including one that gets all objects. Any other value of the parameter returns
`400`. Module versions without this parameter ignore it and return an array, so check the type of the response.

Before applying an incomplete response, show the `omitted` list to the user and ask for confirmation:

- The module does not look for links between objects: an object in `items` may refer to an object that is left out. For
  example, a Pod does not start without its ServiceAccount, and a RoleBinding gives no rights without its Role. The names
  in such references stay in the response, because the caller can read the referring object itself.
- Without some kinds the application works, but differently. For example, without a NetworkPolicy it is not isolated.
- If a PVC or an object of another module that owns a volume is left out, the data of this volume is not restored.
- If an object left out already exists in the namespace, it stays as it is. A missing one can be restored later by a subject
  that can read it.

What an incomplete response covers:

- `complete` and `omitted` describe the objects of the addressed node and of all its child nodes together, without saying
  which node an object belongs to. If only one node is requested (`scope=node`), they say nothing about its child nodes.
- Only missing rights make a response incomplete. If a node is not ready or the rights could not be checked, the whole
  request fails with `409` or `503`.
- An object of a kind that the cluster does not serve is left out, and its kind is listed in `omitted`. For a caller with
  the right to download manifests, such an object is handled as without the parameter.
- A request for a single object the caller cannot read still returns `404`.

The endpoint of a VolumeSnapshot does not check the objects and does not support an incomplete response. Access to it is
granted by the `restore_snapshots` role.

## Request and response bodies

Node endpoints accept and return JSON. The request and response bodies for downloading and uploading a node are
described below.

### manifests-download

The response is sent with `Content-Type: application/json`. The response body is a JSON array of objects, not a
Kubernetes `List` object and not a YAML stream. The array contains the addressed node's own objects as they were
captured, including `status` and runtime metadata:

```json
[
  {
    "apiVersion": "v1",
    "kind": "ConfigMap",
    "metadata": {
      "name": "app-config",
      "namespace": "my-app",
      "uid": "<UID>",
      "resourceVersion": "<RESOURCE_VERSION>",
      "managedFields": []
    },
    "data": {
      "example": "value"
    }
  }
]
```

### manifests-and-children-refs-upload

The request is sent with `Content-Type: application/json`. Example request body:

```json
{
  "manifests": [ { "apiVersion": "v1", "kind": "ConfigMap", "metadata": {} } ],
  "childRefs": [
    { "apiVersion": "snapshot.storage.k8s.io/v1", "kind": "VolumeSnapshot", "name": "my-volume-node" }
  ]
}
```

The request body must meet the following requirements:

- The `manifests` field is required. Its value is the JSON array that `manifests-download` returned for this node. If
  the field is missing, `null` or of another type, the request is rejected with `400`.
- The manifests must describe objects of namespaced kinds. An object of a cluster-scoped kind, such as
  ClusterRoleBinding, is rejected with `400` even if it sets `metadata.namespace`, and so is an object with an `items`
  list. The only exception is one `v1` Namespace without `metadata.namespace` in a Snapshot node: `manifests-download`
  returns it, and its name may differ from the target namespace. The error names the node and the object.
- A kind that the target cluster does not serve is accepted, so an archive can be uploaded before the module or the CRD
  that provides the kind is installed. The prepared manifests of the imported snapshot cannot be read until then, see
  [Errors and retries](#errors-and-retries).
- The `childRefs` field contains references to direct child nodes only. Each reference contains `apiVersion`, `kind` and
  `name`, and if any of these fields is missing, the request is rejected with `400`. The reference carries no namespace:
  child nodes are in the snapshot's namespace. For a node without child nodes, the list is empty.
- A VolumeSnapshot node cannot have child nodes. A non-empty `childRefs` for it is rejected with `400`.
- The manifest of one object, compressed with gzip and encoded in Base64, must not exceed 1048576 bytes. Otherwise the
  request is rejected with `413`, nothing is stored, and the error names the object and its size.
- The request body must not exceed 64 MiB. The limit applies to one node's own manifests, not to the whole tree. A
  request with a larger body is rejected with `413`.

Snapshot and VolumeSnapshot nodes return the same response: code `200` and a Kubernetes `Status` object:

```json
{
  "kind": "Status",
  "apiVersion": "v1",
  "status": "Success",
  "manifestCheckpointName": "..."
}
```

The `manifestCheckpointName` field is the module's internal record of the stored manifests. Only `"status": "Success"`
matters to the client.

Uploading the same body again does not cause an error, so a request with an unknown result, for example after a dropped
connection or a timeout, can be uploaded again. Once a body for a node is stored, do not upload a different body for
that node: the node's content is fixed at the first upload.

## Errors and retries

An error produced by the Kubernetes API is described by a `Status` object with the `code`, `reason` and `message`
fields. The `message` names the object the error relates to. Handle errors by the `reason` field, not by the text of
`message`: the message is intended for people. A transport error may have no `Status` body.

The responses of the node endpoints `manifests-download`, `manifests-and-children-refs-upload` and
`manifests-with-data-restoration` are listed below. Creating a snapshot and reading its status follow the general rules
of the Kubernetes API server. Volume data is transferred through the HTTP server of the `storage-foundation` module, and
its response codes are described in
[HTTP response codes](/modules/storage-foundation/advanced_usage.html#http-response-codes) in that module's
documentation.

| Code | When it is returned | What to do |
|---|---|---|
| `400` | A malformed upload request body, an object that a namespace snapshot cannot contain, or an invalid request parameter | Fix the body or the request parameters |
| `403` | Insufficient rights, a wrong HTTP method or a mistake in the address. Also returned when a node references a SnapshotContent that does not reference the node back, and when a snapshot read for restoration contains objects the caller cannot read | Check the method, the address and the role bindings. If `details.causes` lists kinds with `reason: UnreadableKind`, see [Access to the objects in the response](#access-to-the-objects-in-the-response). If the cause is an inconsistent SnapshotContent reference, retrying will not help |
| `404` | No object with the specified name exists in the namespace. Also returned when a single object requested for restoration cannot be read by the caller | Check the namespace, the object name and the rights to read the object |
| `405` | A wrong HTTP method from a caller that has rights for both methods. Reads use `GET`, uploads use `POST` | Fix the method |
| `409` | The node is not ready for the operation yet, or there is a state conflict. Possible causes: the SnapshotContent is not bound yet, the object is not in `Import` mode, the node's stored manifests are not readable yet, one object appears twice in the node's manifests, other manifests are already uploaded for the node, an imported node contains a kind that the cluster does not serve. Before the SnapshotContent is bound, an upload returns `reason: ImportContentNotBound` and a read returns `reason: Conflict` | For temporary unavailability, retry with a delay within a bounded period, then fail. If the object is not in `Import`, create a new object in that mode. Duplicate objects or incorrect stored manifests require a new import with corrected content: stored manifests cannot be replaced. A retry with the same manifests succeeds |
| `413` | The upload request body exceeds 64 MiB, or the manifest of one object is too large to be stored | JSON whitespace can be removed from a large body without changing the content. If the body still exceeds the limit, or the error names an object, fail the operation. Do not remove manifests or split one node's upload across requests |
| `500` | An internal error of the module while serving the request, with `reason: InternalError` | Retry the request with a delay. If the error repeats, check the logs of the `state-snapshotter` controller |
| `502` | Only for VolumeSnapshot nodes and nodes of other modules: the module serving the node got no response from the `state-snapshotter` aggregated API | Retry the request with a delay |
| `503` | The aggregated API is temporarily not serving requests: the module is starting, restarting, or has not loaded its snapshot registry yet. Also returned when the module could not find out whether the kind of an object in an imported node is namespaced, or could not check the rights of the caller | Retry the request with a delay |

A mistake in the address or the HTTP method usually returns `403`, not `404` or `405`. Rights are granted on specific
subresources in specific API groups and are checked by URL before the request is routed. The HTTP method is checked as
an RBAC verb: `GET` as `get`, `POST` as `create`. The module roles grant only `get` on the download endpoints and only
`create` on the upload endpoints. So a typo in an endpoint name, a request through a group that does not serve it, and a
wrong method all fail the rights check.

If `403` is returned for an address that looks correct, check the HTTP method, the address and the role bindings in that
order. The roles are listed in
[Configuring external-system access to the cluster](#configuring-external-system-access-to-the-cluster). If all requests
return `403` right after the module is installed, retry them after a while: the aggregated role is filled in
automatically.
