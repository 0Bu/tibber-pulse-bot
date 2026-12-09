---
name: release
description: Ship a new tibber-pulse-bot release. Releases are automatic — release.yml patch-bumps and tags on every code merge to main. Use this to drive and verify that pipeline, or to cut a manual minor/major tag when a patch bump isn't enough.
disable-model-invocation: true
---

# release

Releases are **automated** — for the normal case you do not tag by hand (see
[AGENTS.md](../../../AGENTS.md) › "Build, Versioning & Deployment" and
[.github/workflows/release.yml](../../../.github/workflows/release.yml)).

## The automated flow (normal patch release)

1. `test.yml` runs the Go, policy, Compose and Helm checks on every push to
   `main`. Its release job calls `release.yml` only after both test jobs pass
   for that exact push SHA and the full push changes an image input: a non-test
   Go file outside `cmd/sml-inspect/`, `go.mod`, `go.sum`, `Dockerfile` or
   `.dockerignore`. Documentation and chart-pin updates still run the checks.
   Each main push gets its own test run. Successful image-changing pushes
   queue for tag creation. If a newer commit is released first, it includes
   the earlier changes.
2. `release.yml` reads the latest `vX.Y.Z` tag, bumps the **patch**
   (`X.Y.(Z+1)`, or `v0.1.0` if no tag exists yet), and pushes that tag as
   `github-actions[bot]`. A retry reuses the release tag already pointing at that
   commit and checks its remote target before dispatching the image build.
   An untagged commit already included in a newer release is skipped. A commit
   on a history that diverges from the latest release stops the workflow.
3. It dispatches `docker.yml` at that tag. The build verifies the expected commit, runs govulncheck, builds
   `linux/amd64,linux/arm64`, and pushes **exactly one** image tag `:X.Y.Z` to
   GHCR — no `:latest`, no floating `:X` / `:X.Y`, no `:main`, no bare `:<sha>`.
   On retry, if that image already exists and both platform revisions match the
   release commit, the workflow reuses it and continues to the Renovate dispatch.
   A historical tag runs the Docker workflow stored at that revision.
4. `docker.yml` then dispatches `renovate.yaml`, which opens a PR bumping the
   chart (`values.yaml` tag + `Chart.yaml`), `docker-compose.yml`, and the
   pinned digest in the docs to the new `X.Y.Z@sha256:<digest>`. Those bumps are
   path-filtered out of the release trigger, so they never start another build.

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
