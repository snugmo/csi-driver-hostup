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

`external-resizer` sidecar: expansion is platform-supported (observed
2026-12-18 via `resize-disk`) but is **deferred to a fast follow-up after
v0.1** (decided 2026-12-18), so v0.1 does not ship the resizer sidecar or
`ControllerExpandVolume`/`NodeExpandVolume`. The follow-up will add both.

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
2. Driver calls `POST /api/v2/volumes` with the requested size and a stable
   name derived from the PVC identity (names are immutable; the volume ID
   remains the identity). Retries list volumes and match on name before
   creating.
3. HostUp advises not to trust the create response: poll
   `GET /api/v2/volumes/{id}` until the volume settles.
4. `CreateVolume` returns the volume ID as the volume handle.

### Attach

1. Scheduler places a pod; `external-attacher` creates a `VolumeAttachment`.
2. Driver picks a free disk slot (caller-side choice; free slots are
   knowable beforehand) and calls
   `POST /api/v2/volumes/{id}/actions/attach` targeting the node's VPS,
   then verifies via `GET /api/v2/volumes/{id}` and
   `GET /api/v2/vps/{id}/disks` (the attach response is undocumented).
   Pre-check server capability via action gates (`GET /api/v2/vps/{id}/details`).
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
- **Rate limits:** ~300 requests / 5 min **per key** (support-confirmed: the
  limit is per key, so the controller and the node plugin should use
  separate keys — each gets its own allowance). 300/5 min is tight for
  clusters with many PVCs: keep client-side caches of volume state (a read
  from moments ago does not need repeating), and handle 429 generically —
  retryable, honour `Retry-After` when present, otherwise exponential
  backoff with jitter (response shape undocumented).
- **IDs:** treat HostUp IDs as opaque strings (per HostUp guidance).

## Guest-side observations (manual attachment test, 2026-12-18)

A manually created 10 GiB volume was attached to a test VPS (Fedora CoreOS
45, recent kernel) via the web admin panel (assumed to use the public v2
API). Observations:

- **Immediate hotplug.** A new virtio-scsi PCI controller appeared and the
  disk was fully available within the same second — no VPS restart needed.
  The "restart sometimes required" guidance did not reproduce on a recent
  guest; applicability unclear.
- **One controller per volume.** The volume arrived as its own virtio-scsi
  PCI device (transitional ID `1af4:1004`, virtio device ID 8), consistent
  with `virtio-scsi-single`.
- **Slot-derived serial.** The disk reported QEMU serial `drive-scsi1`
  (`ID_SERIAL_SHORT=drive-scsi1`; by-id symlink
  `scsi-0QEMU_QEMU_HARDDISK_drive-scsi1`) — matching the hypervisor's
  `scsi{N}` slot naming, *not* the volume ID. Correlating API disks with
  guest devices therefore relies on the disk name/slot from
  `GET /api/v2/vps/{id}/disks` (mapping to be confirmed) or exact-size
  matching.
- **Exact size match.** Requested 10 GB appeared as exactly 10 GiB
  (20971520 × 512-byte sectors): API "GB" behaves as GiB on the device.
- **Do not trust `/dev/sdX` letters.** The kernel logged "LUN assignments
  on this target have changed" during attachment; letters can shift across
  attach/detach cycles. Identify devices by serial or size.
- **Discard/TRIM supported** (`queue/discard_*` populated), useful for
  `mkfs -K`/fstrim behavior later.

## `GET /api/v2/vps/{id}/disks` response (observed 2026-12-18)

Observed on the test VPS after attaching a volume (abridged to one disk):

```json
{
  "id": "vpsdisk_06h8hrbwfjh5pdpxa76y1s6mbw",
  "name": "scsi1",
  "type": "SCSI",
  "device": "/dev/scsi1",
  "guestDevice": "/dev/sdb",
  "isCdrom": false,
  "bootOrder": null,
  "capacity": {"totalGb": 10, "usedGb": 0, "freeGb": 10, "usagePercent": 0},
  "io": {"readGb": 0.01, "writeGb": 0, "readOperations": 103, "writeOperations": 0},
  "actions": {
    "canDetach": {"allowed": true, "reason": null},
    "canResize": {"allowed": true, "reason": null},
    "canExpand": {"allowed": true, "reason": null}
  }
}
```

Implications:

- **`guestDevice` gives direct correlation** — the platform reports the
  in-guest device path (`/dev/sdb`) per disk. After attach, the driver finds
  the disk for the slot it chose (e.g. `scsi1`) and uses its `guestDevice`;
  no slot-order guessing needed.
- **`name` is the hypervisor slot name** (`scsi0` root, `scsi1` first
  volume, `ide0` CD-ROM with `guestDevice: null`); the guest QEMU serial
  `drive-scsi1` is literally `drive-` + `name`, confirming the serial is
  slot-derived.
- **Disks have their own typed IDs** (`vpsdisk_…`) distinct from volume IDs,
  and the list carries **no volume ID field** — volume ↔ disk linkage must
  come from the slot chosen at attach time (or a before/after diff), unless
  the volume object exposes attachment details (to be confirmed).
- **Size units confirmed**: a 10 GB volume reports `capacity.totalGb: 10`
  and appears as exactly 10 GiB in the guest.
- **Per-disk action gates** (`canDetach`/`canResize`/`canExpand` with
  reasons, e.g. "Cannot detach root disk.") are usable for pre-checks;
  `bootOrder` identifies the root disk, which the driver must never touch.
- **`canExpand: true` on a volume-backed disk** is ambiguous given the
  stated absence of volume resize — flagged for HostUp.

The web UI uses `GET /api/v2/vps/{id}/storage` (also public v2), a superset
of the same `disks` array plus guest-side information:

- `filesystems`: mountpoints/types/devices/capacity as seen from inside the
  guest (e.g. `/boot` ext4 on `sda3`, `/etc` xfs on `dm-0`)
- `blockStats`, `vmNotRunning`
- `guestAgentAvailable: true` — HostUp runs a guest agent inside the VPS

Implications:

- The `guestDevice` values are likely provided by (or validated through) the
  guest agent.
- **Defensive pre-detach check:** since the platform performs no guest-side
  checks on detach, the driver can consult `/storage`'s `filesystems` and
  treat a still-mounted volume device as an error/retry — defense in depth
  on top of CSI's unpublish-before-detach ordering. Reliability/freshness of
  the agent data asked HostUp.

## Volume API objects (observed 2026-12-18)

`GET /api/v2/volumes` returns `{"data": [...], "hasMore": bool,
"nextCursor": str|null}` (cursor pagination). Each volume object:

```json
{
  "id": "vol_06h8hnpras7a6xhepkkn1kw2h8",
  "displayId": "vm-11681-disk-3",
  "name": "vm-11681-disk-3",
  "sizeGb": 10,
  "status": "attached",
  "attachedVpsId": "vps_06eyv7ycnkvpp0tvcdw23nyghc",
  "actions": {
    "canAttach": {"allowed": true, "reason": null},
    "canDetach": {"allowed": true, "reason": null},
    "canDelete": {"allowed": false, "reason": "Detach this volume before deleting it."}
  },
  "createdAt": null
}
```

Implications:

- **Volume ↔ VPS linkage is authoritative**: `attachedVpsId` says which VPS
  a volume is attached to; combined with that VPS's disks list the driver
  can reach the `guestDevice`. The volume object does *not* name the
  disk/slot, so with multiple volumes per VPS the driver must track the
  slot chosen at attach (disk name `scsi{N}` ↔ slot N, cross-checked by
  `sizeGb`) or diff the disks list across the attach.
- **Status enum value confirmed**: `attached` (lowercase). Other states
  (creation, `unassigned`, error) pending the staff schema.
- **Names exist and are set by default** (`vm-11681-disk-3` pattern,
  apparently `vm-{vpsNumber}-disk-{n}`); custom names and uniqueness
  unconfirmed. `displayId` mirrors `name` here.
- **Action gates on the volume** (`canAttach`/`canDetach`/`canDelete` with
  reasons) — pre-check material; delete-while-attached is refused with an
  explicit reason.
- **Schema quirk**: `createdAt: null` despite the volume existing — treat
  timestamps as unreliable until clarified.

A second sample (after a 11→13 GiB resize and detach "keep as volume"):

```json
{
  "id": "vol_06h8hnpras7a6xhepkkn1kw2h8",
  "displayId": "Disk from VM 19400",
  "name": "Disk from VM 19400",
  "sizeGb": 13,
  "status": "available",
  "attachedVpsId": null,
  "actions": {
    "canAttach": {"allowed": true, "reason": null},
    "canDetach": {"allowed": false, "reason": "Volume is not currently attached to a VPS."},
    "canDelete": {"allowed": true, "reason": null}
  },
  "createdAt": "2026-12-18T11:40:05.455Z"
}
```

Additional findings:

- **`status: "available"`** — second confirmed enum value (the client-area
  "Unassigned"); this is the state to wait for after detach.
- **The volume tracks the disk size** (`sizeGb: 13` after a +2 GiB
  resize): the `vol_…` object reflects resizes.
- **Action gates flip with state** (`canDetach` false with a reason when
  unattached; `canDelete` true) — usable as pre-checks.
- **`createdAt` populated** (ISO 8601 UTC) — the earlier `null` was an
  anomaly (asked HostUp, unresolved). Do not use `createdAt` for
  ordering/retention/expiry; keep our own creation stamp in the CSI volume
  context.
- **Default name for kept disks**: `Disk from VM {n}` — names can be
  platform-generated. The `id` match with the first sample is explained by
  ID reuse (see next section): the samples were different records, not one
  renamed volume, so the "names are immutable" claim stands.

## Volume ID reuse (confirmed 2026-12-18)

**Volume IDs can be recycled.** A deleted volume's ID
(`vol_06h8hnpras7a6xhepkkn1kw2h8`) was observed on a later, unrelated
13 GiB volume. The user's own records confirm the reuse shape: the first
volume was deleted and its ID now sits on a different live volume. Support
cannot verify from their side and has staff check the ID against the
deleted volume's history; treat reuse as real until told otherwise.

Treat every ID as untrustworthy until proven otherwise: an ID recorded at
create can later address a different volume with different data. The
destructive case is any call taking only an ID — `DeleteVolume` and detach
above all, since a stale ID from driver state can point at a live volume
belonging to another PVC.

Design consequences (per support guidance):

1. **Identity token, not ID alone.** Set an immutable PVC-derived token as
   the volume name (support confirmed the create dialog accepts an optional
   customer-settable name; the API field and uniqueness rules are schema
   questions) and make the CSI `volumeHandle` carry `id + token`, so a
   swapped record is detectable on the next read. If names turn out not to
   be unique, match on name + `sizeGb` and refuse ambiguous cases.
2. **Read before write.** Every attach/detach/resize/delete fetches the
   volume first and compares `id`, name token, and `sizeGb` with the
   recorded attributes. Mismatch → stop, never act.
3. **Fail-safe delete.** Not-found → success (CSI idempotency). Exists but
   mismatched → never delete; return success (avoid provisioner retry
   loops), log loudly, and surface for manual review (e.g. Kubernetes
   Event).
4. **Reconcile against the cluster.** Periodically list volumes, match on
   the naming token, and compare with held PVs; a reused ID shows up as an
   orphan with an unfamiliar token instead of silently passing.

If the API turns out not to expose the name field, an alternative token
carrier is needed (a `sizeGb` + `attachedVpsId` fingerprint is weaker).

## Disk resize / expansion (observed 2026-12-18)

Contrary to the initial support answer, volume-backed disks can be grown:

    POST /api/v2/vps/{vpsId}/actions/resize-disk
    {"diskId": "vpsdisk_...", "sizeGb": 1, "incremental": true}

A 10 GiB volume disk grew to 11 GiB. The response echoed the disk
synchronously (no job observed) and the disks list updated immediately.
This explains the `canExpand: true` action gate on volume-backed disks;
the initial "no volume resize" answer was wrong.

**Guest-side visibility confirmed:** the kernel log shows the resize was
picked up immediately — `sd` reported "Capacity data has changed" and
revalidated `sdb` from 20971520 to 23068672 sectors (10 → 11 GiB) with no
rescan or restart. `NodeExpandVolume` therefore only needs to grow the
filesystem; the block-device size is trustworthy right after
`ControllerExpandVolume`.

Answered since: `incremental` behaves as a delta (two tests plus the panel
wording "Increase by"); disks only grow, never shrink; growth on
pay-as-you-go draws on the account storage allowance; the `vol_…` object
reflects the new size. Remaining: whether resize is capped at the 1000 GB
volume maximum (unconfirmed; staff).

**Size units — resolved 2026-12-18: `sizeGb` counts binary GiB.** Creation
accepted odd whole sizes (no step), and the decisive test settled units:
the 13 GB volume's device showed exactly 27,262,976 sectors
(13,958,643,712 bytes = 13 GiB, confirmed via `lsblk --bytes`), not
25,390,625 (13 GB decimal). Support's
decimal claim was wrong; consistent with earlier samples (size 10 → exactly
20,971,520 sectors; +1 resize → exactly +1 GiB). Rule: `sizeGb` N ⇒ device
of exactly N GiB. Driver rule (now support-endorsed): take capacity from the guest's byte
count (statfs/blockdev) for `NodeGetVolumeStats` and PV capacity — never
`sizeGb × 1000³`; use `sizeGb` only in provisioning requests.

## Relationship to other HostUp repos

Two sibling projects already talk to the HostUp v2 API:

- **libdns-hostup** (`github.com/libdns/hostup`, MIT): DNS record provider
  with a solid client core in `client.go` — RFC 7807 `ProblemDetails`
  parsing, 3-attempt retry with 429/`Retry-After` handling, request-body
  reconstruction for retries, cursor pagination (`hasMore`/`nextCursor`,
  the same envelope as the volume list), and a zone-read cache. Reuse these
  patterns in `pkg/hostup/api` (attribution required). It has no job
  polling — that part is new here.
- **cert-manager-webhook-hostup** (Apache 2.0): webhook with its own
  minimal inline API client (no retry/429 handling).

Open item: extract a shared `hostup-api` module (client core: auth, errors,
retry, pagination, jobs) that all three repos could depend on. Phase 2
keeps `pkg/hostup/api` DNS-agnostic so extraction stays easy.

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
- **StorageClass parameters:** size only (10–1000 GB; step size unconfirmed).
  No region, zone, or volume type exists to expose.
- **Expansion (deferred to fast follow-up after v0.1, decided 2026-12-18):**
  platform supports disk growth via `POST /api/v2/vps/{id}/actions/resize-disk`
  (observed 2026-12-18), but v0.1 does not ship it. The follow-up will add the
  `external-resizer` sidecar; `ControllerExpandVolume` maps to resize-disk
  (requires the diskId tracked at attach time); `NodeExpandVolume` grows the
  filesystem; advertise the expansion capability accordingly. v0.1 must NOT
  advertise `MODIFY_VOLUME_ATTRS`/expansion capability so COs don't attempt it.
- **Idempotency and identity strategy:** read `GET /api/v2/volumes/{id}`
  before mutating actions (HostUp does not document idempotent attach/detach,
  and IDs can be reused — see above). `CreateVolume` retries list volumes
  and match on the PVC-derived name token; the volume handle carries
  `id + token` so a swapped record is detectable; mismatched records are
  never mutated or deleted.
- **Device correlation via `guestDevice`:** the disks list reports the
  in-guest device path per disk (observed 2026-12-18); after attach, the
  driver matches the disk for the slot it chose and uses `guestDevice`.
  Carry the slot/disk name in the CSI volume context for determinism; the
  root disk (identified by `bootOrder`) is never touched. Support confirms
  the `scsi{N}` ↔ slot correspondence matches the documented controller
  layout (scsi0 root, scsi1+ extras); size is a sanity check only — two
  equal volumes are otherwise indistinguishable.
- **Server capability pre-check:** read action gates from
  `GET /api/v2/vps/{id}/details` before attach (pay-as-you-go requirement
  surfaces there).
- **Node-plugin wait sized for the restart case:** hotplug delay is
  intermittent (documented remedy is a VPS restart); wait/retry with a long
  timeout rather than failing fast.
- **Create retries assume no server-side duplicate-name guard** (support:
  design as if none; panel treats name as an optional label): create, then
  list and match on the PVC-derived name; if multiple matches, resolve by
  recorded size — a duplicate is a bookkeeping problem, not data loss.
  Never blindly delete extras.
- **Create-then-detach fallback (if create requires a server):** volumes
  created with a server come up attached; detach-with-keep returns them to
  `available` — a supported route, at the cost of an extra attach/detach
  and a brief window on the wrong server. If needed, pick the provisioning
  host deliberately rather than per-node creation.
- **Volume state polling:** `GET /api/v2/volumes/{id}` exposes `status`
  (observed: `attached`) and `attachedVpsId` — the driver's source of truth
  for create/attach progress instead of trusting action responses.
- **Detach keeps the volume (platform default):** controller-unpublish
  checks the volume's `canDetach` gate, calls the volume's detach action
  (no keep parameter expected), and requires the volume to read back as
  `available` before reporting success. Never call
  `DELETE /api/v2/vps/{id}/disks/{diskName}` — the destructive sibling of
  detach.
- **Optional pre-detach safety check:** consult
  `GET /api/v2/vps/{id}/storage` (`filesystems`, guest-agent derived) before
  detaching; if the volume's device still shows as mounted, fail/retry
  rather than yanking the disk. CSI ordering remains the primary guarantee.
  Per support: the agent is supported and documented, but its freshness is
  undocumented — the check may block a detach, never permit one
  (`guestAgentAvailable: false` is normal on custom ISO installs).
- **Detach safety:** the platform performs no guest-side checks, so the
  driver must guarantee unmount-before-detach ordering (standard CSI flow).

Still open:

- **Device identification in the guest:** resolved by direct observation —
  `GET /api/v2/vps/{id}/disks` reports `guestDevice` per disk named
  `scsi{N}`, and the volume object exposes `attachedVpsId` + `status` (see
  the two observation sections above). Remaining confirmation: that disk
  name `scsi{N}` always equals slot N, and whether any field links
  `vpsdisk_…` to `vol_…` (none observed); otherwise track the slot chosen
  at attach.
- **Provisioning vs. scheduling:** the platform supports unattached
  (`Unassigned`) volumes, but whether `POST /api/v2/volumes` accepts an
  omitted server is unconfirmed (top of staff list) — decides
  `volumeBindingMode` (fallbacks: `WaitForFirstConsumer` or
  create-then-detach).
- Whether to support `LIST_VOLUMES`/`GET_CAPACITY` (useful for quota
  reporting and debugging).

[iscsi]: https://github.com/kubernetes-csi/csi-driver-iscsi
