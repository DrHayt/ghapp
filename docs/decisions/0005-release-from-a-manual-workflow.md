# 0005. Release from a manually started workflow

- Status: Accepted
- Date: 2026-12-16

## Context
v0.1.0 was built and published from a laptop. `ghapp push` can't push tags, on
purpose, so an agent can't release without `ghapp exec`. Nothing ran the tests on
pull requests or on Linux.

## Decision
A maintainer starts the `release` workflow on `main` and types the version. It
checks the version, runs the CI tests on Linux and macOS, builds the archives with
`scripts/build-release.sh`, and creates the tag and GitHub release together. The
notes come from `docs/releases/<version>.md`, so they are reviewed in a pull request.
Only the publishing job gets a write token. Actions are pinned to commits.

## Rejected alternatives
- **Release when a tag is pushed**: rejected because the tag exists before the tests
  run, so a failure leaves a tag without a release that `go install` already serves.
  Someone also needs a way to push tags, which `ghapp push` refuses.
- **GoReleaser**: rejected because it adds a tool and a config format to replace a
  short script that builds four targets.
- **Notes generated from commits**: rejected because upgrade steps and known limits
  aren't in commit messages.

## Consequences
- Every release needs a notes file merged first; the workflow fails without it.
- Starting the workflow needs write access to the repo. An app with `Actions: write`
  could also start it through `ghapp exec`.
- The release is published by `github-actions[bot]`, not by the app.
- Pinned actions need updating by hand.
