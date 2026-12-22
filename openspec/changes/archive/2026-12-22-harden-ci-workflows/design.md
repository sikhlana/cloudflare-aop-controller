# Design

## Context

See proposal.md for why; the specs hold the requirements. No written exploration precedes this change. Every fact below was checked on 2026-12-22 against GitHub's API and against `origin/main` at c17489f, which is 7d23ae7 plus three Dependabot bumps: mise-action 5.6.1, login-action 4.8.0 and action-semantic-pull-request 6.1.4.

The workflows today:

- `ci.yaml` runs on `pull_request` and `merge_group`, with eight jobs and the `CI OK` aggregator. Its concurrency group is `ci-${{ github.event.pull_request.number || github.ref }}`, with `cancel-in-progress: true`.
- `release.yaml` runs on `v*` tags as one job. That job is granted `contents`, `packages`, `id-token` and `attestations` write, and runs mise-action with its default cache on.
- `vulncheck.yaml` runs weekly and on dispatch. `pr-title.yaml` checks titles.
- Every action is pinned by full SHA, and so is every action called inside one: trivy-action calls setup-trivy, `actions/cache` and `actions/checkout`, and attest-build-provenance calls `actions/attest`. No workflow references a secret, and no `run:` script contains `${{`.

Tools that don't come through mise, and how each is pinned:
- **trivy:** installed by the SHA-pinned trivy-action, which pins trivy at v0.70.0 by default and installs it through setup-trivy.
- **gitleaks:** runs from `ghcr.io/gitleaks/gitleaks:v8.30.1`, an exact image tag. Digests are against the repository's image rule.
- **mise:** mise-action checks the mise binary against its signed checksums.

What the tools report:

- zizmor 1.33.1, run offline, finds one problem: `cache-poisoning` (high severity, low confidence) at `release.yaml`'s mise-action, which caches by default.
- `mise lock --dry-run --platform linux-x64,macos-arm64` (mise 2026.12.15) resolves all 17 entries: Go 1.27.5 from `.go-version` and every tool in `mise.toml`.
  - Most come from the aqua backend with provenance verified at lock time. golangci-lint, goreleaser, cosign, actionlint and hadolint publish provenance; helm and setup-envtest don't, and nor does Go from the core backend.
  - modernize, a `go:` backend tool, gets an entry with only its version.
- GoReleaser 2.20.6 starts GitHub releases as drafts and publishes them last. `release.preflight.fail_on_error` (since 2.18, not Pro-only) stops the run before building when a preflight check fails. One such failure is a tag already published as an immutable release.

How mise's lockfile behaves ([mise docs](https://mise.jdx.dev/dev-tools/mise-lock.html)):

- `mise lock` keeps an existing entry's URL and checksum for an unchanged version. Re-deriving an entry needs it removed first.
- `mise lock --check` reports only whether the lockfile is complete and up to date with `mise.toml`. It doesn't check that entries are genuine.
- An entry with both a checksum and provenance lets `mise install` skip the provenance check unless `MISE_LOCKED_VERIFY_PROVENANCE=1`. Checksums are verified on every download.
- `mise install` keeps an existing lockfile up to date, adding the current platform's entries. A run confirmed this with a platform `lockfile_platforms` didn't list.
- mise-action 5.6.1 trusts the repository's config and adds `--locked` itself when it finds a `mise.lock`.

How the repository's position limits what CI can enforce:

- A personal account owns the repository. Rulesets' required workflows and the merge queue are available only to organisations.
- So a pull request edits the very workflow that produces its own `CI OK`. Against a hostile pull request the checks only advise; the gates are the maintainer approving its run and the maintainer merging it.
- The `merge_group` trigger in `ci.yaml` never fires.
- CI never runs on the squash commit that lands on `main`, and the ruleset doesn't require branches to be up to date.
- A `push: tags` workflow runs from the tagged commit, and the tag ruleset limits who can tag, not which commit.

GitHub settings live outside this repository. These were applied by hand with `gh api` on 2026-12-22, then read back:

| Setting | Before | After |
|---|---|---|
| Fork pull request workflow approval | first_time_contributors | all_external_contributors |
| Allowed actions | all | selected: GitHub-owned; docker/setup-buildx-action, docker/build-push-action, docker/login-action, jdx/mise-action, aquasecurity/trivy-action, aquasecurity/setup-trivy, amannn/action-semantic-pull-request; verified creators not allowed |
| Require actions pinned to a full SHA | false | true |
| Immutable releases | off | on |
| Dependabot alerts | off | on |
| Dependabot security updates | off | on |
| Private vulnerability reporting | off | on |

Unchanged and also read back:
- the `main` ruleset: squash-only pull requests, `CI OK` and `PR Title OK` required, no bypass;
- the `release tags` ruleset: `v*` tags can be created, moved or deleted only by admins;
- the default workflow token is read-only, and Actions can't approve pull requests;
- secret scanning with push protection is on.

Each setting reverts through the same endpoint, either with `DELETE` or by sending its old value.

## Goals / Non-Goals

**Goals:**
- Catch in CI what a reviewer misses in a diff: impostor pins, version comments that don't match their SHA, expression injection, dangerous triggers, credentials left on disk, cache poisoning, and a hand-edited lockfile entry.
- Make every tool the release job installs through mise come from the same URL and checksum on every run, recorded in the repository and checked against its sources.
- Make "release from `main` with CI green" something the release workflow enforces, not a line in `docs/releasing.md`.

**Non-Goals:**
- Stopping a hostile pull request that rewrites CI. A personal-account repository can't host a check the pull request can't edit, so the maintainer's run approval and merge stay the gate.
- Codifying the GitHub settings above; that work lives outside this repository.
- The options rejected in decision 8.

## Decisions

### 1. zizmor audits the workflows

zizmor audits workflows, composite actions and the Dependabot config. Its online audits check each pin against GitHub: whether the commit exists in the action's own repository (impostor-commit), whether the version comment matches (ref-version-mismatch), and known-vulnerable actions. Nothing simpler covers that:
- A hand-rolled grep can't tell an impostor commit from a real one.
- actionlint checks syntax and shell, not security.
- CodeQL's Actions queries need `security-events: write` to upload results and cover less of the pinning problem.
- poutine overlaps with zizmor but is less widely adopted.

zizmor is actively maintained and available in mise's registry through aqua, so it is pinned in `mise.toml` like every other tool.

The job:

```yaml
audit-workflows:
  name: Audit Workflows
  runs-on: ubuntu-latest
  timeout-minutes: 10
  permissions:
    contents: read
  steps:
    # checkout with persist-credentials: false
    # mise-action with install_args: zizmor
    - name: Run zizmor
      env:
        GH_TOKEN: ${{ github.token }}   # online audits; read-only on fork pull requests too
      run: zizmor --format=github .
```

`CI OK` needs this job. It runs with the default persona and no config file, and any finding fails it. If a suppression is ever needed, it goes in `.github/zizmor.yml` with a reason, as actionlint's ignores do. Like actionlint and hadolint, it is not a make target; `docs/development.md` lists it with them.

The constitution's verification chain changes from "actionlint and hadolint for touched workflows and Dockerfiles" to "actionlint, zizmor and hadolint for touched workflows and Dockerfiles". Later changes that touch a workflow then run zizmor before review, not only in CI.

### 2. A committed mise.lock, locked in CI

- **Platforms.** `mise.toml` gains `[settings] lockfile_platforms = ["linux-x64", "macos-arm64"]`, so a plain `mise lock` covers the CI runners and the maintainer's machine.
- **Lockfile.** `mise.lock` is committed. `.gitattributes` marks it `linguist-generated`, and `.dockerignore` excludes it next to `mise.toml`.
- **`MISE_LOCKED`.** `ci.yaml`, `release.yaml` and `vulncheck.yaml` set `MISE_LOCKED: "1"` in their workflow-level `env`. mise-action already adds `--locked` when it finds the lockfile. Setting it in the workflow states the guarantee where a reviewer reads it, independent of the action's detection, and also covers any later `mise` command a step runs.
- **Not locked locally.** Locked mode is not set in `mise.toml` (`locked = true`), so contributors on platforms the lockfile doesn't cover can still `mise install`. If `mise install` then adds their platform's entries, those changes aren't committed; the check in decision 3 rejects them anyway. `docs/development.md` says so.
- **modernize.** The lockfile records only modernize's version, and Go's checksum database verifies the module it builds. No CI `install_args` names it.
- **Tool bumps.** A tool version changes by editing `mise.toml`, running `mise lock` and committing both. Dependabot doesn't manage mise tools today, and this change keeps it that way.
- **Go patches** (a trade-off). Today every run gets the newest Go 1.27.x. With the lockfile, Go stays at its locked patch, so CI and the release binaries move only when someone runs `mise lock --bump go` and commits the lockfile. That's what makes the release toolchain reproducible, but a stdlib fix waits for a bump:
  - `vulncheck.yaml`'s weekly run gains a step that fails when `mise lock --bump --dry-run --json` reports any version change, so a new Go patch surfaces within a week. The step runs after govulncheck, so a pending patch can't hide that week's advisories, and it gets `MISE_LOCKED: "0"` and `GITHUB_TOKEN`, since `--bump` resolves every tool through GitHub's API;
  - govulncheck on pull requests already fails on a stdlib advisory the locked Go doesn't fix.
- **CI's image scan builds with the locked Go.** The Build and Scan Image job builds the source Dockerfile, whose build stage is `golang:${GO_VERSION}`. With `.go-version`'s `1.27`, that tag floats to the newest patch, while the release binaries, which goreleaser.Dockerfile copies into the shipped image, come from the Go patch `mise.lock` holds. Once a newer patch shipped, trivy would scan a binary built with a stdlib the release doesn't ship. So the job passes the locked patch (`1.27.5` today), read with `mise lock --check --json` as decision 3's check reads it. The repository's rule is a floating tag for consumed images. This one build breaks it, because matching the shipped binaries is the point of the scan. `make image` keeps `.go-version`'s floating minor.
- **Rejected:** pinning each tool's checksum in workflow steps, which would be a second record of the versions next to `mise.toml`.

### 3. CI rebuilds the lockfile on every pull request

Without a lockfile, mise resolves each tool from the aqua registry built into its binary and re-checks provenance on every install. With one, the release job trusts the committed URL and checksum. A pull request that edits both for a tool could choose what goreleaser, cosign, helm or Go the release job runs, and no reviewer checks a checksum by eye. So CI re-derives every entry itself.

A new job, Check Tool Lockfile, which `CI OK` needs:
1. Runs mise-action with `install: false` and `cache: false`. That sets up only the mise binary, checked against its signed checksums; nothing comes from the committed lockfile or from a cache another job saved.
2. Runs `mise lock --check --json`, which works offline, writes nothing and runs no tool. It fails if the lockfile is incomplete or behind `mise.toml`, and its Go entry gives Go's committed version (read with jq).
3. Moves the committed lockfile aside.
4. Runs `mise lock --minimum-release-age "${cutoff}"` from scratch, with `MISE_LOCKED: "0"` and `GITHUB_TOKEN` on that step (the token for the GitHub API's rate limit). The cutoff is one second after the committed Go version's release, read from `mise ls-remote go --json` (`created_at`, with jq adding the second). Go's request (`1.27` from `.go-version`) then resolves to the committed patch, exactly as a plain `mise lock` did when that patch was the newest, so a newer Go patch doesn't fail the check; decision 2's weekly step reports that. `--minimum-release-age` filters only requests that aren't exact versions, and every pin but Go's is exact, so no other tool moves.
5. Fails on any difference from the committed file (`diff -u`).

Both run steps set `shell: bash`, which adds pipefail. Without a `shell` key GitHub runs a step under `bash -e`, so a failing `mise` piped into jq would pass. Each step also fails with a message when the Go version or the cutoff comes out empty.

Steps 4 and 5 replace the planned pair "`mise lock` from scratch, then `mise lock "go@${version}"`". `mise lock "go@X"` rewrites Go's `specifiers` (the request binding) from `["1.27"]` to `["X"]`, which `mise lock --check` rejects ("go@1.27 is not in the lockfile"). So the re-locked file differed from every valid committed lockfile on that line, and a plain `mise lock` afterwards re-resolved Go to the newest patch instead of restoring the binding. The cutoff lock reproduces the committed lockfile byte for byte, for Go 1.27.5 and for a genuine lockfile one patch behind (1.27.4).

Task 3.4's outcomes, run in a runner-like environment (no Go on `PATH`, no mise shims, empty mise data, cache and config directories):
- The from-scratch lock installed no tool: modernize's entry holds only its version, so the job needs no Go binary and installs none.
- The committed lockfile and a genuine Go-behind lockfile pass; one aqua tool's checksum changed by hand fails, and so do Go's URL and checksum swapped for another real patch's.
- `mise lock --upgrade` is not adopted. It leaves today's lockfile (format 5) unchanged and keeps a forged checksum, so it hides no forgery, but whether it removes format-only differences can't be tested without an older-format lockfile.

A from-scratch run re-resolves every URL and checksum and re-verifies provenance where it exists, for exactly the platforms `lockfile_platforms` names. It therefore catches a forged entry, an entry for an unlisted platform, and a lockfile left behind `mise.toml`.

Before the diff, the job runs nothing a lockfile entry chose: only mise, plus jq and diff from the runner image. A pull request can still neuter the check by editing `ci.yaml`, or by changing `mise.toml` anywhere other than a `[tools]` version:
- its `[env]`, hooks and tasks run inside every mise command;
- its `[settings]` decide where tools come from. For example, `aqua.baked_registry = false` with `aqua.registry_url` pointing at a lookalike registry makes the from-scratch lock reproduce forged entries, and sets the signer the release's provenance re-check expects.

Those edits show up in review; a lockfile entry doesn't.

The check's own re-derivation is the one place a workflow resolves tools afresh rather than from the lockfile. The lockfile requirement in contribution-safety names this exception.

`mise lock --check` alone isn't enough: it reports completeness, not whether entries are genuine. `MISE_LOCKED_VERIFY_PROVENANCE` alone isn't enough either, because Go, helm and setup-envtest publish no provenance to re-check. The job is under ten lines inline, sized like the release job's existing steps.

**mise version drift.** mise-action installs the newest mise that is at least a day old, unpinned. A from-scratch run writes the newest lockfile format and takes entries from that mise's built-in registry. So a mise release that changes the format, or a pinned tool's registry entry, fails the check on every pull request with nothing changed in the repository. When that happens:
- rebuild `mise.lock` with the job's commands on the current mise;
- confirm the diff changes only format or metadata, not a URL or checksum;
- land it in its own pull request.

### 4. The release job restores no cache and re-checks provenance

- mise-action gets `cache: false` in `release.yaml`; tools download fresh on each release, which is rare.
- `release.yaml` also sets `MISE_LOCKED_VERIFY_PROVENANCE: "1"`. The job holding the signing credentials then re-checks provenance on its own, for every tool that publishes it, even if a lockfile check were skipped. Go and helm still rest on decision 3.
- CI jobs keep their caches: a pull request's cache is scoped to its own ref, and caches scoped to `main` are written only by runs of reviewed code on `main`.

### 5. CI runs on every push to main

`ci.yaml` gains `push: branches: [main]`, and its header comment says so. Its concurrency group changes from `ci-${{ github.event.pull_request.number || github.ref }}` to `ci-${{ github.event.pull_request.number || github.sha }}`, with `cancel-in-progress: true` unchanged:
- pull requests still share one group per pull request and cancel stale runs;
- each push to `main` and each merge group gets a group of its own, so no newer run cancels or replaces it.

Keeping `github.ref` with `cancel-in-progress` off for pushes would not do: GitHub replaces a pending run in the same group, so a commit merged between two others could end up with no `CI OK`. This diverges from the hub's example group, because that example assumes a workflow that runs only on pull requests.

Rulesets read pull request checks only, so required checks are unaffected. The cost is a second full CI run per merge.

### 6. The release guard is the first step after checkout

The guard runs before any tool install or GHCR login, with `GH_TOKEN: ${{ github.token }}` on the step. It:
1. Resolves the commit the tag points at with `git rev-parse "${GITHUB_REF}^{commit}"`. Peeling the ref handles annotated tags.
2. Fails unless that commit is an ancestor of `origin/main`, which the full-depth checkout already fetched.
3. Reads the conclusions of the GitHub Actions app's `CI OK` check runs on that commit. `filter=latest` keeps only the latest run of each check suite, so a re-run counts once, and a run still in progress reads as `pending`:
   ```
   gh api "repos/${GITHUB_REPOSITORY}/commits/${commit}/check-runs?check_name=CI%20OK&filter=latest" \
     --jq '[.check_runs[] | select(.app.slug == "github-actions") | .conclusion // "pending"]'
   ```
4. Fails unless there is at least one and every one is `success` (`jq -e 'length > 0 and all(. == "success")'`), naming the conclusions it saw. A commit on `main` can carry more than one suite, from its push and from a pull request or merge group whose head it is, so a green run listed first can't hide a red or unfinished one.

The job's permissions go from `contents: write, packages: write, id-token: write, attestations: write` to the same plus `checks: read`.

- **Why trust that check run.** A `CI OK` on a commit on `main` comes from the workflow file in that commit, which is reviewed code. Filtering by app ignores a same-named check run posted by any other app.
- **No waiting.** The guard doesn't poll for a CI run still in progress. A tag pushed early fails fast and publishes nothing, and a re-run after CI goes green passes, because no release exists for the preflight to stop. Polling would add a timeout to tune and hold write credentials longer.
- **Inline, not a tool.** It is two checks, sized like the job's other inline steps.
- **What it doesn't stop.** The guard lives in the commit the tag points at:
  - A tag on a reviewed but unmerged commit is refused, because that commit carries the guard.
  - A tag on a pull request's own head commit runs that pull request's `release.yaml`, with the release credentials, and anything it signs carries the release identity. That can happen after `gh pr checkout` followed by a tag and push.
  - So the guard catches honest wrong-commit tags, not hostile ones, and `docs/releasing.md` says to tag only `origin/main`. Decision 8 explains why a dispatch-driven release, which would close this gap, isn't taken.

### 7. GoReleaser preflight aborts runs for published tags

`.goreleaser.yaml` sets `release.preflight.fail_on_error: true`:
- With immutable releases on, a re-run for a published tag stops before building.
- So it can't re-push the image tag (GHCR tags are mutable) or the chart, which is pushed after goreleaser in the same job.

GoReleaser's draft-first default stays. A failure after GoReleaser publishes, in the attestation or the chart push, still burns the version, so the next patch is released. A guard refusal publishes nothing and is re-run. `docs/releasing.md` distinguishes the two.

Rejected: holding the release as a draft until the chart is pushed. Re-runs would then need `use_existing_draft` or `replace_existing_draft`, which isn't worth it before the first release.

### 8. Considered and rejected

1. **CODEOWNERS with required review:** the only maintainer can't approve their own pull requests, and outside pull requests are already reviewed before merging.
2. **harden-runner egress blocking:** another third-party action with root on the runner, guarding a job whose credentials expire with the job.
3. **Splitting the release job** so build tools never hold `id-token`: GoReleaser's split and merge is Pro-only. Go builds don't run dependency code (CGO is off), so the code that runs is the pinned tools, which decisions 3 and 4 cover.
4. **A release environment with a required reviewer:** the maintainer would be approving themselves, and the tag ruleset already limits who can start a release.
5. **A `workflow_dispatch` release from `main` that creates the tag itself:** this would always run `main`'s `release.yaml`, closing the gap in decision 6. But the workflow can't create a `v*` tag without a ruleset bypass for GitHub Actions, which would let any workflow with `contents: write` create release tags, or without a GitHub App token stored as a secret, which ends the repository's zero-secrets position.
6. **Dropping `merge_group`:** it's inert here but harmless, and it is the hub's building block for organisation-owned repositories.

### 9. Security policy

`.github/SECURITY.md` is where GitHub's Security tab finds it, and `.dockerignore` already excludes `.github/`.
- It asks reporters to use the Security tab's "Report a vulnerability" (private vulnerability reporting), never a public issue.
- It names what is in scope: the controller, its chart, its image and the release artefacts.
- It says only the latest release gets fixes, which ship as a new release; older releases aren't patched. That suits a project before 1.0 with one maintainer.

## Risks / Trade-offs

- [A hostile pull request can still edit `ci.yaml` so `CI OK` passes, or neuter the lockfile check through `ci.yaml` or any `mise.toml` change other than a `[tools]` version] → This follows from the personal-account position. Every outside contributor's run now needs approval. Before approving a run or merging, review changes to `.github/**`, `mise.toml` (its `[settings]`, `[env]`, hooks and tasks especially), `mise.lock`, `.goreleaser.yaml`, the Dockerfiles and `make/`. zizmor makes the pin review mechanical. The release job re-checks provenance itself (decision 4).
- [A tag on a pull request's head runs that pull request's `release.yaml` with the release credentials] → tag only `origin/main` (`docs/releasing.md`); decision 8 explains why a dispatch release isn't taken.
- [Go patches lag until `mise.lock` is bumped] → the weekly scan fails on a newer patch, and govulncheck fails pull requests on stdlib advisories.
- [A pull request that moves Go back to an older genuine patch passes the lockfile check] → by design: that is contribution-safety's "Older Go patch" scenario, since the check proves entries genuine, not current. What catches a vulnerable patch: trivy's image scan, which builds with the locked Go (decision 2), fails on fixable critical or high stdlib CVEs; govulncheck fails on reachable stdlib advisories; and `mise.lock`, whose Go version line shows in the diff, is on the review list in the first risk.
- [`mise install` on a platform the lockfile doesn't list adds entries to it] → `docs/development.md` says not to commit them, and the lockfile check rejects them.
- [The preflight guarantee depends on immutable releases, a GitHub setting this repository doesn't codify] → recorded in Context; the settings-as-code work takes it on.
- [The allowed-actions list lives in GitHub] → a new third-party action, or one an existing action starts calling, fails until it's added, and the failure names the action. That makes a Dependabot bump which pulls in a new action visible.
- [A tool bump without `mise lock` fails CI] → intended; `docs/development.md` says how to refresh the lockfile.
- [A mise release changes the lockfile format or a registry entry, failing the lockfile check with nothing changed in the repository] → rebuild the lockfile on the current mise, confirm only format or metadata changed, and land it in its own pull request (decision 3, `docs/development.md`).
- [A zizmor release adds audits that fail unchanged workflows] → zizmor is pinned, so new audits arrive only with a reviewed bump.
- [zizmor's online audits and the lockfile check depend on GitHub's API] → a rate limit or outage fails the job; re-run it.
- [The guard refuses a tag pushed before CI finishes] → re-run the release workflow once `CI OK` is green; nothing was published.

## Migration Plan

What each step must show; none of these are tasks:
1. **This change's pull request:** the Audit Workflows job runs with online audits and passes, the Check Tool Lockfile job passes on a fresh runner, Build and Scan Image builds on `golang:1.27.5` (the locked patch), and `CI OK` is green.
2. **After merging:** CI runs on the squash commit on `main` (the first push-triggered run), and `CI OK` succeeds there.
3. **First weekly scan:** the Go patch step passes or names the newer patch.
4. **First `v*` tag:** pushed from `origin/main` only after `CI OK` is green on that commit. The guard and GoReleaser's preflight pass, the release publishes, and the release page shows it as immutable.

Rollback: revert the pull request. The GitHub settings are independent of it.

The tasks write the durable parts (the guard, tagging only from `main`, the lockfile and the review list in the first risk) into `docs/releasing.md` and `docs/development.md`. This file stays the record of the discussion.

## Review fixes

Implementation review, round 1:
1. **Pipes hid failures** (task 3.9). The run steps this change added had no `shell` key, so GitHub ran them under `bash -e`, with no pipefail. A failing `mise lock --check` piped into jq didn't fail Check Tool Lockfile's first step, and a failing `mise ls-remote` left the cutoff empty while `mise lock` ran anyway. Both steps now set `shell: bash`, and each fails with a message when the Go version or the cutoff is empty (decision 3). The weekly Go patch step had no pipe, but its `[ "$(jq length …)" -ne 0 ]` passed when mise printed nothing; it now tests `jq -e 'length == 0'`. The release guard has no pipe and fails closed under `bash -e`, including when `gh api` fails, so it is unchanged. Each fix was shown failing first, then passing, by running the step from its workflow with the flags its `shell` key gives.
2. **The image scan built with a different Go than releases ship** (task 3.10). Build and Scan Image passed `.go-version`'s minor, so its build image floated to the newest patch while the release binaries come from the locked patch. It now reads the locked patch from `mise.lock` (decision 2).

Implementation review, round 2:
1. **The release guard read only the first `CI OK` run** (task 2.5). `[…][0].conclusion` took whichever GitHub Actions `CI OK` run the API listed first, so on a commit with more than one check suite, a green run could hide a red or unfinished one. The guard now passes only when at least one such run exists and every latest one succeeded, and its error names the conclusions it saw (decision 6). The stand-in with a success run then a failure run, and one with a run still in progress, passed before the fix and fail after it; the off-main tag, missing `CI OK`, green `CI OK` and `gh api` failure cases behave as before.
2. **An older genuine Go patch passes the lockfile check by design.** Recorded in Risks, with what still catches a vulnerable patch: trivy's scan with the locked Go, govulncheck, and the review list. No code change.

## What actually happened

**Delivered.** Both capabilities, all nine decisions and every task were delivered: 23 tasks, three of them (2.5, 3.9, 3.10) added by the review fixes above. The implementation and the archive land together on the change's branch, after the proposal commit.

**Deviations from the plan:**
- Decision 3 planned to re-lock Go with `mise lock "go@X"`. That rewrites Go's request binding, which `--check` rejects, so the job holds Go at its committed patch with a from-scratch `mise lock --minimum-release-age` cutoff instead. Decision 3 records why, and task 3.4's Go-behind cases are seeded the same way.
- The image scan builds on the locked Go patch (review round 1).
- The release guard requires every latest `CI OK` run to succeed (review round 2).
- `mise lock --upgrade` wasn't adopted (decision 3).

**Gates at archive:**
- With tools installed only from `mise.lock`, make fix, lint, generate (no diff), test (envtest included), test-short, vulncheck and tidy (no diff) pass.
- actionlint, zizmor (offline and online), goreleaser check, hadolint and `mise lock --check` pass, and `openspec validate --strict` passes.
- The lockfile check, the release guard and the weekly Go patch step were each run locally from their workflow files against seeded cases (tasks 3.4, 3.9 and 2.5).

**Durable rationale.** It lives in `docs/development.md` (the lockfile, Go patch bumps, the review list, and what to do when the lockfile check fails with no tool changed), in `docs/releasing.md` (tagging only `main`, the guard, immutable releases), and in `.github/SECURITY.md`. This file stays the record of how the change was built.

**Open follow-ups, outside this change:**
- the Migration Plan's checks:
  - on the pull request: Audit Workflows passes with its online audits, Check Tool Lockfile passes on a fresh runner, and the image scan builds on `golang:1.27.5`;
  - later: the first push-triggered CI run on `main`, the first weekly scan, and the first `v*` tag;
- opening `.github/SECURITY.md`'s private reporting link while logged in to GitHub;
- codifying the GitHub settings in Context, outside this repository;
- mise reports actionlint as deprecated in favour of a fork; no action yet.

**Known and accepted:**
- an older genuine Go patch passes the lockfile check (Risks);
- a mise release that changes the lockfile format or a registry entry fails the check until the lockfile is rebuilt (decision 3).
