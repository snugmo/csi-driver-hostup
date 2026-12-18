# Purpose and Scope (DRAFT)

> **Status:** Draft — written during repository setup, before any code exists.
> Expect corrections as the HostUp API and CSI requirements are studied further.

## Background

### Kubernetes CSI

The [Container Storage Interface (CSI)][csi-docs] is the standardized interface
Kubernetes uses to integrate third-party storage systems. A CSI driver exposes
gRPC services (Identity, Controller, Node) that the Kubernetes control plane
and kubelet call to provision, attach, mount, and unmount storage. Storage
classes reference the driver by name, and users consume storage through standard
`PersistentVolume` and `PersistentVolumeClaim` objects.

### HostUp

[HostUp][hostup] operates VPS and Cloud VPS infrastructure at
`cloud.hostup.se`. Its [REST API][hostup-api] exposes, among other things,
block storage volumes for VPS instances:

| Operation | Endpoint |
|---|---|
| List volumes | `GET /api/v2/volumes` |
| Create a volume | `POST /api/v2/volumes` |
| Get a volume | `GET /api/v2/volumes/{id}` |
| Delete a volume | `DELETE /api/v2/volumes/{id}` |
| Attach a volume to a VPS | `POST /api/v2/volumes/{id}/actions/attach` |
| Detach a volume | `POST /api/v2/volumes/{id}/actions/detach` |

Authentication uses API keys (`Authorization: Bearer <API key>`). Long-running
actions return a job (HTTP 202) that must be polled via `GET /api/jobs/{jobId}`.
Errors are RFC 7807 Problem Details documents with a stable `code`. API keys are
rate-limited to roughly 300 requests per five minutes.

## Purpose

Provide a Kubernetes CSI driver that lets clusters running on HostUp VPS
instances use HostUp volumes as persistent storage, so that workloads get
dynamically provisioned, attached, mounted, and cleaned up volumes through
standard Kubernetes primitives — no manual volume management, no
cloud-specific integration code in user workloads.

## Goals

1. **Dynamic provisioning:** create and delete HostUp volumes on demand from
   `PersistentVolumeClaim` objects bound to a `StorageClass`.
2. **Attachment:** attach a provisioned volume to exactly one node (the node
   running the consuming pod) and detach it on release.
3. **Mounting:** stage and publish the volume on the node (filesystem creation
   and bind-mounts handled by the kubelet/CSI node plugin).
4. **Reliability:** implement CSI idempotency requirements so operations can be
   safely retried after node restarts or control-plane rescheduling.
5. **Operability:** ship Kubernetes manifests (RBAC, `CSIDriver` object,
   controller/node workloads) under `deploy/` and document configuration,
   including how the HostUp API key is provided to the driver.

## Non-goals (initial version)

- **Volume snapshots and cloning.** The public HostUp volume API does not
  (currently) expose snapshot endpoints; VPS-level snapshots exist but are a
  different resource. Revisit once the API evolves.
- **Online volume expansion.** No expansion endpoint was found in the public
  API at the time of writing; needs verification.
- **Multi-attach / read-write-many volumes.** HostUp volumes attach to a single
  VPS, so volumes are `ReadWriteOnce` only.
- **Filesystem-agnostic block passthrough.** The initial version targets
  filesystem volumes; raw block mode may be added later.
- **Supporting non-HostUp clusters.** The driver is only meaningful where the
  HostUp API can manage the node's VPS.

## Proposed CSI operation mapping

| CSI call | Driver behavior |
|---|---|
| `Identity` (probe/get info) | Report driver name, version, capabilities |
| `CreateVolume` | `POST /api/v2/volumes`, poll job until completed |
| `DeleteVolume` | `DELETE /api/v2/volumes/{id}` (idempotent: succeed if already gone) |
| `ControllerPublishVolume` | `POST /api/v2/volumes/{id}/actions/attach` to the node's VPS, poll job |
| `ControllerUnpublishVolume` | `POST /api/v2/volumes/{id}/actions/detach`, poll job (idempotent) |
| `NodeStageVolume` | Wait for the device to appear on the node; create filesystem if needed |
| `NodePublishVolume` | Bind-mount the staged volume to the pod volume path |
| `NodeUnstage/UnpublishVolume` | Unmount and clean up |

How the driver learns the device name on the node (and how it maps a Kubernetes
node to a HostUp VPS ID) is an **open question** — see below.

## Constraints and considerations

- **Rate limits.** ~300 API requests per 5 minutes per key. The driver must be
  frugal: cache volume state, avoid polling storms, and back off on 429s.
- **Asynchronous operations.** Attach/detach (and likely create/delete) are
  jobs; the driver must poll `GET /api/jobs/{jobId}` with sensible
  timeouts and propagate progress to CSI callers.
- **Authentication.** The API key is a powerful credential. It should be
  scoped to the minimum privileges needed (volume management), delivered via a
  Kubernetes `Secret`, and never logged.
- **Idempotency.** CSI requires `CreateVolume` (with the same name/parameters)
  and delete/unpublish operations to be safe to retry. HostUp's job model and
  stable error codes help here, but the mapping must be designed carefully.
- **Single-node semantics.** Volumes can only be attached to one VPS at a
  time; the driver must reject or queue conflicting attach requests.

## Open questions

1. How does a Kubernetes node map to a HostUp VPS ID? (Node name metadata?
   provider ID? configuration?)
2. After `attach`, what device path or symlink appears on the node, and how
   long does it take?
3. Does the volume API support sizing tiers, filesystem selection, or region
   parameters that should be surfaced as `StorageClass` parameters?
4. Is volume expansion available anywhere in the API (possibly under a
   different endpoint)?
5. Is there a sandbox/test environment or a read-only API key scope suitable
   for e2e testing?
6. What driver name should be used? Proposal: `csi.hostup.se` (following the
   reverse-DNS convention of upstream drivers such as `hostpath.csi.k8s.io`).

## References

- [Kubernetes CSI documentation](https://kubernetes-csi.github.io/docs/)
- [CSI specification](https://github.com/containerstorageinterface/container-storage-interface/blob/master/spec/spec.md)
- [kubernetes-csi/csi-driver-iscsi](https://github.com/kubernetes-csi/csi-driver-iscsi) — closest upstream reference (block storage, attachable volumes)
- [HostUp API index (llms.txt)](https://developer.hostup.se/llms.txt)
- [HostUp quickstart](https://developer.hostup.se/quickstart.md)
- [HostUp authentication and scopes](https://developer.hostup.se/concepts/authentication.md)
- [HostUp jobs concept](https://developer.hostup.se/concepts/jobs.md)
- [HostUp rate limits](https://developer.hostup.se/concepts/rate-limits.md)

[csi-docs]: https://kubernetes-csi.github.io/docs/
[hostup]: https://cloud.hostup.se
[hostup-api]: https://developer.hostup.se/llms.txt
