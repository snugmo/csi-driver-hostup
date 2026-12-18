# Contributing to csi-driver-hostup

Thanks for your interest! This project is in its early stages; see
[docs/work-plan.md](docs/work-plan.md) for what is planned and in which order.

## Prerequisites

- Go 1.27+ (the module pins `go 1.27`)
- GNU Make

## Build, test, lint

```sh
make build   # produces bin/csi-hostupplugin
make test    # go test ./...
make lint    # gofmt check + go vet (does not modify files)
make fmt     # rewrites files with gofmt -s
```

CI (`.github/workflows/ci.yml`) runs the gofmt check, `go vet`, build, and
tests on every push and pull request.

## Layout

See the repository layout in [README.md](README.md). The current state and
planned structure are documented in
[docs/design-notes.md](docs/design-notes.md); **read the draft docs before
contributing** — they record API behaviors discovered empirically (including
the volume-ID reuse threat model) that the code must respect.

## Conventions

- Source files carry an `// SPDX-License-Identifier: Apache-2.0` header.
- Keep dependencies minimal and upstream-aligned; follow the conventions of
  the [kubernetes-csi](https://github.com/kubernetes-csi) drivers where
  applicable.
- Never call `DELETE /api/v2/vps/{id}/disks/{diskName}` — it is the
  destructive sibling of volume detach (see design notes).
- Treat HostUp volume IDs as untrustworthy (they can be reused): verify
  volume attributes before any mutating call.

## Commit messages

Use the imperative mood, a short subject line, and a body explaining why.
AI-assisted commits carry an `Assisted-by:` trailer.