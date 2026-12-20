# csi-driver-hostup

> **Status: pre-release.** The driver implements provisioning, attachment and
> node staging against the confirmed HostUp API (OpenAPI spec vendored at
> [docs/openapi.json](docs/openapi.json)); deployment manifests and a
> deployment guide are in place. Remaining for v0.1: real-cluster e2e
> testing. See [docs/purpose-and-scope.md](docs/purpose-and-scope.md),
> [docs/design-notes.md](docs/design-notes.md) and
> [docs/work-plan.md](docs/work-plan.md). Requires **Kubernetes ≥ 1.34**
> (see [docs/deployment.md](docs/deployment.md) for the support policy).

A [Container Storage Interface (CSI)](https://kubernetes-csi.github.io/docs/)
driver for [HostUp](https://cloud.hostup.se) block storage volumes, enabling
Kubernetes clusters running on HostUp VPS instances to consume HostUp volumes as
persistent volumes.

With this driver, Kubernetes users can create, attach, mount, and delete HostUp
volumes through standard Kubernetes primitives (`PersistentVolumeClaim`,
`StorageClass`) without writing any cloud-specific integration themselves.

## Features

- Dynamic provisioning of HostUp volumes (`CreateVolume` / `DeleteVolume`);
  creation targets the scheduled node's VPS and works with
  `volumeBindingMode: WaitForFirstConsumer`
- Volume attachment to nodes (`ControllerPublishVolume` /
  `ControllerUnpublishVolume`)
- Volume staging and publishing on nodes (`NodeStageVolume`,
  `NodePublishVolume`, and their `Unstage`/`Unpublish` counterparts);
  ext4/xfs filesystems, RWO only
- `csi-hostup-reconcile`: read-only auditor for duplicate names, stuck
  volume states and inconsistent action gates

Out of scope for the initial version (see the scope doc for rationale):
volume snapshots, cloning, raw block, RWX, and online expansion (deferred
fast follow-up after v0.1).

## Repository layout

```text
.
├── cmd/                  # Command-line entry points (driver binaries)
├── pkg/                  # Driver implementation packages
├── deploy/               # Kubernetes manifests (RBAC, CSIDriver, workloads)
├── docs/                 # Documentation (purpose, scope, design, deployment)
├── test/                 # Tests (unit and e2e)
├── hack/                 # Build and development scripts
└── Containerfile         # Runtime image (carries blkid/mkfs/mount for the node plugin)
```

The layout follows the conventions used by the official Kubernetes CSI drivers,
e.g. [kubernetes-csi/csi-driver-iscsi](https://github.com/kubernetes-csi/csi-driver-iscsi).

## Building

Requires Go 1.27+:

```sh
make build   # produces bin/csi-hostupplugin and bin/csi-hostup-reconcile
make test    # run tests
make lint    # gofmt check + go vet
make image   # build the container image (docker or podman)
```

Install on a cluster with `kubectl apply` following
[docs/deployment.md](docs/deployment.md); API keys come from Kubernetes
Secrets via the `HOSTUP_API_KEY` environment variable. See
[CONTRIBUTING.md](CONTRIBUTING.md) for development conventions.

## References

- [Kubernetes CSI documentation](https://kubernetes-csi.github.io/docs/)
- [CSI specification](https://github.com/containerstorageinterface/container-storage-interface/blob/master/spec/spec.md)
- [kubernetes-csi/csi-driver-iscsi](https://github.com/kubernetes-csi/csi-driver-iscsi) — reference implementation for a similar block-storage driver
- [HostUp API documentation](https://developer.hostup.se/llms.txt) — the HostUp REST API (base URL `https://cloud.hostup.se`)
- [HostUp OpenAPI specification](https://developer.hostup.se/openapi.json) — machine-readable schema, vendored at `docs/openapi.json`
- [libdns-hostup](https://github.com/libdns/hostup) — MIT-licensed HostUp DNS client whose API core (auth, retry, RFC 7807 parsing) the `pkg/hostup/api` client is adapted from

## License

Apache License 2.0 — see [LICENSE](LICENSE). Portions adapted from the MIT-licensed
libdns-hostup are attributed in [NOTICE](NOTICE).
