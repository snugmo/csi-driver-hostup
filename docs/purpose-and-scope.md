# Purpose and Scope (DRAFT)

> **Status:** Written during repository setup; kept current through the four
> HostUp support rounds (latest 2026-12-19). The API mapping table and
> constraints reflect the confirmed OpenAPI spec; implementation status lives
> in work-plan.md.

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

- **Volume snapshots and cloning.** Confirmed by HostUp support (2026-12-18):
  no volume-level snapshot or clone operation exists; snapshots/backups are
  server-level only. Revisit once the API evolves.
- **Online volume expansion — deferred to a fast follow-up (decided
  2026-12-18).** Support initially said expansion was unavailable, but a
  manual test disproved it: `POST /api/v2/vps/{id}/actions/resize-disk`
  with a `diskId` grew an attached 10 GiB volume disk to 11 GiB. Expansion
  is platform-supported, but it is **not** part of v0.1 — it ships as a fast
  follow-up (work-plan task 3.7). v0.1 covers provisioning/attach/stage only.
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
| `CreateVolume` | `POST /api/v2/volumes` (`targetVpsId` + `sizeGb`, 10–1000 GiB); **synchronous** — 201 returns it already attached; target from the CSI topology or `--vps-id` |
| `DeleteVolume` | `DELETE /api/v2/volumes/{id}` (idempotent: succeed if already gone; `volume_attached` → retryable) |
| `ControllerPublishVolume` | `POST /api/v2/volumes/{id}/actions/attach` (`vpsId` + `diskSlot` scsi1–scsi6); 202 + job; verify via volume status / `GET /api/v2/vps/{id}/disks`. Normally a no-op because create already attaches |
| `ControllerUnpublishVolume` | `POST /api/v2/volumes/{id}/actions/detach` keeping the volume; 202 + job; wait for the job and confirm `available` (idempotent) |
| `ControllerExpandVolume` (deferred, post-v0.1) | `POST /api/v2/vps/{vpsId}/actions/resize-disk` (diskId, sizeGb, incremental) |
| `NodeExpandVolume` (deferred, post-v0.1) | Grow the filesystem on the node (e.g. `resize2fs`) |
| `NodeStageVolume` | Wait for the device to appear on the node; create filesystem if needed |
| `NodePublishVolume` | Bind-mount the staged volume to the pod volume path |
| `NodeUnstage/UnpublishVolume` | Unmount and clean up |

Node → VPS mapping and on-node device discovery were the main unknowns here;
first-round answers from HostUp support are recorded under "Open questions"
below (the device serial identifier is still unconfirmed).

## Constraints and considerations

- **Rate limits.** ~300 API requests per 5 minutes **per key** — the limit
  is per key, so controller and node plugin should use separate keys (each
  gets its own allowance). Tight for clusters with many PVCs: cache recent
  reads, avoid polling storms, and handle 429 (retryable; per the OpenAPI
  spec 429s carry `Retry-After` seconds plus `X-RateLimit-*` headers; the
  driver honours `Retry-After`, else exponential backoff with jitter).
- **Asynchronous operations.** Attach/detach answer 202 with a queued job
  (`operation.jobId`, `operation.pollUrl`); poll `GET /api/jobs/{jobId}`
  (legacy endpoint, outside `/api/v2`, payload wrapped in `data`) until
  `completed`/`failed`. Create is the exception: it is **synchronous**
  (201 with the volume already attached). Volume data can be up to 30 s
  stale, so verify final state via `GET /api/v2/volumes/{id}`.
- **Authentication and scopes.** The API key is a powerful credential.
  Required scopes: `read:vm` (list/get), `write:storage` (create/delete), and
  `write:vm` + `write:storage` (attach/detach). There is no volumes-only
  scope; narrow keys with IP restrictions and an expiry date instead. Deliver
  the key via a Kubernetes `Secret` and never log it.
- **Idempotency.** CSI requires `CreateVolume` (with the same name/parameters)
  and delete/unpublish operations to be safe to retry. HostUp's job model and
  stable error codes help here, but the mapping must be designed carefully.
  **Names can repeat** (support, 2026-12-19): name matching is a
  best-effort idempotency aid, not an identity guarantee.
- **Single-node semantics.** A volume is attached to one VPS at a time, but
  the API implements *move* as a single attach call to a different VPS (data
  kept). The driver still refuses cross-VPS publishes in v0.1: a move is
  only safe when the other node has unmounted the volume (support's move
  flow: unmount → detach → wait for `available` + `attachedVpsId` null →
  attach to a free slot).
- **Pay-as-you-go only.** Volumes attach only to pay-as-you-go VPSes; the
  driver should pre-check and fail with a clear message otherwise.
- **Detach is unguarded.** HostUp does not check whether the guest is using
  the disk when detaching — the platform can yank the device out from under a
  mounted filesystem. Unmount enforcement must live in the driver (standard
  CSI ordering: unpublish/unstage before controller-unpublish).
- **No volume update operation.** The volume name is set at creation and
  cannot be changed; idempotent `CreateVolume` must list volumes and match
  on name.
- **Volume ID reuse (fixed platform-side, 2026-12-19).** A deleted
  volume's ID was observed on a later unrelated volume; HostUp traced it to
  two API bugs (volume ID derived from the disk slot; a new disk inheriting
  an old volume ID when the storage name was reused) and fixed both for new
  volumes. IDs are now stable through detach, reattach and verified moves,
  and recreating a deleted volume yields a fresh ID. The driver keeps its
  identity-token verification as defense in depth. See design notes.
- **Provisioning quota.** The account storage allowance (GB) is the
  practical limit; per-server quota is readable via
  `GET /api/v2/vps/{id}/storage-quota`. Surface quota errors clearly.
- **Hotplug timing.** HostUp notes a VPS sometimes needs a restart before a
  new disk appears; a manual test (2026-12-18) showed immediate hotplug on
  a recent guest. The node plugin must still wait/retry rather than assume
  immediate appearance.
- **VirtIO SCSI devices.** System disk is `/dev/sda`; volumes surface as
  `/dev/sdb` onward (virtio-scsi, one controller per disk). Each volume
  carries a slot-derived QEMU serial `drive-scsi{N}` with a
  `/dev/disk/by-id` symlink — stable across cycles but *not* tied to the
  volume ID. `/dev/sdX` letters must not be trusted (LUN-remap warning
  observed); identify devices by serial or exact size.

## Open questions (updated 2026-12-19 after HostUp support rounds 1–4)

Answered:

1. **Node → VPS mapping:** no guest metadata service exists in the v2 API.
   Recommended: inject the VPS ID into the node plugin configuration (per-node
   value); fallback is resolving the node's public IP against
   `GET /api/v2/vps`. See design notes.
2. **Device path:** VirtIO SCSI; system disk `/dev/sda`, volumes appear as
   `/dev/sdb` onward. Manual attachment test (2026-12-18) confirmed:
   immediate hotplug of a dedicated virtio-scsi controller per volume,
   slot-derived QEMU serial `drive-scsi{N}` (not volume-ID-derived), exact
   size match (10 GB → 10 GiB). HostUp's "restart sometimes needed" caveat
   did not reproduce. Details in design notes.
3. **StorageClass parameters:** size is the main knob — whole-GB integers
   10–1000 confirmed (odd-size test); `sizeGb` counts binary GiB
   (decisive test: 13 → exactly 27,262,976 sectors). No region/zone (single
   location, Älvsjö/Stockholm), no volume type or protocol choice; volume
   name is optional at creation (customer-settable per the create dialog)
   and immutable afterwards.
4. **Expansion/snapshots:** snapshots confirmed not available for volumes
   (out of scope). Expansion was initially reported unavailable but a manual
   test later disproved that; it is platform-supported and deferred to a fast
   follow-up after v0.1 (see Non-goals and work-plan task 3.7).
5. **Test environment:** no sandbox — "test keys" hit real services. E2E will
   run against a real account; volumes attach only to pay-as-you-go VPSes
   (test bed: `outpost.nlgd.se`), and volumes count toward the account storage
   allowance.
6. **Driver name:** decided — `csi.hostup.se` (reverse-DNS convention,
   e.g. `hostpath.csi.k8s.io`); used by the CSIDriver object and the
   deployment manifests in `deploy/`.

Second Q&A round (2026-12-18) added:

7. **Provisioning model:** unattached volumes are a real platform state
   (`Unassigned`); detach can keep a disk as a volume. Whether
   `POST /api/v2/volumes` accepts an omitted server is unconfirmed — top of
   the staff list; fallbacks are `WaitForFirstConsumer` or create-then-detach.
8. **Volume states:** creation phase → `Attached`; after detach →
   `Unassigned`. Exact enum names and any error state pending staff.
9. **Slots:** the attach slot is a caller-side choice; free slots are
   knowable beforehand. Do not rely on the attach response; read
   `GET /api/v2/vps/{id}/disks`.
10. **Guest device correlation:** resolved empirically — the disks list
    reports `guestDevice` (e.g. `/dev/sdb`) per disk named `scsi{N}` (QEMU
    serial is `drive-` + name), and the volume object exposes
    `attachedVpsId`, `status` (observed `attached`), and action gates. No
    volume ID appears on disks; linkage relies on the slot chosen at
    attach. See design notes.
11. **Fixed-price pre-check:** `GET /api/v2/vps/{id}/details` reports action
    gates — the documented "may this server do X" read.
12. **No volume update operation.** Name is set at creation and immutable;
    the volume `id` is the identity. Idempotent `CreateVolume` should list
    volumes and match on name.
13. **Limits:** the account storage allowance (GB) is the practical
    provisioning limit; per-server quota via
    `GET /api/v2/vps/{id}/storage-quota`; max disks per VPS undocumented;
    1 GB step size unconfirmed.
14. **Detach has no guest-side guard** — unmount-before-detach is the
    driver's responsibility (confirmed).

Pending from HostUp staff: field-level request/response schemas, exact
status enums, error-code reference, serial/`by-id` confirmation,
resize/snapshot roadmap.

Round 3 (support answers + further testing): granularity = whole GB 10–1000
(odd-size test); custom names customer-settable (create dialog); detach
keeps the volume by default and the disk-delete endpoint is the destructive
sibling to avoid; `scsi{N}` ↔ slot correspondence consistent with the
documented layout; `incremental` behaves as a delta; disks grow only; guest
agent supported but freshness undocumented (usable as a blocking signal
only); `createdAt` unreliable (keep our own stamp). ID reuse confirmed in
the user's own records (deleted volume's ID on a new live volume); staff
verifying. Size units resolved: `sizeGb` counts binary GiB (13 GB volume →
exactly 27,262,976 sectors; support's decimal claim retracted).
Follow-up round answered: design for no server-side duplicate-name guard
(resolve matches by recorded size); rate limits are per key with
undocumented 429 shape (handle generically; separate keys for controller
and node); create-then-detach is a supported fallback if create requires a
server (pick the provisioning host deliberately). Remaining with staff:
schemas (name field/uniqueness, status enums, error codes),
duplicate-guard and 429-shape confirmation, create-with-server
confirmation, incremental streaming confirmation, resize 1000 GB cap.

Round 4 (2026-12-19): HostUp shipped the machine-readable OpenAPI spec
(`https://developer.hostup.se/openapi.json`, vendored at
`docs/openapi.json`) and fixed the two ID-reuse bugs. Nearly all staff
pendings are resolved:

15. **Create semantics:** `POST /api/v2/volumes` requires `targetVpsId` +
    `sizeGb` (whole GiB, 10–1000) and is synchronous — 201 returns the
    volume already attached; the platform picks the disk slot. Support
    recommends `WaitForFirstConsumer`; the driver resolves the target from
    the CSI request topology with `--vps-id` as fallback.
16. **Status enum:** `available`, `attached`, `creating`, `deleting`,
    `error` (OpenAPI spec).
17. **Error codes are documented per endpoint** (RFC 7807 with stable
    `code`): e.g. `volume_already_attached`/`volume_not_attached`/
    `volume_attached` (400), `volume_operation_in_progress` (409),
    `disk_limit_exceeded`/`cloud_access_disabled` (403),
    `vps_not_found`/`volume_not_found` (404), `upstream_failed` (502).
    Support additionally reports `409 disk_slot_occupied` for occupied
    attach slots; that code is **not** in the spec — the driver treats
    unknown 409s as retryable rather than branching on it.
18. **Slots:** attach accepts `diskSlot` `scsi1`–`scsi6` only (default
    `scsi1`) and does not check slot availability — the driver picks a free
    slot from `GET /api/v2/vps/{id}/disks` and fails when all six are used.
19. **Names can repeat:** do not rely on name matching alone for retries.
20. **429 shape:** `Retry-After` seconds plus `X-RateLimit-*` headers.
21. **Volume ID reuse:** root-caused to two platform bugs, both fixed for
    new volumes; the affected legacy volume got a fresh ID
    (`vol_06h8k5r4ksvymtmnq9b2vkwcmm`; the reused ID now returns 404).
22. **Sponsorship:** HostUp does not offer sponsorship/testing credits;
    e2e testing stays on the user's personal account (test bed
    `outpost.nlgd.se`).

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
