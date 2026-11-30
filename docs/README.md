---
title: "The state-snapshotter module"
description: "About what the state-snapshotter module does, why it's needed, and how to use it."
search: "Unified snapshots, universal snapshots, namespace snapshots, backup, backup system, snapshot"
relatedLinks:
  - title: "The storage-foundation module"
    url: /modules/storage-foundation/
  - title: "Backup integration"
    url: backup_integration.html
  - title: "Working with Snapshots"
    url: user_guide.html
---

The `state-snapshotter` module is a critical infrastructure component of Deckhouse Platform designed to create and
restore snapshots of Kubernetes resource state. It is used by other Deckhouse Platform components that need to work
with state snapshots.

## Unified snapshots {#unified-snapshots}

Unified snapshots is the Deckhouse Platform solution for snapshots built on the `state-snapshotter` and
[`storage-foundation`](/modules/storage-foundation/) modules. A snapshot holds the manifests of Kubernetes objects
together with the data of their volumes. It covers a namespace or an individual resource, such as a PVC. A snapshot
can be downloaded out of the cluster, loaded back into the same or another cluster, and restored there.

The modules divide the work as follows:

- `state-snapshotter` builds the snapshot tree: the root Snapshot of the namespace and its child nodes. It captures and
  stores the manifests of the namespace objects and prepares them for restoration. It also builds the tree of a
  snapshot loaded from outside the cluster in `Import` mode. Modules whose objects cannot be restored from a manifest
  alone, such as [`virtualization`](/modules/virtualization/), register their own snapshot kinds with
  CustomSnapshotDefinition and add their nodes to the tree.
- `storage-foundation` creates volume snapshots through the CSI driver at the request of `state-snapshotter` and
  restores volumes from them. In the snapshot tree, the data of a PVC is a VolumeSnapshot node. The module transfers
  volume data over HTTP with DataExport and DataImport objects.

The `d8 snapshot restore` command and the Deckhouse web UI apply the prepared manifests in the namespace of the
snapshot. Restored PVCs get their data from the volume snapshots.

An external backup system works with Unified snapshots through the Kubernetes API server, with ordinary HTTP requests
and Kubernetes objects. To create a backup, it creates a Snapshot, waits until the snapshot is ready, downloads the
manifests of every node of the tree and the volume data, and keeps them in its own storage. To restore, it creates a
Snapshot in `Import` mode in the target namespace and uploads the nodes and the volume data into it. The state is then
restored with `d8 snapshot restore` or the Deckhouse web UI, or the external system reads the manifests prepared for
applying and applies them itself. The contract is described in [Backup integration](backup_integration.html).

What a snapshot contains depends on the resource kind. Most objects are saved as manifests. Objects managed by a
controller or created by Deckhouse Platform modules are not captured. The contents of a node of another module's
snapshot kind are defined by that module. For details, see [What gets captured](user_guide.html#what-gets-captured).
Volume snapshots depend on snapshot support in the CSI driver and the storage system. Without the `storage-foundation`
module, volume data cannot be downloaded or uploaded, and only snapshots of manifests remain available.

```mermaid
flowchart TD
  client["External backup system, d8, Deckhouse web UI"]
  api["Kubernetes API server"]
  subgraph ss ["state-snapshotter"]
    tree["Snapshot tree: root Snapshot and child nodes"]
    manifests["Manifests of namespace objects"]
  end
  domain["Modules with their own snapshot kinds, such as virtualization"]
  subgraph sf ["storage-foundation"]
    volumes["Volume snapshots: VolumeSnapshot nodes"]
    transfer["Volume data transfer over HTTP: DataExport, DataImport"]
  end
  csi["CSI driver and storage system"]
  client --> api
  api --> tree
  tree --> manifests
  domain -- "child nodes" --> tree
  tree -- "volume capture and restore" --> volumes
  volumes --> csi
  transfer -- "volume data" --> volumes
  client -. "volume data" .-> transfer
```

## Main features

The module lets you:

- Capture the state of Kubernetes resources in a namespace, including custom resources, ConfigMap, Secret, and other
  objects.
- Store the captured state for subsequent reading and restoration.
- Split large volumes of stored data into chunks.
- Restore resources from a previously created snapshot.
- Manage the retention period and cleanup of snapshot data.
- Use snapshots for backup, disaster recovery, and migrating state between clusters.
- Provide other Deckhouse Platform components with a mechanism for capturing and restoring resource state.

## How the module works

To create a snapshot, the user creates a Snapshot object in the required namespace. The module determines the objects
to include in the snapshot, captures their state, and stores the result for subsequent reading or restoration.

More on working with the module:

- [Working with Snapshots](user_guide.html): creating, downloading, uploading, and restoring snapshots with Snapshot
  and `d8`;
- [Backup integration](backup_integration.html): the HTTP API contract for external systems;
- [Working with snapshot archives](snapshot_archives.html): the archive format shared by `d8` and the Deckhouse web UI.

## Limitations

The module captures resources of its namespace. Of the cluster-wide resources, only the Namespace is captured.

{{< alert level="warning" >}}
Do not disable the `state-snapshotter` module: it is used by other Deckhouse Platform components that work with state
snapshots.
{{< /alert >}}
