# Proposal

## Why

The repository is public: anyone can open a pull request whose workflows run on its CI, and the release workflow holds the only write and signing credentials. The workflows already deny permissions by default, pin every action by SHA and use no secrets, but nothing in CI stops a later change from undoing that. A pull request can also move a pin to a commit that exists only in a fork, behind a believable version comment. The release job installs tools resolved afresh on every run and restores the Actions cache. And a `v*` tag publishes whatever commit it points at, including one CI never checked. Hardening before the first release means no published version predates these guarantees.

## What Changes

- Audit every workflow and the Dependabot config with zizmor on each pull request. The audit runs online too, which catches impostor commits, version comments that don't match their SHA, and known-vulnerable actions. It is a new CI job that `CI OK` needs, with zizmor pinned in `mise.toml`.
- Install every tool CI gets through mise from a committed `mise.lock`, which records each tool's URL and checksum for linux-x64 and macos-arm64.
  - Every workflow that uses mise sets `MISE_LOCKED=1`, so a tool the lockfile doesn't cover fails to install instead of resolving afresh.
  - A new CI job rebuilds the lockfile from scratch and fails on any entry it doesn't derive itself, so a hand-edited URL or checksum can't slip through review.
  - The release job also re-checks provenance for every tool that publishes it.
  - Go stays at its locked patch until the lockfile is bumped, and the weekly scan fails when a newer patch is out.
- Turn off mise-action's cache in the release workflow. This is zizmor's one finding today (cache-poisoning).
- Run CI on every push to `main`, and cancel in-progress runs only for pull requests, so each commit on `main` carries its own `CI OK`.
- Guard the release: before goreleaser runs, the workflow fails unless the tag's commit is on `main` and `CI OK` succeeded on that commit.
- Set GoReleaser's `release.preflight.fail_on_error`, so a re-run for a tag whose release is already published stops before rebuilding or re-pushing the image.
- Add a security policy, `.github/SECURITY.md`, that sends reporters to GitHub's private vulnerability reporting and supports only the latest release.
- Add zizmor next to actionlint in the constitution's verification chain for touched workflows.
- Document the guard, immutable releases and the lockfile in `docs/releasing.md` and `docs/development.md`.

Out of scope: the GitHub repository settings, namely the rulesets, fork pull request approval, the allowed-actions list, SHA pinning enforcement, immutable releases, Dependabot alerts and security updates, and private vulnerability reporting. They live in GitHub, not in this repository. design.md records their current values, and codifying them is separate work outside this repository.

## Capabilities

### New Capabilities

- `contribution-safety`: what the repository's automation guarantees about changes from anyone. Pull request runs hold no write access and no secrets, workflows pass zizmor's audits, and actions are pinned to commits of their own repositories. Tools installed through mise come from a lockfile that CI checks against its sources, and the release workflow restores no cache. Carried today by the GitHub Actions workflows in `.github/workflows` and the tool pins in `mise.toml` and `mise.lock`.

### Modified Capabilities

- `release-distribution`: gains three requirements. Every commit on `main` is checked by CI, a release publishes only a commit on `main` whose `CI OK` passed, and a published release is never rebuilt or re-pushed. Its existing requirements are unchanged.

## Impact

- **Capability specs affected:** `contribution-safety` (new) and `release-distribution` (three requirements added). The repository's CI and release automation carry both, not the controller binary.
- **Units affected:**
  - Workflows: `.github/workflows/ci.yaml`, `release.yaml` and `vulncheck.yaml`.
  - Tool and release config: `.goreleaser.yaml`, `mise.toml`, `mise.lock` (new), `.gitattributes` and `.dockerignore`.
  - Docs: `.github/SECURITY.md` (new), `docs/releasing.md` and `docs/development.md`.
  - The constitution, `openspec/config.yaml`: one rule in its verification chain.
  - No Go code, chart, Dockerfile or `pr-title.yaml` changes.
- **Dependencies added:** zizmor, a tool pinned in `mise.toml`, not a Go module. design.md says why it beats hand-rolled checks.
- **External systems:**
  - GitHub's API, which zizmor's online audits read with the read-only workflow token and the release guard reads for check runs.
  - GitHub's API and go.dev, through which the lockfile check and the weekly Go patch step resolve tools.
  - GitHub attestations and Sigstore, which the release job's provenance re-check reads.
- **Rollout:** the controller's behaviour doesn't change, so the cluster rollout rule doesn't apply. The guard applies from the first release: the first `v*` tag must wait for `CI OK` on its `main` commit.
- **Replaced rather than updated in place:** nothing.
- **BREAKING:** none for operators. Four things change for maintainers:
  - A tag pushed before `CI OK` finishes on its commit fails the release before anything is published; re-run the workflow once CI is green.
  - A tool version change in `mise.toml` or `.go-version` must come with a refreshed `mise.lock`, or CI fails.
  - A new Go patch reaches CI and the release binaries only when `mise.lock` is bumped (`mise lock --bump go`). The weekly scan flags it.
  - A `v*` tag must point at a commit on `origin/main`, never at a pull request's checkout: the tagged commit's own `release.yaml` runs.
- **Divergence from the principles and conventions:** none. The constitution's verification chain gains zizmor next to actionlint, so later changes that touch a workflow run it too.
