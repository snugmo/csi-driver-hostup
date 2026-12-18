# Design Notes (DRAFT)

> **Status:** Draft — early thinking captured during repository setup. Nothing
> here is implemented; treat everything as a starting point for discussion.

## Components

Following the structure of upstream Kubernetes CSI drivers (e.g.
[csi-driver-iscsi][iscsi]), the driver is expected to consist of:

1. **Controller service** — implements `Identity` + `Controller` gRPC
   services; talks to the HostUp API to create/delete volumes and
   attach/detach them to nodes.
2. **Node service** — implements `Identity` + `Node` gRPC services; runs on
   every node and makes volumes available at pod volume paths (device
   discovery, filesystem setup, bind mounts).
3. **HostUp API client** — a small Go client for `https://cloud.hostup.se`
   covering the volume endpoints, job polling, RFC 7807 error handling, and
   rate-limit-aware retries.

Standard upstream sidecar containers are expected to be used rather than
reimplementing their logic:

| Sidecar | Purpose |
|---|---|
| `external-provisioner` | Turns PVCs into `CreateVolume`/`DeleteVolume` calls |
| `external-attacher` | Turns `VolumeAttachment` objects into publish/unpublish calls |
| `node-driver-registrar` | Registers the node plugin with the kubelet |
| `livenessprobe` | Health-checks the plugin containers |

(`external-resizer` only if/when expansion support lands.)

## Deployment model

- **Node plugin:** `DaemonSet` with the node socket exposed to the kubelet via
  `/var/lib/kubelet/plugins/kubernetes.io/csi/...`.
- **Controller plugin:** `StatefulSet` (or `Deployment`) running the
  controller service plus `external-provisioner` and `external-attacher`.
- **`CSIDriver` object:** declares `attachRequired: true`, `podInfoOnMount`
  as needed, and the driver name (proposed: `csi.hostup.se`).
- **RBAC:** service accounts and roles for the controller and node
  service accounts (secrets, events, volumeattachments, nodes, etc.,
  following upstream manifests).
- **Credentials:** a Kubernetes `Secret` holding the HostUp API key, mounted
  or injected into the controller (and node, if needed) pods. The key should
  be scoped to volume operations only.

## Key flows (sketch)

### Provisioning

1. `external-provisioner` observes a PVC and calls `CreateVolume`.
2. Driver calls `POST /api/v2/volumes` with the requested size/parameters and
   records the returned volume ID.
3. Driver polls `GET /api/jobs/{jobId}` until the job completes.
4. `CreateVolume` returns the volume ID as the volume handle.

### Attach

1. Scheduler places a pod; `external-attacher` creates a `VolumeAttachment`.
2. Driver calls `POST /api/v2/volumes/{id}/actions/attach` targeting the
   node's VPS and polls the job.
3. `ControllerPublishVolume` returns once the volume is attached.

### Node stage/publish

1. `NodeStageVolume`: locate the attached device on the node, create a
   filesystem if none exists, and mount it at a staging path.
2. `NodePublishVolume`: bind-mount the staging path to the pod's volume path.

## HostUp API client considerations

- **Errors:** parse RFC 7807 Problem Details and branch on the stable `code`
  field; map "not found" to CSI `NOT_FOUND` where appropriate (e.g. deleting an
  already-deleted volume must succeed).
- **Jobs:** long-running actions return 202 + job. Implement a shared poller
  with configurable timeout/backoff; surface job failures as gRPC errors with
  actionable messages.
- **Rate limits:** ~300 requests / 5 min per key. Keep client-side caches of
  volume state, batch where possible, and honor retry hints on 429s.
- **IDs:** treat HostUp IDs as opaque strings (per HostUp guidance).

## Security considerations

- The API key grants significant account access; store only in a `Secret`,
  restrict its scope, and scrub it from logs and error messages.
- Node plugin runs privileged (mount/format operations); keep the container
  image minimal and the manifest tight.

## Open design questions

Mirrors the open questions in [purpose-and-scope.md](purpose-and-scope.md):

- Node → VPS mapping strategy (provider ID vs. metadata vs. configuration).
- Device discovery on the node after attach (scan by serial? stable symlinks?).
- Which `StorageClass` parameters to expose (size granularity, filesystem
  type, region/zone if applicable).
- Whether to support `LIST_VOLUMES`/`GET_CAPACITY` (useful for quota reporting
  and debugging).

[iscsi]: https://github.com/kubernetes-csi/csi-driver-iscsi
