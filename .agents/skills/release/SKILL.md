---
name: release
description: Ship a new tibber-pulse-bot release. A green main push with unpublished image inputs can create a patch release. Use this to verify that pipeline or to cut a manual minor or major tag.
disable-model-invocation: true
---

# release

Releases are **automated** — for the normal case you do not tag by hand (see
[AGENTS.md](../../../AGENTS.md) › "Build, Versioning & Deployment" and
[.github/workflows/release.yml](../../../.github/workflows/release.yml)).

## The automated flow (normal patch release)

1. `test.yml` runs the Go, policy, Compose and Helm checks on every push to
   `main`. Each push gets a separate run. After both test jobs pass for the
   exact push SHA, `release.yml` queues its tag decision and compares the SHA
   with the highest `vX.Y.Z` tag. The comparison covers non-test Go files
   outside `cmd/sml-inspect/`, `go.mod`, `go.sum`, `Dockerfile` and
   `.dockerignore`. If a push fails its tests, a later green test-only fix
   can release its pending image changes.
2. Changed image inputs get a **patch** tag (`X.Y.(Z+1)`, or `v0.1.0` for
   the first image). A later push with failing checks leaves the earlier green
   SHA eligible. If a later commit on the first-parent history of `main` restores
   all the released image inputs, the delayed run skips the reverted change
   even after another push changes the image again. Runs already included in a
   newer release and runs with unchanged inputs finish without a new tag. A history that diverges
   from the latest release stops the workflow. A retry reuses the release tag
   already pointing at that commit and checks its remote target before dispatch.
3. It dispatches `docker.yml` at that tag. The build verifies the expected commit, runs govulncheck, builds
   `linux/amd64,linux/arm64`, and pushes **exactly one** image tag `:X.Y.Z` to
   GHCR — no `:latest`, no floating `:X` / `:X.Y`, no `:main`, no bare `:<sha>`.
   On retry, if that image already exists and both platform revisions match the
   release commit, the workflow reuses it and continues to the Renovate dispatch.
   A historical tag runs the Docker workflow stored at that revision.
4. `docker.yml` then dispatches `renovate.yaml`, which opens a PR bumping the
   chart (`values.yaml` tag + `Chart.yaml`), `docker-compose.yml`, and the
   pinned digest in the docs to the new `X.Y.Z@sha256:<digest>`. Those pins
   leave the image inputs unchanged and do not produce another version.

**So to ship a patch release: merge the code PR to `main`** and let the pipeline
run. The Renovate bump PR merges itself once its tests are green (no merge
gates for Renovate version updates); verify that it landed.

## Verify a release

```bash
gh run list --workflow=test.yml --branch=main --event=push --limit 3  # includes the release job
gh run list --workflow=docker.yml  --limit 3
gh run watch                                  # follow the in-flight build
git fetch --tags origin && git tag --list 'v*' | sort -V | tail -3
```

Confirm the Renovate PR lands with the new version + digest. Renovate re-runs
when the checks on its branch finish and automerges it. If it does not land,
find out why: a red check means the update breaks something, so fix that in
its own PR or close the update, but never merge a red Renovate PR by hand.
Consumers pin the immutable digest `:X.Y.Z@sha256:<digest>`.

## Manual override — minor / major bump

`release.yml` only auto-bumps the **patch** number. To cut a minor or major
release, push the tag yourself from a clean, green `main` — `docker.yml` builds
any `v*.*.*` tag directly (and dispatches Renovate), while `release.yml` ignores
tag pushes, so there's no double-build:

```bash
git fetch --tags origin
git tag --list 'v*' | sort -V | tail -5        # current version
git status --porcelain                         # must be empty
VERSION=vX.Y.0                                 # the minor/major you want
git tag "$VERSION"
git push origin "$VERSION"
```

The next code merge then patch-bumps from your new baseline
(`vX.Y.0` → `vX.Y.1`). Don't also hand-run `docker.yml` — pushing the tag is
enough.
