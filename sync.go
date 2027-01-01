package main

import (
	"fmt"
	"strings"
)

// runConfig bundles per-invocation settings so run() and its helpers stay
// independent of package-level mutable state — making run() safely re-entrant
// from tests.
//
// Colorization is resolved per output stream: stdoutColors is used for
// messages written to stdout (e.g. "Updated branch ...") and stderrColors for
// messages written to stderr (errors, verbose logs). This keeps ANSI escapes
// out of a stream that is piped even when the other one is a terminal.
//
// dryRun reports the updates and deletions processBranch would make without
// making them. fetch still runs so the report reflects the remote's state.
//
// findMergedPRs looks up merged pull requests for gone branches whose commits
// are not in the default branch. Tests stub it.
//
// sshHosts caches the host names resolved with `ssh -G`, so ssh runs at most
// once per host per sync. ghHosts does the same for checkGhHost.
//
// removeWorktrees makes deleteBranch remove the worktree of a branch it is
// about to delete, when git agrees to without --force, instead of keeping the
// branch. It is opt-in (--remove-worktrees or gh-sync.removeWorktrees).
//
// report records what was printed, so run() can tell whether the sync left
// everything as it was, and collects the branches skipped because of another
// worktree, which are reported together at the end. It is a pointer so the
// print helpers can add to it from any copy of a runConfig.
//
// The state of one sync, as opposed to its settings, is in syncer.
type runConfig struct {
	stdoutColors    colorConfig
	stderrColors    colorConfig
	verbose         bool
	dryRun          bool
	removeWorktrees bool
	findMergedPRs   mergedPRFinder
	sshHosts        map[string]string
	ghHosts         map[string]bool
	report          *syncReport
}

// syncReport accumulates the result of one sync.
type syncReport struct {
	changed bool // a branch update, deletion or switch was printed
	warned  bool // a warning was printed
	// notDeleted and notUpdated are the branches that would have been deleted
	// or fast-forwarded but are checked out in another worktree, in the order
	// they were found. printWorktreeSkips reports them.
	notDeleted []worktreeSkip
	notUpdated []worktreeSkip
}

// syncer is the state of one sync of the repository against remote, built by
// run() once the remotes are fetched, so run() stays re-entrant.
type syncer struct {
	runConfig
	remote            Remote
	defaultBranch     string // the default branch's name on remote
	fullDefaultBranch string // its remote-tracking ref
	// fetched are the remotes fetched in this sync, by name.
	fetched map[string]bool
	// branchToRemote maps a local branch to the remote it tracks.
	branchToRemote map[string]string
	// remoteRefspecs are the fetch refspecs of remote.
	remoteRefspecs []string
	// remoteRefs are the remote-tracking refs of the fetched remotes.
	remoteRefs map[string]bool
	// currentBranch is the branch checked out in the current worktree, ""
	// when HEAD is detached. deleteBranch changes it when it switches.
	currentBranch string
	// branches are the local branches to process.
	branches []localBranch
	// aheadOfDefault caches countAhead against the default branch. It is nil
	// until aheadOfDefaultBranch first needs it.
	aheadOfDefault map[string]int
	// candidates are the gone branches processBranch left for a pull
	// request lookup.
	candidates []squashCandidate
	// worktrees is read by worktreeInfo on first use, so `git worktree list`
	// runs at most once per sync, and only when a worktree is in the way.
	worktrees *worktreeInfo
}

// upToDate reports whether the sync changed nothing and has nothing to
// report. A branch that could not be fast-forwarded because of its worktree
// is only a note, not a warning, but the repository is not up to date.
func (r *syncReport) upToDate() bool {
	return !r.changed && !r.warned && len(r.notDeleted) == 0 && len(r.notUpdated) == 0
}

// processBranch synchronizes a single local branch: against its upstream when
// it tracks the main remote or another fetched remote, otherwise against the
// same-named branch on the main remote.
// It returns a non-nil error when an operation it attempted failed (and was
// announced to the user); branches that are simply skipped (no upstream
// configured, already up to date, or diverged with unpushed commits) return
// nil. The error is used purely to drive the process exit code — diagnostic
// messages are printed inline.
//
// A gone branch whose commits are not in the default branch is appended to
// s.candidates instead, and so is an untracked one: a branch with no upstream
// config and commits that are not in the default branch, which the main
// remote's refspecs would fetch but has no same-named branch. run() decides
// on those after a pull request lookup.
func (s *syncer) processBranch(b localBranch) error {
	cfg := s.runConfig
	branch := b.name
	fullBranch := fmt.Sprintf("refs/heads/%s", branch)
	sameName := fmt.Sprintf("refs/remotes/%s/%s", s.remote.Name, branch)
	remoteBranch := ""
	gone := false
	// untracked: no upstream config and no same-named branch on the main
	// remote. The branch was never pushed, or was pushed without -u (as
	// `gh stack push` does) and deleted on the remote after it merged.
	untracked := false
	// ahead and behind are known from for-each-ref when comparing against the
	// upstream; a branch matched by name is compared with rev-list below.
	counted := false
	var ahead, behind int

	if tracked := s.branchToRemote[branch]; s.fetched[tracked] {
		// The branch tracks the main remote or another remote fetched above
		// (e.g. a fork's origin): compare it with its own upstream.
		trackedSameName := fmt.Sprintf("refs/remotes/%s/%s", tracked, branch)
		if b.upstream != "" && !b.gone {
			remoteBranch = b.upstream
			ahead, behind, counted = b.ahead, b.behind, true
		} else {
			// While a same-named remote branch still exists, a missing
			// upstream points at broken config rather than a deleted branch:
			// skip it, so a config typo can't lead to deleting it below.
			if s.remoteRefs[trackedSameName] {
				printWarning(cfg, "'%s' upstream config is broken; skipping", branch)
				return nil
			}
			if b.upstream == "" {
				// git resolves no remote-tracking ref for the upstream:
				// branch.<name>.merge is missing or invalid, or the upstream
				// is outside remote.<name>.fetch (a single-branch or shallow
				// clone, or refs/pull/<N>/head from `gh pr checkout`). The
				// remote branch may well exist, so this is not "gone".
				printVerboseNote(cfg, "'%s' has no remote-tracking ref for its upstream; skipping", branch)
				return nil
			}
			// %(upstream:track) is "[gone]": the remote-tracking ref existed
			// and was pruned, so the branch was deleted on the remote.
			gone = true
		}
	} else if s.remoteRefs[sameName] {
		remoteBranch = sameName
		if s.branchToRemote[branch] == "" {
			// No upstream config, but a same-named ref exists on the main
			// remote. Fast-forward by name match (mirrors hub sync), but emit
			// a hint so the user knows two unrelated branches with the same
			// name are being treated as related.
			printVerboseNote(cfg, "'%s' has no upstream config; matching by name against %s/%s", branch, s.remote.Name, branch)
		}
	} else if s.branchToRemote[branch] == "" {
		if !fetchesBranch(s.remoteRefspecs, branch, sameName) {
			// The remote may well have it: its absence here proves nothing.
			printVerboseNote(cfg, "'%s' has no upstream config and %s's fetch refspecs don't cover it; skipping", branch, s.remote.Name)
			return nil
		}
		untracked = true
	}

	if remoteBranch != "" {
		if !counted {
			var err error
			ahead, behind, err = getCommitDifference(fullBranch, remoteBranch)
			if err != nil {
				printWarning(cfg, "couldn't compare '%s' against '%s': %s", branch, remoteBranch, err.Error())
				return err
			}
		}
		switch {
		case ahead == 0 && behind == 0:
			return nil
		case ahead == 0 && behind > 0:
			oldCommit := b.tip
			if inOtherWorktree(branch, b.worktreePath, s.currentBranch) {
				// git refuses to move it; report it instead of failing.
				cfg.report.notUpdated = append(cfg.report.notUpdated, worktreeSkip{branch: branch, path: b.worktreePath})
				return nil
			}
			if cfg.dryRun {
				printChange(cfg, "%sWould update branch %s%s%s (was %s).\n", cfg.stdoutColors.green, cfg.stdoutColors.lightGreen, branch, cfg.stdoutColors.reset, shortSHA(oldCommit))
				return nil
			}
			var updateErr error
			if branch == s.currentBranch {
				updateErr = runGitSilent(cfg, "merge", "--ff-only", "--quiet", remoteBranch)
			} else {
				// `branch -f` (unlike update-ref) refuses to move a ref that
				// is checked out in another worktree, preventing silent
				// desync of sibling worktrees.
				updateErr = runGitSilent(cfg, "branch", "-f", branch, remoteBranch)
			}
			if updateErr != nil {
				printWarning(cfg, "couldn't fast-forward '%s': %s", branch, updateErr.Error())
				return updateErr
			}
			printChange(cfg, "%sUpdated branch %s%s%s (was %s).\n", cfg.stdoutColors.green, cfg.stdoutColors.lightGreen, branch, cfg.stdoutColors.reset, shortSHA(oldCommit))
		default:
			against := strings.TrimPrefix(remoteBranch, "refs/remotes/")
			if behind == 0 {
				printWarning(cfg, "'%s' has %s not in '%s'; not updated", branch, pluralize(ahead, "commit", "commits"), against)
			} else {
				printWarning(cfg, "'%s' has diverged from '%s' (%d ahead, %d behind); not updated", branch, against, ahead, behind)
			}
		}
		return nil
	}

	if !gone && !untracked {
		return nil
	}

	ahead, err := s.aheadOfDefaultBranch(branch)
	if err != nil {
		printWarning(cfg, "couldn't compare '%s' against '%s': %s", branch, s.fullDefaultBranch, err.Error())
		return err
	}
	if ahead == 0 {
		if untracked {
			// A branch just created from the default branch, or from the
			// head of an old pull request that reused its name, looks the same.
			printVerboseNote(cfg, "'%s' has no upstream config and no commits that are not in '%s'; skipping", branch, s.defaultBranch)
			return nil
		}
		return s.deleteBranch(b, "")
	}
	// A merged pull request can account for commits rewritten by a squash,
	// rebase, or force-push. It is looked up by the name of the branch on the
	// remote: for a gone branch, the one in branch.<name>.merge, which may
	// differ from the local name.
	head := branch
	if !untracked {
		var err error
		if head, err = upstreamBranchName(branch); err != nil {
			printVerboseNote(cfg, "couldn't look up a merged pull request for '%s': %s", branch, err)
			head = ""
		}
	}
	s.candidates = append(s.candidates, squashCandidate{branch: b, head: head, ahead: ahead, untracked: untracked})
	return nil
}

// aheadOfDefaultBranch returns the number of commits of branch that are not in
// the default branch. The first call counts them for every branch that may
// need it, so the number of git calls doesn't grow with the branches. A branch
// without a count, as with git older than 2.41, is compared on its own.
func (s *syncer) aheadOfDefaultBranch(branch string) (int, error) {
	if s.aheadOfDefault == nil {
		var names []string
		for _, b := range s.branches {
			if b.upstream == "" || b.gone {
				names = append(names, b.name)
			}
		}
		counts, err := countAhead(s.fullDefaultBranch, names)
		if err != nil {
			// Only an old git is worth a note: after any other failure the
			// comparison below fails too and says why. git exits with 129 on
			// an option it doesn't know, here --stdin.
			if isExitCode(err, 129) {
				printVerboseNote(s.runConfig, "git 2.41 or later compares branches with '%s' faster", s.defaultBranch)
			}
			counts = map[string]int{}
		}
		s.aheadOfDefault = counts
	}
	if ahead, ok := s.aheadOfDefault[branch]; ok {
		return ahead, nil
	}
	ahead, _, err := getCommitDifference("refs/heads/"+branch, s.fullDefaultBranch)
	return ahead, err
}

// deleteMergedCandidates deletes each of s.candidates that a merged pull
// request accounts for, and warns about the rest of the gone branches. The
// untracked ones are kept with a --verbose note only, since most of them were
// never pushed. Candidates are looked up together, so the number of gh
// requests doesn't grow with them. It reports false when a deletion failed.
func (s *syncer) deleteMergedCandidates() bool {
	if len(s.candidates) == 0 {
		return true
	}
	cfg := s.runConfig
	ok := true
	matches := lookupMergedPRs(cfg, s.remote, s.defaultBranch, s.fullDefaultBranch, s.candidates)
	for _, c := range s.candidates {
		m := matches[c.branch.name]
		if m.outcome != prMerged {
			if c.untracked {
				// Most untracked branches were never pushed: keep them quietly.
				printVerboseNote(cfg, "'%s' has no upstream and no same-named branch on %s, and %s; skipping", c.branch.name, s.remote.Name, keptReason(c, m, s.defaultBranch))
			} else {
				printWarning(cfg, "'%s' was deleted on %s, but %s; not deleted", c.branch.name, s.branchToRemote[c.branch.name], keptReason(c, m, s.defaultBranch))
			}
			continue
		}
		if err := s.deleteBranch(c.branch, fmt.Sprintf(", merged via #%d", m.number)); err != nil {
			ok = false
		}
	}
	return ok
}

// deleteBranch deletes b, checking out the default branch first when b is
// the current branch. reason is appended to the "(was <sha>" part of the message.
// With --dry-run it only reports what it would do.
//
// A branch checked out in another worktree (b.worktreePath) can't be deleted
// while that worktree exists. By default it is kept and recorded in the
// report for the warning that printWorktreeSkips prints. With
// removeWorktrees the worktree is removed first; when it can't be, the
// branch is kept with a warning of its own, which is a skip and not a
// failure. The main worktree can't be removed at all (gh-sync may be running
// in a linked one), so a branch checked out there is recorded as by default.
func (s *syncer) deleteBranch(b localBranch, reason string) error {
	cfg := s.runConfig
	branch, oldCommit, worktreePath := b.name, b.tip, b.worktreePath
	// The decision to delete was made for oldCommit. Something else (another
	// terminal, an editor) may have moved the branch since it was read, which
	// can be seconds ago after a fetch and a pull request lookup.
	if branchMoved(cfg, branch, oldCommit) {
		return nil
	}
	if inOtherWorktree(branch, worktreePath, s.currentBranch) {
		if !cfg.removeWorktrees || worktreePath == s.worktreeInfo().main {
			cfg.report.notDeleted = append(cfg.report.notDeleted, worktreeSkip{branch: branch, path: worktreePath})
			return nil
		}
		if !s.removeWorktree(branch, worktreePath) {
			return nil
		}
	}
	if branch == s.currentBranch {
		if cfg.dryRun {
			printChange(cfg, "Would switch to branch %s.\n", s.defaultBranch)
		} else {
			if err := runGitSilent(cfg, checkoutDefaultBranchArgs(s.remote.Name, s.defaultBranch)...); err != nil {
				printWarning(cfg, "couldn't checkout '%s': %s", s.defaultBranch, err.Error())
				return err
			}
			printChange(cfg, "Switched to branch %s.\n", s.defaultBranch)
		}
		// In dry-run mode only the in-memory value changes, so later branches
		// are evaluated as they would be in a real run; HEAD is not touched.
		s.currentBranch = s.defaultBranch
	}
	if cfg.dryRun {
		printChange(cfg, "%sWould delete branch %s%s%s (was %s%s).\n", cfg.stdoutColors.red, cfg.stdoutColors.lightRed, branch, cfg.stdoutColors.reset, shortSHA(oldCommit), reason)
		return nil
	}
	// Checked again right before the deletion, since removing a worktree
	// or switching branches above takes time too. `git branch -D` has no
	// expected-old-value argument, and `git update-ref -d` with one would
	// not refuse a branch checked out in a worktree, so this narrows the
	// window instead of closing it.
	if branchMoved(cfg, branch, oldCommit) {
		return nil
	}
	if err := runGitSilent(cfg, "branch", "-D", branch); err != nil {
		printWarning(cfg, "couldn't delete '%s': %s", branch, err.Error())
		return err
	}
	printChange(cfg, "%sDeleted branch %s%s%s (was %s%s).\n", cfg.stdoutColors.red, cfg.stdoutColors.lightRed, branch, cfg.stdoutColors.reset, shortSHA(oldCommit), reason)
	return nil
}

// branchMoved reports whether branch no longer points at oldCommit, the tip
// the decision to delete it was made for, and warns that it is kept if so.
func branchMoved(cfg runConfig, branch, oldCommit string) bool {
	out, err := gitOutput("rev-parse", "--verify", "--quiet", "refs/heads/"+branch)
	tip := strings.TrimSpace(string(out))
	switch {
	case err != nil:
		printWarning(cfg, "'%s' could not be read again before deleting it; not deleted", branch)
	case tip != oldCommit:
		printWarning(cfg, "'%s' moved to %s after it was checked; not deleted", branch, shortSHA(tip))
	default:
		return false
	}
	return true
}

// checkoutDefaultBranchArgs returns the git arguments that switch to
// defaultBranch. Without a local branch of that name, a plain checkout makes
// git guess the remote-tracking branch to create it from, which fails when
// several remotes have one (a fork with origin and upstream). The local branch
// is then created explicitly from the main remote instead.
func checkoutDefaultBranchArgs(remoteName, defaultBranch string) []string {
	if refExists("refs/heads/" + defaultBranch) {
		return []string{"checkout", "--quiet", defaultBranch}
	}
	return []string{"checkout", "--quiet", "-b", defaultBranch, "--track", "refs/remotes/" + remoteName + "/" + defaultBranch}
}

// squashCandidate is a gone or untracked branch (see processBranch) whose
// commits are not in the default branch. It is deleted only if a merged pull
// request from head accounts for its commits (see matchMergedPR).
type squashCandidate struct {
	branch localBranch
	// head is the name of the branch on the remote, "" when it couldn't be
	// read (the lookup then counts as failed).
	head      string
	ahead     int // commits that are not in the default branch
	untracked bool
}
