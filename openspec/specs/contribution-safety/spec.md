# contribution-safety Specification

## Purpose

Lets anyone propose a change through a pull request without being able to publish, sign or reach credentials through the repository's automation, and keeps that true as the workflows change. Carried today by the GitHub Actions workflows in `.github/workflows` and the tool pins in `mise.toml` and `mise.lock`.

## Requirements

### Requirement: Pull request runs hold no write access or secrets
Workflows triggered by pull requests or the merge queue SHALL be granted no write permission and SHALL read no repository or environment secret. The only credential they hold is the read-only workflow token. Every workflow SHALL deny all permissions at its top level and grant each job only the scopes it uses.

#### Scenario: Workflow permissions
- **WHEN** the repository's workflows are inspected
- **THEN** every workflow sets `permissions: {}` at its top level, and no job in a workflow triggered by `pull_request` or `merge_group` grants a `write` scope or references `secrets.`

### Requirement: Untrusted changes never run with privilege
No workflow SHALL run pull request code or input in a privileged context. None SHALL check out pull request code under `pull_request_target` or `workflow_run`, none SHALL expand an expression inside a `run:` script, and no checkout SHALL leave its credentials on disk.

#### Scenario: Dangerous patterns
- **WHEN** zizmor audits the repository
- **THEN** its dangerous-triggers, template-injection and artipacked audits report nothing, and no `run:` script in any workflow contains `${{`

### Requirement: Actions are pinned to commits of their own repositories
Every action a workflow uses SHALL be referenced by a full commit SHA that is reachable in the action's own repository, not only in a fork. A comment beside it SHALL name the version that SHA carries.

#### Scenario: Pins
- **WHEN** zizmor's unpinned-uses, impostor-commit and ref-version-mismatch audits run, the last two online
- **THEN** they report nothing

### Requirement: Workflows pass a security audit on every pull request
CI SHALL audit every workflow and the Dependabot configuration with zizmor on each pull request, including its online audits, and `CI OK` SHALL fail when the audit reports any finding.

#### Scenario: Audit wiring
- **WHEN** `ci.yaml` is inspected
- **THEN** a job runs zizmor over the repository with the workflow token for its online audits, and the `CI OK` job needs that job

#### Scenario: Current workflows are clean
- **WHEN** zizmor, at the version `mise.toml` pins, audits the repository offline
- **THEN** it reports no findings

### Requirement: Tools installed through mise come from a lockfile
Every tool a workflow installs through mise SHALL come from the URL and checksum that a committed lockfile records for the runner's platform. A tool the lockfile doesn't cover SHALL fail to install rather than resolve a fresh download. The one exception is the lockfile check's own re-derivation, which resolves afresh by design.

#### Scenario: Locked installs
- **WHEN** the workflows and `mise.lock` are inspected
- **THEN** every workflow that installs tools with mise sets `MISE_LOCKED=1`, and `mise.lock` records a linux-x64 URL and checksum for every tool those workflows install

### Requirement: The lockfile is checked against its sources
CI SHALL rebuild the lockfile from the tool pins on every pull request, at the versions the committed lockfile records, and SHALL fail when any committed entry differs from what it derives. A hand-edited URL or checksum then can't reach a workflow, and neither can an entry for a platform the pins don't list.

#### Scenario: Check wiring
- **WHEN** `ci.yaml` is inspected
- **THEN** a job reads the Go version the committed `mise.lock` holds without installing or running anything from that file, rebuilds `mise.lock` from scratch for linux-x64 and macos-arm64 with Go held at that version, fails on any difference from the committed file, and the `CI OK` job needs that job

#### Scenario: Forged entry
- **GIVEN** `mise.lock` with one tool's checksum or URL changed by hand, or with Go's URL and checksum swapped for another real Go patch's
- **WHEN** the lockfile check's commands run against it
- **THEN** they fail, and against the committed `mise.lock` they pass

#### Scenario: Older Go patch
- **GIVEN** `mise.lock` with genuine entries and Go one patch behind the newest
- **WHEN** the lockfile check's commands run against it
- **THEN** they pass

### Requirement: The release workflow restores no cache
The release workflow SHALL restore nothing from the Actions cache, so nothing another run saved can reach a published artefact.

#### Scenario: Release caching
- **WHEN** `release.yaml` is inspected and zizmor audits it
- **THEN** every action in it that caches by default has caching turned off, and the cache-poisoning audit reports nothing
