<p align="center"><img src="assets/banner.svg" alt="gh sync: every local branch up to date, in one command" width="100%"></p>

# gh-sync

English | [日本語](README.ja.md)

[![CI](https://github.com/him0/gh-sync/actions/workflows/ci.yml/badge.svg)](https://github.com/him0/gh-sync/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/him0/gh-sync)](https://github.com/him0/gh-sync/releases/latest)
[![License: MIT](https://img.shields.io/github/license/him0/gh-sync)](LICENSE)

A [GitHub CLI](https://cli.github.com/) extension that brings every local branch up to date with its remote in one command, and cleans up the branches that were merged and deleted there.

It is an independent reimplementation of [`hub sync`](https://hub.github.com/hub-sync.1.html) for people who moved from [hub](https://github.com/mislav/hub) to gh.

```console
$ gh sync
Updated branch main (was 3f2a1bc).
Updated branch feature/login (was 9d04e7a).
Deleted branch fix/typo (was c81b2d5, merged via #42).
warning: 'wip/experiment' has 2 commits not in 'origin/wip/experiment'; not updated
```

## Installation

```bash
gh extension install him0/gh-sync
```

It needs [GitHub CLI](https://cli.github.com/) 2.0 or later and Git 2.23 or later; Git 2.41 or later is faster when many branches have no upstream or were deleted on the remote. Precompiled binaries are published for macOS, Linux, Windows and FreeBSD, so Go is not required.

Upgrade with `gh extension upgrade sync`, or install a specific version with `gh extension install him0/gh-sync --pin v0.5.0`.

## Usage

Run `gh sync` anywhere inside a git repository.

### What it does

1. **Picks the main remote**: the one given with `--remote`, otherwise the first of `upstream`, `github` and `origin` that exists, otherwise the first remote. In a fork with an `upstream` remote, your branches are synced with the parent repository.
2. **Fetches it** with `git fetch --prune`, together with every other remote a local branch tracks (such as your fork's `origin`). The remotes are fetched in parallel; set git's `fetch.parallel` to `1` to fetch them one at a time. Branches tracking a remote that can't be fetched are skipped with a warning.
3. **Compares every local branch**, except [excluded](#excluding-branches) ones, with its upstream, or with the same-named branch on the main remote when it has none.

| Local branch | What gh-sync does |
| --- | --- |
| Behind | Fast-forwards it |
| Ahead or diverged | Keeps it, with a warning |
| Upstream deleted, and [merged](#merged-branches) | Deletes it |
| Upstream deleted, but not merged | Keeps it, with a warning |
| No upstream, deleted on the remote, and [merged](#merged-branches) (e.g. pushed by `gh stack push`) | Deletes it |
| Up to date, or no counterpart on the remote | Nothing |

### Merged branches

A branch whose upstream was deleted counts as merged when any of these conditions is true:

- All its commits are in the main remote's default branch.
- Its tip is the head, or one of the last 100 commits, of a merged pull request. This covers squash and rebase merges, a branch left behind its pull request by GitHub's "Update branch", and a stacked pull request merged into the one below it once that one is merged too.
- Its linear history was rebased, even onto a default branch that changed since. The PR head must be in the default branch, and each local-only commit must match, in order, a merged commit with the same change, author and message. For a stacked PR, the lower PR must also land via a merge commit.

A branch with no upstream and no same-named branch on the main remote counts as merged only by the last two conditions, with pull requests looked up by its name. It must also have commits that are not in the default branch, and the main remote's fetch refspecs must cover its name. Otherwise it is kept quietly, since most such branches were never pushed.

Pull requests are looked up with `gh api graphql`, only for github.com, `*.ghe.com`, `GH_HOST` and hosts logged in to with `gh auth login`. If the lookup fails, the branches that depend on it are kept.

### Safety

- gh-sync never merges, rebases, force-updates or pushes. It keeps a branch if it cannot account for all its commits.
- Only a branch whose upstream git pruned (`[gone]`), or a branch with no upstream whose own commits a merged pull request accounts for, can be deleted. A branch with no upstream and no commits of its own is never deleted.
- If the branch to delete is checked out, gh-sync first switches to the default branch.
- A branch checked out in [another worktree](#other-worktrees) is never updated, and is deleted only with `--remove-worktrees`.
- Only **local** branches are updated. To update a fork synced against `upstream`, push (e.g. `git push origin main`).

## Options

| Option | Description |
| --- | --- |
| `--dry-run` | Print what would change without changing any branch or worktree. The fetch still runs |
| `--verbose` | Also print the git and `gh` commands run, and notes on skipped branches, to stderr |
| `--remote=NAME` | Use `NAME` as the main remote |
| `--exclude=GLOB` | Leave branches matching `GLOB` alone. Repeatable. See [Excluding branches](#excluding-branches) |
| `--remove-worktrees` | Remove the worktree of a branch to delete, then delete the branch. Deletes ignored files. See [Removing worktrees](#removing-worktrees) |
| `--color=WHEN` | `auto` (default), `always` or `never` |
| `--version` | Print the version |
| `--help` | Print usage |

### Excluding branches

Excluded branches are never fast-forwarded or deleted. Patterns come from `--exclude` and from the `gh-sync.exclude` git config key, and all of them apply:

```sh
git config --add gh-sync.exclude 'wip/*'   # add --global for every repository
gh sync --exclude='wip/*' --exclude=tmp
```

Patterns are matched against the whole branch name with Go's [`path.Match`](https://pkg.go.dev/path#Match), so `*` does not match `/`.

### Output

Changes go to stdout; warnings, notes, errors and `--verbose` output go to stderr. The exit status is `1` only when gh-sync could not run or an update, deletion or fetch failed; skipped branches don't count. [`NO_COLOR`](https://no-color.org) disables color.

## Other worktrees

git refuses to move or delete a branch that is checked out in another worktree, so gh-sync skips it and reports the skipped branches together at the end:

```console
warning: 2 merged branches are still checked out in other worktrees; not deleted:
  feature/a      .claude/worktrees/eager-wiggling-moonbeam
  feature/long   /home/me/elsewhere/wt
hint: remove a worktree with `git worktree remove <path>`, or run `gh sync --remove-worktrees` to remove the clean ones
note: 3 branches checked out in other worktrees are behind their upstream; not updated
```

The note counts branches that would have been fast-forwarded (`--verbose` lists them); update one with `git pull --ff-only` in its worktree.

### Removing worktrees

With `--remove-worktrees`, or `git config gh-sync.removeWorktrees true`, gh-sync removes the worktree of a branch it is about to delete with `git worktree remove` (never `--force`), then deletes the branch. It is off by default because of what it can't protect:

- **Ignored files are deleted without asking.** git only refuses for modified or untracked files, so an ignored `.env` or build output in the worktree is lost.
- **gh-sync can't tell whether a shell or an agent session is still running in the worktree.** Its working directory disappears.

A worktree git refuses to remove (modified or untracked files, locked, …) is kept with its branch, with a warning. The main worktree is never removed. `--remove-worktrees=false` overrides the config for one run.

## Troubleshooting

**`could not determine default branch`**
The main remote has no usable `HEAD`, `main` or `master`. Set it with `git remote set-head <remote> --auto`.

**`warning: couldn't fast-forward '<name>'`**
Local changes in the checked-out branch would be overwritten. Commit or stash them and run `gh sync` again.

**`warning: '<name>' upstream config is broken; skipping`**
`branch.<name>.merge` is missing or invalid. Fix it with `git branch --set-upstream-to=<remote>/<branch> <name>`.

**`warning: couldn't look up merged pull requests: <reason>`**
`gh` is not authenticated, the remote is not on GitHub, or the API failed or timed out. Branches whose commits are not in the default branch are kept until the lookup works. Check `gh auth status`; for GitHub Enterprise Server, log in with `gh auth login --hostname <host>` or set `GH_HOST`.

When reporting a bug, please include the output of `gh sync --version` and `gh sync --verbose`.

## Development

Tool versions and tasks are managed with [mise](https://mise.jdx.dev/).

```bash
mise run build   # build ./gh-sync
mise run test    # go test ./...
mise run lint    # go vet + gofmt check + golangci-lint
```

Pushing a `v*` tag publishes a release. See [CLAUDE.md](CLAUDE.md) for the contribution rules.

## License

[MIT](LICENSE)
