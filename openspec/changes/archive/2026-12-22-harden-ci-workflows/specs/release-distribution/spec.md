# Spec Delta

## ADDED Requirements

### Requirement: Every commit on main is checked
CI SHALL run on every push to `main` as well as on pull requests, and SHALL NOT cancel a run on `main` because a newer one started, so each commit on `main` carries its own `CI OK` result.

#### Scenario: CI triggers
- **WHEN** `ci.yaml` is inspected
- **THEN** it runs on pushes to `main`; pull request runs share one concurrency group per pull request that cancels in-progress runs, and every other run gets a group for its own commit, so no newer run cancels or replaces it

### Requirement: A release publishes only a commit CI passed on main
The release workflow SHALL publish nothing unless the commit its tag points at is reachable from `main` and the latest `CI OK` check on that commit succeeded. It SHALL check both before building anything.

#### Scenario: Guard before build
- **WHEN** `release.yaml` is inspected
- **THEN** a step before goreleaser fails the job unless the tag's commit is an ancestor of `origin/main` and that commit's latest `CI OK` check run concluded `success`, and the job is granted `checks: read`

### Requirement: A published release is never rebuilt
A release workflow run for a tag whose release is already published SHALL stop before building, so it can't rebuild or re-push the image, the chart or the binaries behind a published version.

#### Scenario: Preflight
- **WHEN** `goreleaser check` runs on the repository's configuration
- **THEN** it passes, and the configuration sets `release.preflight.fail_on_error` to true
