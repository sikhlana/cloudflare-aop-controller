# Tasks

## 1. Tool pins and lockfile (mise.toml, mise.lock)

- [ ] 1.1 In `mise.toml`, add `zizmor = "1.33.1"` to `[tools]`, with a comment saying it audits the workflows, and `lockfile_platforms = ["linux-x64", "macos-arm64"]` to `[settings]`; verify `mise install` succeeds and `mise current` lists zizmor 1.33.1
- [ ] 1.2 Create `mise.lock` with `mise lock`, mark it `linguist-generated=true` in `.gitattributes`, and add it to `.dockerignore` beside `mise.toml`. Verify:
  - `mise.lock` records a linux-x64 URL and checksum for go, golangci-lint, setup-envtest, helm, goreleaser, cosign, actionlint, hadolint and zizmor;
  - `mise lock --check` passes;
  - `MISE_DATA_DIR="$(mktemp -d)" MISE_LOCKED=1 mise install` installs every tool from the lockfile into an empty data directory on macos-arm64 (keep that directory for 5.1);
  - a plain `mise install` leaves `mise.lock` byte-for-byte unchanged (`cmp` against a copy taken before it).
- [ ] 1.3 Update docs/development.md. In the Tools section:
  - add cosign (missing today) and zizmor to the tool list;
  - say that `mise.lock` records each tool's URL and checksum for linux-x64 and macos-arm64, that CI installs only from it and rebuilds it to check it, and that a change `mise install` makes on an unlisted platform isn't committed;
  - say how to change a tool's version (edit `mise.toml` or `.go-version`, run `mise lock`, keep both changes) and how to move Go to its newest patch (`mise lock --bump go`).

  In the envtest paragraph, add `mise lock` to the controller-runtime bump. Verify each command in the changed text runs as written.

## 2. Release workflow and config (release.yaml, .goreleaser.yaml)

- [ ] 2.1 In `release.yaml`, set `MISE_LOCKED: "1"` and `MISE_LOCKED_VERIFY_PROVENANCE: "1"` in the workflow `env`, and `cache: false` on mise-action (design.md decision 4); verify `zizmor --offline .github/workflows/release.yaml` reports no findings and `actionlint` passes
- [ ] 2.2 Add the release guard as the first step after checkout, with `GH_TOKEN: ${{ github.token }}` on the step and `checks: read` in the job's permissions (design.md decision 6), and a comment on what it refuses and why. Verify:
  - `actionlint` (with shellcheck) and zizmor pass;
  - release-distribution's "Guard before build" scenario holds by inspection;
  - run locally, the ancestry check passes for `origin/main`'s head and fails for an open pull request's head commit;
  - the check-run lookup returns `success` for a pull request head whose CI passed, and nothing for `origin/main`'s head, which CI has never run on.
- [ ] 2.3 In `.goreleaser.yaml`, set `release.preflight.fail_on_error: true` with a comment (design.md decision 7); verify `goreleaser check` passes and release-distribution's "Preflight" scenario holds
- [ ] 2.4 Update docs/releasing.md. It should say:
  - wait for `CI OK` on the `main` commit before tagging;
  - tag only `origin/main`, never a pull request's checkout, because the tagged commit's own `release.yaml` runs with the release credentials;
  - the guard refuses a tag whose commit isn't on `main` or lacks a green `CI OK`, before building anything, and re-running it once CI is green is safe.

  Replace "If the workflow fails, fix the cause and release the next patch version" with the distinction: a guard refusal publishes nothing and is re-run; a failure after the release is published burns the version, so release the next patch. Releases are immutable, so a re-run for a published tag stops before building. Verify each statement against `release.yaml` and `.goreleaser.yaml`.

## 3. CI workflows (ci.yaml, vulncheck.yaml) and the constitution

- [ ] 3.1 In `ci.yaml`:
  - add `push: branches: [main]` and update the header comment to name pushes to `main`;
  - change the concurrency group to `ci-${{ github.event.pull_request.number || github.sha }}`, with a comment on why (design.md decision 5);
  - set `MISE_LOCKED: "1"` in the workflow `env`, and the same in `vulncheck.yaml`.

  Verify `actionlint` passes, and that release-distribution's "CI triggers" scenario and contribution-safety's "Locked installs" scenario hold by inspection.
- [ ] 3.2 Add the Audit Workflows job (design.md decision 1) to `ci.yaml` and add it to `CI OK`'s `needs`; verify `actionlint` passes, contribution-safety's "Audit wiring" scenario holds by inspection, and `zizmor --offline .` reports no findings
- [ ] 3.3 Add the Check Tool Lockfile job (design.md decision 3) to `ci.yaml`, with mise-action's `install: false` and `cache: false`, and add it to `CI OK`'s `needs`. Verify:
  - `actionlint` passes and contribution-safety's "Check wiring" scenario holds by inspection;
  - `mise lock --check --json` prints Go's committed version in its Go entry;
  - the from-scratch `mise lock` succeeds with no Go on `PATH` (mise's shims and Go's install directory removed from it). If it needs Go, the step installs Go only after moving the committed lockfile aside, and design.md records that;
  - either way, contribution-safety's lockfile requirement stays true, since it names the check's re-derivation as its one exception.
- [ ] 3.4 Run the job's commands locally, seeding each case and undoing it. Verify:
  - they pass with the committed `mise.lock`;
  - they fail after one aqua tool's checksum is changed by hand;
  - they fail after Go's URL and checksum are swapped for another real Go patch's (taken from a `mise lock go@<previous>` run);
  - they pass with genuine entries and Go moved back one patch (`mise lock go@<previous>`), the case step 5 exists for.

  Also test whether running the committed copy through `mise lock --upgrade` before comparing removes format-only differences while a forged entry still fails. Adopt it in the job if so, and record the outcome in design.md decision 3. Restore `mise.lock` at the end and confirm it with `cmp` against a copy.
- [ ] 3.5 Add a Check for a Newer Go Patch step to `vulncheck.yaml`, after govulncheck, with `MISE_LOCKED: "0"` and `GITHUB_TOKEN: ${{ github.token }}` on the step (design.md decision 2). It fails when `mise lock --bump --dry-run --json` reports any version change. Verify `actionlint` passes, and that the step's command exits zero with the lockfile on Go's newest patch and non-zero with Go moved back one patch, restoring `mise.lock` afterwards.
- [ ] 3.6 Check every workflow against contribution-safety's "Workflow permissions" scenario and the repository's CI conventions: Title Case job and step names, `timeout-minutes` on every job, top-level `permissions: {}`, and SHA pins with version comments. Verify by inspection; fix gaps only in jobs this change adds or edits.
- [ ] 3.7 Add a Workflows section to docs/development.md. It should say:
  - when touching `.github/`, run `actionlint` and zizmor (`zizmor --offline .`, or `GH_TOKEN="$(gh auth token)" zizmor .` for the online audits);
  - before approving an outside contributor's run or merging their pull request, review changes to `.github/**`, `mise.toml`, `mise.lock`, `.goreleaser.yaml`, the Dockerfiles and `make/`, because CI can't stop a pull request from editing the workflow that checks it. In `mise.toml`, any change other than a `[tools]` version needs care: `[settings]` decide where tools come from, and `[env]`, hooks and tasks run in every mise command;
  - when Check Tool Lockfile fails with no tool changed, a mise release has changed the lockfile format or a registry entry: rebuild `mise.lock` with the job's commands, confirm only format or metadata changed, and land it in its own pull request.

  Verify the commands run as written.
- [ ] 3.8 Change the verification-chain rule in `openspec/config.yaml` from "actionlint and hadolint for touched workflows and Dockerfiles" to "actionlint, zizmor and hadolint for touched workflows and Dockerfiles"; verify `openspec instructions tasks --change harden-ci-workflows --json` shows the new rule

## 4. Security policy

- [ ] 4.1 Write `.github/SECURITY.md` (design.md decision 9). It should:
  - send reporters to the Security tab's "Report a vulnerability" (`https://github.com/sikhlana/cloudflare-aop-controller/security/advisories/new`), never a public issue;
  - cover the controller, its chart, its image and the release artefacts;
  - say only the latest release gets fixes.

  Verify the link opens the private reporting form, and the file names no person, employer or internal host.

## 5. Verification

- [ ] 5.1 With `MISE_DATA_DIR` set to the data directory from 1.2 and `MISE_LOCKED=1` exported, run `direnv exec . make fix`, `make lint`, `make generate` (no diff), `make test`, `make test-short`, `make vulncheck` and `make tidy` (no diff); verify each exits zero. This shows every target runs on tools installed only from the lockfile.
- [ ] 5.2 Run `actionlint`, `zizmor --offline .`, `GH_TOKEN="$(gh auth token)" zizmor .` (the online audits) and `goreleaser check`; verify each exits zero with no findings
- [ ] 5.3 Run `openspec validate harden-ci-workflows --strict`; verify it passes
- [ ] 5.4 Run `git diff --stat origin/main...` (committed work) and `git status --short` (uncommitted work); verify together they list only the files in proposal.md's Units affected plus this change's artifacts

## Workflow follow-up

- Review the proposal with openspec-review-proposal before committing it.
- With every task ticked, archive the change on the same branch before opening the pull request.
- At archive, amend release-distribution's Purpose so it names the CI and release workflows as carriers too; its delta can't change Purpose.
- What merging, the first weekly scan and the first release must show is in design.md's Migration Plan.
