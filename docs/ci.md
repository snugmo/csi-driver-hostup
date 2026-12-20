# CI and release rationale

Companion to `.github/workflows/` (pattern shared with the sibling repos
`caddy-dns-hostup` and `snugmo/flue`; their `docs/ci.md` carries the
long-form reasoning this doc summarizes).

## Workflows

| File | Trigger | Purpose |
|---|---|---|
| `ci.yaml` | push to `main`, PRs | Standing gate: tests, lint (gofmt/golangci-lint/vet/actionlint), advisory govulncheck, and a no-push image smoke-build that verifies the version stamp |
| `build-image.yml` | tags `v*` | Multi-arch (amd64/arm64) build of `Containerfile`, push to `ghcr.io/<repo>`, Sigstore keyless sign + verify, SLSA provenance attestation, SBOM attestation |
| `release.yaml` | tags `v*` | GitHub Release with the image reference and the annotated tag message |

`build-image.yml` pushes two tags per build: the version tag
(`github.ref_name`) plus rolling tags. `:latest` tracks the latest
**stable** release only (tags matching `vX.Y.Z`); prerelease tags
never touch it. `:next` tracks the newest build of **any kind** — a
stable release moves it when the current `:next` is an older
prerelease (or older stable), and prereleases move it when they are
newer. Both rolling pointers are **monotonic**: the step reads the
version out of the images the pointers currently carry
(`docker run --version`, compared with `dpkg --compare-versions`
using the `~` prerelease convention) and skips a pointer — with a
`::warning::` — when the new build would move it backwards (e.g. a
patch cut from an older branch after a newer release). (The sibling
repos tag every `v*` build `:latest`; this repo deviates
deliberately.)

## Pinning

- **Runner:** `ubuntu-26.04`, pinned (not `ubuntu-latest`) so the
  OS/kernel/toolchain under the build is not a moving target. The label
  is declared in `.github/actionlint.yaml` (the actionlint release in
  use predates it).
- **Actions:** every third-party action is pinned to a commit SHA with
  the tag kept in a trailing comment. The build workflow signs and
  attests, so a mutable tag on a third-party repo is a supply-chain
  hole. Re-pinning is a deliberate, reviewed change.
- **Go:** `go-version-file: go.mod`; the image's builder tag comes from
  the same `go` directive via a `GO_VERSION` build-arg.
- **Base images:** `golang:<version>` and `alpine:3.21` are still
  mutable tags. **Digest pinning is deferred** (the sibling repos pin
  their runtime base by digest); do it when the image is first pushed.

## Credentials and permissions

Top-level `permissions: {}`; each job declares the minimum it needs.
The image job gets `packages: write` (GHCR push), `id-token: write`
(OIDC for Sigstore/attestations) and `attestations`/`artifact-metadata`
write (the attestation store). GHCR login uses the workflow's
`GITHUB_TOKEN` (`docker/login-action`), which also supplies cosign's
registry credentials. Checkouts use `persist-credentials: false`.

## Attestations and signing

- **Sign:** `cosign sign --yes --recursive` on the manifest-list digest
  (signs the list and each per-platform child manifest), keyless under
  the workflow's OIDC identity. **Verify** in the same run against
  `https://github.com/<repo>/.github/workflows/build-image.yml@<ref>`;
  a failed verify fails the release.
- **Provenance:** `actions/attest` (unified v4 action) bound to the
  pushed digest — backs a SLSA Build L2 claim; L3 (hardened runners)
  is the aim.
- **SBOM:** `build-push-action`'s `sbom: true` referrer plus an SPDX
  SBOM scanned from the *pushed image* (syft; Go's `.go.buildinfo`
  section carries the linked dependencies) attested against the same
  digest.

## Advisory gates

`govulncheck` runs advisory (`continue-on-error`) until the baseline is
clean, matching the sibling repos' practice; promote it to blocking
once a clean baseline is established.