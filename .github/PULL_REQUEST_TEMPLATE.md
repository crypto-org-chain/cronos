<!--
PR title: Conventional Commits, e.g. `fix(mempool): ...`, `feat(app)!: ...` for breaking changes.
One lowercase imperative sentence stating the intent, no trailing period. It becomes the commit on `main`.
See https://github.com/crypto-org-chain/cronos/blob/main/CONTRIBUTING.md#pr-titles
-->

## Problem

<!-- What is wrong or missing, and who it affects. Link the issue if there is one. -->

## Solution

<!-- What this PR changes and why this approach. -->

## Checklist

- [ ] I have read [CONTRIBUTING.md](https://github.com/crypto-org-chain/cronos/blob/main/CONTRIBUTING.md).
- [ ] The branch is rebased on the latest `main`.
- [ ] Non-trivial changes have tests, and `make test` passes.
- [ ] `make lint` passes (run `make lint-fix` to format).
- [ ] Consensus-affecting changes are gated behind an upgrade handler in `app/upgrades.go`.
- [ ] After Go dependency changes, `gomod2nix.toml` is regenerated and `make vulncheck` is clean.
- [ ] If the change affects nodes or clients, the relevant integration tests pass (`TESTS_TO_RUN=<marker> make run-integration-tests`).
- [ ] If users of the chain, node or RPC see a change, `CHANGELOG.md` has one entry under `## UNRELEASED` ([format](https://github.com/crypto-org-chain/cronos/blob/main/CONTRIBUTING.md#changelog)).
- [ ] I certify that my contribution is in accordance with the [Developer Certificate of Origin](https://github.com/crypto-org-chain/cronos/blob/main/CONTRIBUTING.md#developer-certificate-of-origin).
