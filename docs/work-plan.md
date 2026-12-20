# Implementation Work Plan (DRAFT)

> **Status:** Phases 0–5 complete (research, scaffolding, API client,
> Identity+Controller services, Node service, deployment manifests + guide);
> Phase 6 (integration/e2e on a real cluster) next. Companion to
> [purpose-and-scope.md](purpose-and-scope.md) and
> [design-notes.md](design-notes.md). Task ordering reflects dependencies;
> each phase lists its deliverable and acceptance criteria, and completed
> phases carry a dated status block so progress can be checked off.

## Guiding principles

- **Investigate before building.** The HostUp volume API is only partially
  understood (endpoint pages are not machine-readable; details like attach
  semantics and device naming are unknown). Phase 0 resolves the unknowns so
  later phases don't build on guesses.
- **Follow upstream conventions.** Mirror the structure and sidecar usage of
  [kubernetes-csi/csi-driver-iscsi][iscsi] wherever possible; don't invent
  project-specific patterns without reason.
- **Test each layer as it lands.** Unit tests against a fake HostUp API from
  Phase 2 onward; no "test phase" at the end.
- **Small, committed increments.** Each task below is sized to be one or a
  few commits with a passing build and tests.

## Proposed package layout (target state)

```
cmd/csi-hostupplugin/     # main entry point: flags, wiring, signal handling
pkg/hostup/api/           # typed HostUp API client (volumes, jobs, errors)
pkg/driver/               # CSI gRPC services: identity, controller, node
pkg/driver/mounter/       # filesystem/mount helpers (thin wrap of k8s mount-utils)
deploy/                   # Kubernetes manifests
test/                     # unit (inline), integration, e2e
hack/                     # build/dev scripts
```

---

## Phase 0 — Research and prerequisites

Goal: eliminate the open questions from [purpose-and-scope.md](purpose-and-scope.md)
before writing driver code. Mostly reading and manual API experiments; no
production code.

| # | Task | Notes |
|---|------|-------|
| 0.1 | Study HostUp volume API details | Volume creation parameters (size granularity, region/zone, labels), attach request shape (how the target VPS is specified), idempotency/uniqueness behavior, error codes |
| 0.2 | Answer: node → VPS mapping | How can the driver discover which HostUp VPS a Kubernetes node is? Candidates: node `spec.providerID`, VPS metadata/hostname, node labels, explicit configuration. Decide and record |
| 0.3 | Answer: device discovery | After attach, what appears on the node (device path, stable symlink by serial?) and how long it takes |
| 0.4 | Confirm expansion/snapshot status | Re-check the API for expand/resize endpoints; confirm snapshots are out of scope for v0 |
| 0.5 | Decide driver name and API surface | Confirm `csi.hostup.se`; list `StorageClass` parameters to expose |
| 0.6 | Test environment | Obtain API key with minimal scope; identify a VPS/cluster for e2e later; ask HostUp support about a sandbox if needed |

**Deliverable:** updated `purpose-and-scope.md` / `design-notes.md` with
answers, plus a short decision record for 0.2 and 0.3.
**Acceptance:** every open question in purpose-and-scope.md is answered or
explicitly deferred with rationale.

> **Status (2026-12-18):** First HostUp support Q&A round completed; answers
> recorded in purpose-and-scope.md. Answered: 0.2 (no metadata service; inject
> the VPS ID into node plugin config), 0.4 (no volume expansion/snapshots —
> confirmed), 0.6 (no sandbox; test on a real account; volumes attach only to
> pay-as-you-go VPSes). 0.3 answered empirically by a manual
> attachment test (immediate hotplug, dedicated virtio-scsi controller per
> volume, slot-derived QEMU serial `drive-scsi{N}`, exact size match;
> API disk-name mapping pending). Pending: 0.1 field-level schemas and
> error-code list (HostUp staff to send), 0.5 driver name. Follow-up
> questions submitted to HostUp.
>
> Second support round (same day) confirmed the unattached-volume state
> (`Unassigned`), caller-side slot selection, the `diskName` correlation
> path, no volume update operation, and allowance-based limits. Remaining
> pending: staff schemas/status enums/error codes/serial confirmation;
> round-3 follow-ups submitted.
>
> The `GET /vps/{id}/disks` response was then observed directly: it reports
> `guestDevice` per disk (named `scsi{N}`) and `capacity.totalGb`, settling
> device correlation and size units. The `/storage` endpoint (guest-agent
> filesystem view, `guestAgentAvailable`) was also observed, enabling an
> optional pre-detach safety check. The volume object was also observed
> (`attachedVpsId`, `status: attached`, `name`/`displayId`, action gates),
> closing the volume ↔ VPS linkage question. Remaining round-3 items:
> name granularity/uniqueness, detach default, step granularity,
> disk-name ↔ slot confirmation.
>
> A manual disk resize (round-3 empirical check) showed expansion IS
> available: `POST /vps/{id}/actions/resize-disk` grew an attached volume
> disk from 10 to 11 GiB. Expansion moved from non-goal to open scope
> decision (candidate task 3.7); snapshots remain out of scope.
>
> **Scope decision (2026-12-18): expansion is a fast follow-up after
> v0.1, not part of the first release.** `ControllerExpandVolume` /
> `NodeExpandVolume` + `external-resizer` (task 3.7) are deferred; v0.1
> ships provisioning/attach/stage only. The resize-disk endpoint stays
> documented so the follow-up can pick it up without re-research.
>
> A second volume sample confirmed the `available` status (post-detach
> state), size tracking after resize, and state-dependent action gates.
>
> Support chat confirmed volume IDs can be REUSED (a deleted volume's ID
> reappeared on a new volume); identity-token mitigations added as tasks
> 3.8/3.9; staff verifying the mechanism against their records.
>
> Round-3 answers recorded: whole-GB granularity confirmed (odd-size test);
> custom names customer-settable; detach keeps the volume by default (and
> the disk-delete endpoint is off-limits); incremental = delta; guest agent
> usable as a blocking signal only; createdAt unreliable. Size units
> resolved: `sizeGb` counts binary GiB (13 GB volume showed exactly
> 27,262,976 sectors; support's decimal claim retracted).
>
> Follow-up round answered: design for no server-side duplicate-name
> guard (resolve matches by recorded size); rate limits are per key
> (separate controller/node keys), 429 shape undocumented;
> create-then-detach fallback viable if create needs a server (pick the
> provisioning host deliberately).
>
> **Round 4 (2026-12-19): HostUp published the OpenAPI spec**
> (`docs/openapi.json`) **and fixed the ID-reuse bugs.** This closes the
> remaining 0.1 items (field-level schemas, status enums, error codes,
> 429 shape) and 0.5's parameter list. Key corrections implemented in
> `pkg/hostup/api` + `pkg/driver`: create requires `targetVpsId` and is
> synchronous (201, already attached — the poll-for-`available` assumption
> was wrong); attach uses `diskSlot` (`scsi1`–`scsi6`, not `diskName`);
> attach/detach are 202+job; `volume_already_attached`/`volume_not_attached`
> are 400s; jobs live at `/api/jobs/{id}` outside `/api/v2`. Support
> recommends `WaitForFirstConsumer` — Phase 5's StorageClass and CSIDriver
> object must use it with the `kubernetes.io/hostname` topology key.
> Names can repeat (name-matching idempotency is best-effort only).
> `409 disk_slot_occupied` (support-reported) is absent from the spec.
> The reused legacy volume got a fresh ID; the old one returns 404.
> No sponsorship credits — e2e stays on the personal account.

## Phase 1 — Project scaffolding

Goal: buildable, testable Go project with CI.

| # | Task | Notes |
|---|------|-------|
| 1.1 | Initialize Go module | `go.mod` with module path `github.com/snugmo/csi-driver-hostup`; pin current stable Go |
| 1.2 | Add `Makefile` | `build`, `test`, `lint`, `image` targets (stubs acceptable initially) |
| 1.3 | Add CI workflow | GitHub Actions: build + test on push/PR; lint job |
| 1.4 | Minimal `main.go` | Wires flags (endpoint, node name, CSI socket) and exits; no services yet |
| 1.5 | License headers / CONTRIBUTING | Boilerplate + contribution notes |

**Deliverable:** `make build` produces a binary; CI green.
**Acceptance:** binary runs locally and fails fast with a clear message about
missing configuration.

> **Status (2026-12-18): complete.** go.mod (Go 1.27, stdlib-only), entry
> point with flag validation + unit tests, Makefile (build/test/lint/fmt/
> image stub), GitHub Actions CI (gofmt + vet + build + test),
> CONTRIBUTING.md. Acceptance verified locally: binary exits 2 with clear
> messages on missing configuration. CI greenness pending first push.
> (The CI workflow was later replaced by `.github/workflows/ci.yaml` —
> see docs/ci.md.)

## Phase 2 — HostUp API client (`pkg/hostup/api`)

Goal: dependable client for the volume endpoints; everything else depends on it.

| # | Task | Notes |
|---|------|-------|
| 2.1 | Core client | Auth (Bearer token), base URL, JSON handling |
| 2.2 | Volume operations | `List`, `Get`, `Create`, `Delete`, `Attach`, `Detach` per `llms.txt` endpoint table |
| 2.3 | Job polling | Shared helper: `GET /api/jobs/{id}` until completed/failed, with timeout + backoff |
| 2.4 | Error handling | Parse RFC 7807 Problem Details; typed errors (NotFound, Conflict, RateLimit, JobFailed) with stable codes |
| 2.5 | Rate-limit awareness | Respect 429/retry hints; budget-aware polling (300 req/5 min) |
| 2.6 | Unit tests | `httptest`-based fake server covering success, 404, 409, 429, job failure paths |

> **Reuse note (2026-12-18):** `/projects/libdns-hostup` (MIT, same author)
> already contains a tested HostUp v2 client core: RFC 7807
> `ProblemDetails` parsing, retry loop with 429/`Retry-After` handling and
> request-body reconstruction, cursor pagination (`hasMore`/`nextCursor`,
> same envelope as the volume list), and a read cache. Adapt those patterns
> (keeping MIT attribution) instead of reinventing; upgrade the linear
> backoff to exponential + jitter per support advice. Job polling and all
> volume endpoints are new (libdns does neither). Keep `pkg/hostup/api`
> DNS-agnostic so it can later be extracted as a shared `hostup-api` module
> for libdns-hostup and cert-manager-webhook-hostup (open item).

> **Status (2026-12-18): complete.** `pkg/hostup/api` lands tasks 2.1–2.6:
> a DNS-agnostic core client (Bearer auth, JSON, `WithBaseURL`/`WithHTTPClient`/
> `WithRetry` options for tests), RFC 7807 `ProblemDetails` parsing with
> `IsNotFound`/`IsConflict`/`IsRateLimited` helpers, volume CRUD +
> attach/detach (cursor pagination with a repeated-cursor loop guard), the
> `/vps/{id}/disks` reader, and job/volume-status pollers (`WaitForJob`,
> `WaitForVolumeStatus`). Retry uses exponential backoff with jitter and
> honours `Retry-After`; only idempotent methods are retried on 5xx; request
> bodies are reconstructed via `GetBody`. Unit tests use `httptest` and cover
> auth headers, 5xx/429 retry paths, body reconstruction, context cancellation,
> error classification, pagination, and every volume/disk endpoint against
> observed payloads. `gofmt`/`go vet`/`go test`/`-race` all green. Remaining
> Phase 0.4 open item: create/attach response schema still unconfirmed by
> staff (assumed direct volume object), so `CreateVolume` decoding may need a
> revisit once the schema arrives.

**Deliverable:** tested client package, no CSI dependencies.
**Acceptance:** 100% of volume endpoints exercised in tests; error mapping
documented in package doc.

## Phase 3 — Identity and Controller services (`pkg/driver`)

Goal: dynamic provisioning + attachment working against the fake API.

| # | Task | Notes |
|---|------|-------|
| 3.1 | Identity service | `PluginInfo`, `GetPluginCapabilities`, `Probe` |
| 3.2 | gRPC server wiring | Unix socket, health/liveness port, logging; `cmd` entry point completed |
| 3.3 | `CreateVolume` / `DeleteVolume` | Map parameters → API call; volume handle = HostUp volume ID; idempotent delete |
| 3.4 | `ValidateVolumeCapabilities` | Advertise/verify RWO + filesystem only |
| 3.5 | `ControllerPublish/UnpublishVolume` | Attach to the node's VPS (using Phase 0.2 mapping); job polling; idempotent unpublish |
| 3.6 | Unit tests | Table-driven tests per RPC incl. retry/idempotency cases |
| 3.7 | (Deferred) Expansion support | `ControllerExpandVolume` + `external-resizer` — **decided 2026-12-18: fast follow-up after v0.1, not in the first release.** resize-disk endpoint confirmed working; see Phase 0 status |
| 3.8 | Volume identity token + verify-before-write | `volumeHandle` = id + PVC-derived name token; compare id/name/sizeGb before every mutation; fail-safe delete (mismatch → success + log/Event, never act) — required because IDs can be reused |
| 3.9 | (Candidate) Reconciler | List volumes, match on token, compare with held PVs; detect reused-ID orphans — **offline half shipped 2026-12-20** as `cmd/csi-hostup-reconcile` (duplicate names, stuck states, gate sanity; exit 1 on anomalies). The cluster cross-check half needs client-go — deliberately not a v0.1 dependency, stays open |

> **Status (2026-12-18): core complete (3.1–3.6, 3.8).** `pkg/driver`
> implements the Identity service (`GetPluginInfo`/`GetPluginCapabilities`/
> `Probe`) and the Controller service (`ControllerGetCapabilities`,
> `CreateVolume`, `DeleteVolume`, `ValidateVolumeCapabilities`,
> `ControllerPublish/UnpublishVolume`), plus `cmd` wiring and a gRPC server
> (unix socket, health service, graceful shutdown). First external deps land
> here: `container-storage-interface/spec` v1.14.0, `google.golang.org/grpc`,
> `google.golang.org/protobuf`. Expansion (3.7) is deferred (not advertised).
> The identity token + verify-before-write (3.8) is implemented: the CSI
> `volumeHandle` carries `hostupID|token`, the token is embedded in the HostUp
> volume name, every mutation re-reads and re-checks the token, and delete/
> unpublish are fail-safe (mismatch → logged, never acted on, success returned
> to avoid retry storms). `CreateVolume` is idempotent via list-and-match on
> the token (resolving duplicate names by size) and rounds/parses capacity in
> whole binary GiB (10–1000). Node→VPS resolution uses an injected
> `--node-vps node=vpsId` map with a `--vps-id` fallback. Tests use an
> in-memory fake of the volume/disk endpoints; `gofmt`/`vet`/`test`/`-race`/
> `make lint` green (driver coverage ~79%). Open: 3.9 reconciler (candidate,
> not started); Node service is Phase 4.
>
> **Conformance update (2026-12-19):** after the OpenAPI spec landed,
> 3.3/3.5 were revised — `CreateVolume` resolves the target VPS from the
> request topology (`--vps-id` fallback) and relies on the synchronous
> 201-already-attached response; publish/unpublish handle the 202 job
> envelopes and the documented 400/409 codes; slots are bounded to
> scsi1–scsi6; delete-while-attached returns retryable `Aborted`. The fake
> API used by tests now mirrors real semantics. See the Phase 0 round-4
> status block.

**Deliverable:** controller-side CSI surface functional against fake API.
**Acceptance:** a scripted CSI client can create → attach → detach → delete a
volume against the fake server, including failure injection.

## Phase 4 — Node service

Goal: volumes become usable mount points on nodes. Depends on Phase 0.3.

| # | Task | Notes |
|---|------|-------|
| 4.1 | `NodeGetInfo` / `NodeGetCapabilities` | Node ID from Phase 0.2 mapping |
| 4.2 | `NodeStageVolume` | Wait for device, `mkfs` if empty (ext4 first; xfs optional), mount at staging path |
| 4.3 | `NodePublishVolume` | Bind mount to pod volume path; `NodeUnpublish/Unstage` symmetric |
| 4.4 | Mount helpers | Thin wrapper around `k8s.io/mount-utils` for testability |
| 4.5 | Unit tests | With a mocked device/mounter layer |

> **Status (2026-12-19): complete (4.1–4.5).** `pkg/driver/node.go`
> implements `NodeGetInfo` (node ID = `--node-name`), `NodeGetCapabilities`
> (STAGE_UNSTAGE only; expansion deliberately not advertised), and
> `NodeStage/Publish/Unpublish/UnstageVolume` (all idempotent). Device
> discovery follows the 2026-12-18 guest observations: correlate the HostUp
> disks list (slot name `scsi{N}`, root/CD-ROM excluded, cross-checked by
> `sizeGb` from the volume context) with the stable udev symlink
> `/dev/disk/by-id/scsi-0QEMU_QEMU_HARDDISK_drive-scsi{N}`, then wait for it
> to appear (generous `--device-wait` timeout sized for the VPS-restart
> hotplug case). `NodeExpandVolume` is intentionally unimplemented (deferred).
>
> **Deviation from 4.4:** instead of wrapping `k8s.io/mount-utils` (a heavy
> k8s dependency), a small purpose-built `pkg/driver/mounter` shells out to
> blkid/mkfs.*/mount/umount with injectable command runners and a
> `/proc/mounts` parser, keeping the dependency footprint minimal and the
> logic unit-testable without root. Filesystem support: ext4 + xfs (mkfs if
> bare, never destroys existing data). Tests use a fake API + fake
> filesystem + fake device presence; driver coverage ~81%, mounter ~74%.
> `gofmt`/`vet`/`test`/`-race`/`make lint` green. Open: real-device e2e is
> Phase 6; the node plugin container image must ship blkid/mkfs/mount
> (Phase 5).

**Deliverable:** node-side CSI surface functional.
**Acceptance:** simulated stage/publish/unstage cycle passes with fake device.

## Phase 5 — Deployment manifests (`deploy/`)

Goal: installable on a real cluster.

| # | Task | Notes |
|---|------|-------|
| 5.1 | RBAC | ServiceAccounts, Roles/ClusterRoles/Bindings (secrets, events, volumeattachments, nodes) |
| 5.2 | `CSIDriver` object | `attachRequired: true`, driver name from Phase 0.5. The `kubernetes.io/hostname` topology is NOT declared here (the CSIDriver spec has no topology field) — the driver reports it via `NodeGetInfo.AccessibleTopology` |
| 5.3 | Node DaemonSet | Node plugin + `node-driver-registrar` + `livenessprobe` |
| 5.4 | Controller StatefulSet | Controller + `external-provisioner` + `external-attacher` + `livenessprobe` |
| 5.5 | API key Secret + example StorageClass | Documented secret shape; **separate keys for controller and node plugins** (rate limit is per key); StorageClass with the parameters from Phase 0.5 and `volumeBindingMode: WaitForFirstConsumer` (support recommendation 2026-12-19) |
| 5.6 | Deployment guide | `docs/deployment.md` with prerequisites (API key scope, cluster requirements) |

**Deliverable:** `kubectl apply -f deploy/` brings the driver up.
**Acceptance:** driver registers (`CSIDriver` + node plugins visible), no
crashloops in a test cluster.

> **Status (2026-12-19): manifests + guide complete (5.1–5.6); real-cluster
> acceptance is Phase 6.** `deploy/` holds rbac.yaml (provisioner + attacher
> ClusterRoles; node SA needs no API access), csidriver.yaml
> (`attachRequired: true`), controller.yaml (single-replica StatefulSet +
> csi-provisioner v6.4.1 / csi-attacher v4.13.1 / livenessprobe v2.20.1,
> versions bumped 2026-12-20 to the latest released majors), node.yaml
> (DaemonSet + node-driver-registrar v2.18.1, privileged, Bidirectional
> mount propagation), storageclass.yaml
> (WFFC — required, not just recommended, because create attaches
> immediately) and secret/configmap examples (separate controller/node
> keys; node→VPS mapping). `docs/deployment.md` covers build → install →
> verify → troubleshoot. Two code prerequisites landed first: `NodeGetInfo`
> now reports the `kubernetes.io/hostname` topology (this — not the
> CSIDriver object — is how WFFC learns the node), and the node plugin
> resolves its VPS from the mapping. `Containerfile` + `make image` build
> the runtime image (alpine + util-linux/e2fsprogs/xfsprogs for the
> mounter's blkid/mkfs/mount calls); the static CGO-off build is verified,
> the image build itself needs a container daemon (Phase 6 environment).
> Open: real-cluster install + PVC lifecycle test (Phase 6).

## Phase 6 — Integration and e2e testing

| # | Task | Notes |
|---|------|-------|
| 6.1 | Integration suite | Controller + node services against the fake API in one process |
| 6.2 | e2e on real cluster | PVC lifecycle: create → schedule pod → write/read → delete pod → reschedule → delete PVC; verify volume gone in HostUp |
| 6.3 | Failure-path tests | Node restart mid-mount, driver restart mid-attach, duplicate PVCs, rate-limit bursts |
| 6.4 | Adopt upstream e2e tooling | Evaluate running the Kubernetes storage e2e suite / `csi-test` against the driver |

> **Status (2026-12-20): 6.1 complete.** `pkg/driver/integration_test.go`
> serves the driver over a real gRPC unix socket and drives the full PVC
> lifecycle through generated CSI clients: identity + health, create with
> WFFC topology, idempotent publish, stage/publish/unpublish/unstage,
> controller-unpublish (detach job → `available`), re-publish (real attach
> path: slot pick + job wait + disk bookkeeping), and delete (attached →
> `Aborted` → unpublish → deleted), plus socket cleanup on shutdown.
> The fake create now reports the attached disk's capacity so stage's
> size-matching works against created volumes. `-race` green; driver
> coverage ~80%. 6.2–6.4 need a real cluster (user provisioning one;
> **Kubernetes ≥ 1.34** required by the sidecar pins — policy documented
> in docs/deployment.md).

**Deliverable:** repeatable e2e script under `hack/` or CI against the test
environment from Phase 0.6.
**Acceptance:** full PVC lifecycle passes on a real HostUp cluster.

## Phase 7 — Polish and v0.1.0

| # | Task | Notes |
|---|------|-------|
| 7.1 | User documentation | Features, configuration, StorageClass reference, troubleshooting |
| 7.2 | Container image build + release flow | Multi-arch image, tagged releases (semver) |
| 7.3 | Code review pass | godoc, error messages, log hygiene (no API key leakage) |
| 7.4 | Tag v0.1.0 | After e2e green |

## Cross-cutting concerns

- **Secrets:** API key only via Kubernetes `Secret`; never in logs, error
  messages, or CSI volume context.
- **Idempotency:** every mutating RPC must be safe to retry (CSI requirement);
  tests in Phases 3–4 must cover it explicitly.
- **ID reuse:** HostUp volume IDs can be recycled; identity = ID + name
  token, verified on every operation (task 3.8). Mismatched records are
  never mutated or deleted.
- **Destructive endpoint:** never call
  `DELETE /api/v2/vps/{id}/disks/{diskName}`; detach only via the volume's
  detach action (keep-as-volume is the platform default).
- **Rate limits:** poll budgets and backoff designed in Phase 2, verified in
  Phase 6.3 — not bolted on later.
- **Observability:** structured logging from Phase 1; consider metrics
  (request counts, job durations) in Phase 7 if useful.

## Risks and mitigations

| Risk | Mitigation |
|---|---|
| HostUp API behavior differs from docs (attach timing, device naming) | Phase 0 experiments before committing to design |
| API key scope insufficient for volume ops | Raise with HostUp support early (Phase 0.6) |
| No suitable test environment | Ask HostUp about sandbox; otherwise scope e2e to a dedicated test VPS |
| Rate limits make e2e flaky | Client-level budgeting (Phase 2.5) + retry tests (Phase 6.3) |
| Upstream CSI conventions shift | Pin sidecar/spec versions; track kubernetes-csi releases |

## Milestone summary

1. **M0** — Questions answered (Phase 0)
2. **M1** — Buildable project + CI (Phase 1)
3. **M2** — API client done (Phase 2)
4. **M3** — Controller works against fake API (Phase 3)
5. **M4** — Node works (Phase 4)
6. **M5** — Deployable on a cluster (Phase 5)
7. **M6** — e2e green on real HostUp cluster (Phase 6)
8. **M7** — v0.1.0 released (Phase 7)

Phases 0–2 are strictly sequential; Phases 3 and 4 can overlap once Phase 2
and the Phase 0 answers are in place.

[iscsi]: https://github.com/kubernetes-csi/csi-driver-iscsi
