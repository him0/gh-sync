package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// worktreeInfo is what gh-sync needs to know about the repository's
// worktrees: the path of the main one ("" when it can't be determined) and
// which ones are locked, by path.
type worktreeInfo struct {
	main   string
	locked map[string]bool
}

// worktreeInfo returns the repository's worktrees as they were when it was
// first called. Removing a worktree later doesn't change what callers use it
// for: the main worktree stays, and a removed one is not looked up again.
func (s *syncer) worktreeInfo() worktreeInfo {
	if s.worktrees == nil {
		info := readWorktreeInfo()
		s.worktrees = &info
	}
	return *s.worktrees
}

// worktreeSkip is a branch left alone because it is checked out in another
// worktree, at path.
type worktreeSkip struct {
	branch string
	path   string
}

// inOtherWorktree reports whether branch is checked out (at worktreePath) in
// a worktree other than the current one, whose branch is currentBranch.
func inOtherWorktree(branch, worktreePath, currentBranch string) bool {
	return worktreePath != "" && branch != currentBranch
}

// removeWorktree removes the worktree at path, in which branch is checked
// out, and reports whether the branch can now be deleted. It prints the
// removal, or a warning saying why the worktree, and so the branch, is kept.
// With --dry-run it removes nothing and predicts the outcome.
//
// The removal is left to `git worktree remove` without --force, which
// refuses a worktree with modified or untracked files and a locked one. It
// does delete ignored files, and it can't know whether a shell or an agent is
// still running in the worktree; that is why removing worktrees is opt-in.
func (s *syncer) removeWorktree(branch, path string) bool {
	cfg := s.runConfig
	info := s.worktreeInfo()
	// Worked out before the removal: symlinks can't be resolved afterwards.
	shown := displayWorktreePath(path, info.main)
	var refusal string
	if cfg.dryRun {
		refusal = predictRemoveRefusal(path, info.locked[path])
	} else {
		// path is absolute, but `--` makes sure it is never read as an option.
		args := []string{"worktree", "remove", "--", path}
		verboseLog(cfg, "git", args)
		if _, stderr, err := gitOutputC(args...); err != nil {
			refusal = removeRefusal(stderr, err)
		}
	}
	if refusal != "" {
		printWarning(cfg, "'%s' is checked out in %s, which %s; not deleted", branch, shown, refusal)
		return false
	}
	if cfg.dryRun {
		printChange(cfg, "Would remove worktree %s.\n", shown)
	} else {
		printChange(cfg, "Removed worktree %s.\n", shown)
	}
	return true
}

// The reasons a worktree is kept that gh-sync words itself. They complete
// "'<branch>' is checked out in <path>, which ...".
const (
	refusalDirty  = "has modified or untracked files"
	refusalLocked = "is locked"
)

// removeRefusal turns the error output of a failed `git worktree remove` (in
// the C locale) into the reason for the warning. The two refusals gh-sync
// expects get its own wording; anything else (submodules, a broken worktree)
// is passed on as the first line of git's message. git's advice to use
// --force is never repeated: the user should look at the worktree first.
func removeRefusal(stderr string, err error) string {
	switch {
	case strings.Contains(stderr, "contains modified or untracked files"),
		strings.Contains(stderr, "' is dirty, use --force"): // older git, such as 2.23
		return refusalDirty
	case strings.Contains(stderr, "cannot remove a locked working tree"):
		return refusalLocked
	}
	reason := gitReason(stderr, err)
	if i := strings.Index(reason, ", use --force"); i >= 0 {
		reason = reason[:i]
	}
	return "couldn't be removed: " + reason
}

// predictRemoveRefusal returns, for --dry-run, the reason `git worktree
// remove` would refuse the worktree at path, or "" when it is expected to
// remove it. It checks what is cheap to check, in git's order: the lock, then
// the same `git status` git runs.
//
// It can't see everything: git also refuses a worktree with initialized
// submodules, or one whose administrative files are broken, and the worktree
// can change before the real run. Before git 2.31 it also misses the lock of a
// worktree whose directory is gone.
func predictRemoveRefusal(path string, locked bool) string {
	if locked {
		return refusalLocked
	}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		// git removes the record of a worktree whose directory is gone.
		return ""
	}
	if hasLockFile(path) {
		return refusalLocked
	}
	stdout, stderr, err := gitOutputC("-C", path, "status", "--porcelain", "--ignore-submodules=none")
	if err != nil {
		return "couldn't be checked: " + gitReason(stderr, err)
	}
	if strings.TrimSpace(stdout) != "" {
		return refusalDirty
	}
	return ""
}

// hasLockFile reports whether the worktree at path, which must exist, is
// locked, from the file `git worktree lock` creates. Git before 2.31 doesn't
// list locks in `git worktree list --porcelain`.
func hasLockFile(path string) bool {
	gitDir, err := gitOutput("-C", path, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return false
	}
	_, err = os.Stat(filepath.Join(strings.TrimRight(string(gitDir), "\r\n"), "locked"))
	return err == nil
}

// printWorktreeSkips reports the branches that were not deleted or not
// updated because they are checked out in another worktree. One message per
// kind, instead of one per branch, keeps the output short in a repository
// with many worktrees.
//
// A merged branch that is still checked out is leftover to clean up, so it is
// a warning with the branches and their worktrees, and a hint. A branch that
// is merely behind needs no action (its worktree may be in use), so it is a
// note with the count; the list is printed with --verbose.
//
// With cfg.removeWorktrees the only branches not deleted here are those
// checked out in the main worktree, so the hint is about that instead.
func (s *syncer) printWorktreeSkips() {
	cfg, r := s.runConfig, s.report
	if len(r.notDeleted) == 0 && len(r.notUpdated) == 0 {
		return
	}
	mainWorktree := s.worktreeInfo().main
	if n := len(r.notDeleted); n > 0 {
		printWarning(cfg, "%s; not deleted:\n%s",
			pluralize(n, "merged branch is still checked out in another worktree", "merged branches are still checked out in other worktrees"),
			strings.Join(worktreeSkipLines(r.notDeleted, mainWorktree), "\n"))
		if cfg.removeWorktrees {
			fmt.Fprintln(os.Stderr, "hint: the main worktree can't be removed; check out another branch in it, then run gh sync again")
		} else {
			fmt.Fprintln(os.Stderr, "hint: remove a worktree with `git worktree remove <path>`, or run `gh sync --remove-worktrees` to remove the clean ones")
		}
	}
	if n := len(r.notUpdated); n > 0 {
		printNotice("%s; not updated",
			pluralize(n, "branch checked out in another worktree is behind its upstream", "branches checked out in other worktrees are behind their upstream"))
		if cfg.verbose {
			for _, line := range worktreeSkipLines(r.notUpdated, mainWorktree) {
				fmt.Fprintln(os.Stderr, line)
			}
		}
	}
}

// worktreeSkipLines formats skips as indented lines of branch and worktree
// path, with the branch names padded so the paths line up.
func worktreeSkipLines(skips []worktreeSkip, mainWorktree string) []string {
	width := 0
	for _, s := range skips {
		width = max(width, len([]rune(s.branch)))
	}
	lines := make([]string, 0, len(skips))
	for _, s := range skips {
		lines = append(lines, fmt.Sprintf("  %-*s   %s", width, s.branch, displayWorktreePath(s.path, mainWorktree)))
	}
	return lines
}

// readWorktreeInfo reads `git worktree list --porcelain`: one block of lines
// per worktree, the main one first, each starting with "worktree <path>" and
// containing "locked" or "locked <reason>" when it is locked. When the list
// can't be read, nothing is known: no main worktree and no locks.
func readWorktreeInfo() worktreeInfo {
	info := worktreeInfo{locked: make(map[string]bool)}
	output, err := gitOutput("worktree", "list", "--porcelain")
	if err != nil {
		return info
	}
	current, first := "", true
	for line := range strings.SplitSeq(string(output), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if path, ok := strings.CutPrefix(line, "worktree "); ok {
			current = path
			if first {
				info.main, first = path, false
			}
		} else if line == "locked" || strings.HasPrefix(line, "locked ") {
			info.locked[current] = true
		}
	}
	return info
}

// displayWorktreePath returns path relative to mainWorktree when it is inside
// it (such as .claude/worktrees/<name>), which is shorter. Any other path,
// and every path when mainWorktree is "", is returned as it is.
//
// Symlinks are resolved before comparing, so /tmp and /private/tmp on macOS
// count as the same directory.
func displayWorktreePath(path, mainWorktree string) string {
	if mainWorktree == "" {
		return path
	}
	rel, err := filepath.Rel(resolveSymlinks(mainWorktree), resolveSymlinks(path))
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return path
	}
	return rel
}

// resolveSymlinks returns path with its symlinks resolved, or path itself
// when that fails (for example when it no longer exists).
func resolveSymlinks(path string) string {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return path
	}
	return resolved
}
