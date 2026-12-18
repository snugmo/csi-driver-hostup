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

No `external-resizer` sidecar: HostUp confirmed (2026-12-18) that volume
expansion does not exist in the API, so the driver advertises expansion as
unsupported.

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
  or injected into the controller (and node, if needed) pods. Required scopes:
  `read:vm`, `write:storage`, `write:vm`; there is no volumes-only scope, so
  narrow the key with IP restrictions and an expiry date (HostUp guidance).

## Key flows (sketch)

### Provisioning

1. `external-provisioner` observes a PVC and calls `CreateVolume`.
2. Driver calls `POST /api/v2/volumes` with the requested size/parameters and
   records the returned volume ID.
3. HostUp advises not to trust the create response: poll
   `GET /api/v2/volumes/{id}` until the volume settles.
4. `CreateVolume` returns the volume ID as the volume handle.

### Attach

1. Scheduler places a pod; `external-attacher` creates a `VolumeAttachment`.
2. Driver calls `POST /api/v2/volumes/{id}/actions/attach` targeting the
   node's VPS plus a disk slot, then verifies via
   `GET /api/v2/volumes/{id}` / `GET /api/v2/vps/{id}/disks` (the action's
   response/job shape is undocumented).
3. `ControllerPublishVolume` returns once the volume is attached.

### Node stage/publish

1. `NodeStageVolume`: locate the attached device on the node (poll/retry —
   hotplug can be delayed and the VPS may need a restart), create a
   filesystem if none exists, and mount it at a staging path.
2. `NodePublishVolume`: bind-mount the staging path to the pod's volume path.

## HostUp API client considerations

- **Errors:** parse RFC 7807 Problem Details and branch on the stable `code`
  field; map "not found" to CSI `NOT_FOUND` where appropriate (e.g. deleting an
  already-deleted volume must succeed).
- **Jobs and state polling:** long-running actions generally return 202 +
  job, but for volumes HostUp advises polling `GET /api/v2/volumes/{id}` and
  `GET /api/v2/vps/{id}/disks` instead of trusting action responses.
  Implement both a job poller and state polling, with configurable
  timeout/backoff; surface failures as gRPC errors with actionable messages.
- **Idempotency guards:** attach/detach idempotency is undocumented; read
  volume state before acting and treat "already in the desired state" as
  success.
- **Rate limits:** ~300 requests / 5 min per key. Keep client-side caches of
  volume state, batch where possible, and honor retry hints on 429s.
- **IDs:** treat HostUp IDs as opaque strings (per HostUp guidance).

## Security considerations

- The API key grants significant account access; store only in a `Secret`,
  restrict its scope, and scrub it from logs and error messages.
- Node plugin runs privileged (mount/format operations); keep the container
  image minimal and the manifest tight.

## Design decisions and remaining questions (updated 2026-12-18)

Decided, based on HostUp support answers:

- **Node → VPS mapping:** there is no guest metadata service. Inject the VPS
  ID into the node plugin's configuration (per-node value keyed by the node
  name from the downward API, e.g. ConfigMap or node annotation); fallback is
  resolving the node's public IP against `GET /api/v2/vps`.
- **StorageClass parameters:** size only (10–1000 GB, whole GB). No region,
  zone, or volume type exists to expose.
- **No expansion support:** expansion does not exist in the API; no resizer
  sidecar, and unsupported capabilities are advertised as such.
- **Idempotency strategy:** read `GET /api/v2/volumes/{id}` before mutating
  actions (HostUp does not document idempotent attach/detach).
- **Detach safety:** the platform performs no guest-side checks, so the
  driver must guarantee unmount-before-detach ordering (standard CSI flow).

Still open:

- **Device identification in the guest:** VirtIO SCSI puts volumes at
  `/dev/sdb` onward, but the serial/`by-id` identifier is unconfirmed and
  hotplug can be delayed (restart sometimes required). Final discovery
  strategy waits on HostUp confirmation.
- **Provisioning vs. scheduling:** whether `POST /api/v2/volumes` accepts a
  target server at creation time or can provision unattached — decides
  `volumeBindingMode` (Immediate vs. WaitForFirstConsumer).
- Whether to support `LIST_VOLUMES`/`GET_CAPACITY` (useful for quota
  reporting and debugging).

[iscsi]: https://github.com/kubernetes-csi/csi-driver-iscsi
