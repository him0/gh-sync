# CLAUDE.md

gh-sync is a GitHub CLI extension written in Go. README.md, the code and the config files under `.github/` and `mise.toml` describe the behavior, CI and release; this file lists only the rules they don't.

- Build, test and lint with `mise run build`, `mise run test` and `mise run lint`. `lint` runs the same checks as CI.
- When a change affects user-visible behavior, update both README.md and README.ja.md, keeping them in sync section by section.
  - README is a user guide, not a spec: document what a user needs to decide or act, not every message, edge case or internal limit. The code and tests are the reference for those.
  - Prefer rewriting an existing sentence over adding a new paragraph; a fix usually needs no README change at all.
- The golangci-lint version is pinned in both `mise.toml` and `.github/workflows/ci.yml`; change them together.
- After adding a workflow or changing a `uses:` line, run `gh actions-lock` at the repository root and commit `.github/workflows/actions.lock` (requires `gh extension install github/gh-actions-lock`).
  - Never edit `actions.lock` by hand, and keep the full tags it writes (`@v7.0.1`, not `@v7`).
  - To advance a ref that moved upstream, review the upstream history, then run `gh actions-lock --relock`.
- To release, push a `v*` tag (e.g. `git tag v1.0.0 && git push origin v1.0.0`). Where tags can't be pushed, such as in a cloud session, run the Release workflow on `main` instead: `gh api repos/him0/gh-sync/actions/workflows/release.yml/dispatches -f ref=main -f 'inputs[version]=v1.0.0'`.
