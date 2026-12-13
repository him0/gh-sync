package main

import (
	"bytes"
	"os/exec"
	"strconv"
	"strings"
)

// Cap the local proof and the history searched from each PR head.
const restackHistoryLimit = 200

// restackCommit is a commit of a rewritten branch. patchID is the
// `git patch-id --stable` of its change, "" when it changes nothing, so a
// commit rebased onto a base with other changes still matches.
type restackCommit struct {
	oid, patchID, authorAndMessage string
	parents                        []string
	boundary                       bool
}

func matchRewrittenPR(prs []mergedPR, c squashCandidate, defaultRef string) int {
	if c.ahead > restackHistoryLimit {
		return 0
	}
	var local []restackCommit
	for _, pr := range prs {
		// The API head must be an actual ancestor of the fetched default ref.
		// Squash or rebase merges do not supply this proof.
		if !isCommitOID(pr.HeadRefOid) || localHistoryCommand("merge-base", "--is-ancestor", pr.HeadRefOid, defaultRef).Run() != nil {
			continue
		}
		if local == nil {
			local = readRestackHistory(c.ahead+1, "--boundary", c.branch.tip, "--not", defaultRef)
			if len(local) != c.ahead+1 || !local[c.ahead].boundary {
				return 0
			}
			for i, commit := range local[:c.ahead] {
				if commit.boundary || len(commit.parents) != 1 || commit.parents[0] != local[i+1].oid {
					return 0
				}
			}
			ptrs := make([]*restackCommit, c.ahead)
			for i := range ptrs {
				ptrs[i] = &local[i]
			}
			if !addPatchIDs(ptrs...) {
				return 0
			}
		}
		merged := readRestackHistory(restackHistoryLimit, pr.HeadRefOid)
		// Only a commit with the author and message of a local one can
		// match, so only those need a diff for their patch ID.
		wanted := make(map[string]bool, c.ahead)
		for _, commit := range local[:c.ahead] {
			wanted[commit.authorAndMessage] = true
		}
		var candidates []*restackCommit
		for i := range merged {
			if len(merged[i].parents) == 1 && wanted[merged[i].authorAndMessage] {
				candidates = append(candidates, &merged[i])
			}
		}
		if addPatchIDs(candidates...) && matchesRestackHistory(local, merged, pr) {
			return pr.Number
		}
	}
	return 0
}

func matchesRestackHistory(local, merged []restackCommit, pr mergedPR) bool {
	byOID := make(map[string]restackCommit, len(merged))
	for _, commit := range merged {
		byOID[commit.oid] = commit
	}
	// A commit matches when it makes the same change, by the same author,
	// with the same message. Where it sits does not matter, so the base it
	// was rebased onto may have gained other changes.
	matchParent := func(oid string, i int) string {
		commit := byOID[oid]
		if len(commit.parents) == 1 && commit.patchID == local[i].patchID && commit.authorAndMessage == local[i].authorAndMessage {
			return commit.parents[0]
		}
		return ""
	}

	// Walk back along a single ancestry path, including through merge parents
	// from earlier PRs in a stack. Each visited commit can match at most once.
	// At the same OID, a longer matched prefix leaves fewer commits to match.
	seen := make(map[string]int)
	var walk func(string, int) bool
	walk = func(oid string, i int) bool {
		if i == len(local)-1 {
			return true
		}
		if seen[oid] >= i {
			return false
		}
		seen[oid] = i
		if parent := matchParent(oid, i); parent != "" {
			return walk(parent, i+1)
		}
		for _, parent := range byOID[oid].parents {
			if walk(parent, i) {
				return true
			}
		}
		return false
	}

	// Anchor the local tip to the PR head or a commit the API lists for it.
	// Earlier layers can account for its ancestors, not stand in for its tip.
	if parent := matchParent(pr.HeadRefOid, 0); parent != "" && walk(parent, 1) {
		return true
	}
	for _, oid := range pr.Commits {
		if parent := matchParent(oid, 0); parent != "" && walk(parent, 1) {
			return true
		}
	}
	return false
}

func readRestackHistory(limit int, revs ...string) []restackCommit {
	const format = "%m%H%x00%P%x00%an <%ae> %ai%n%B"
	args := historyLogArgs("--no-patch", "--encoding=none", "-z", "--format="+format, "--max-count="+strconv.Itoa(limit))
	out, err := localHistoryCommand(append(append(args, revs...), "--")...).Output()
	if err != nil {
		return nil
	}
	fields := strings.Split(string(out), "\x00")
	if len(fields)%3 != 1 || fields[len(fields)-1] != "" {
		return nil
	}
	commits := make([]restackCommit, 0, len(fields)/3)
	for i := 0; i+3 < len(fields); i += 3 {
		markedOID := fields[i]
		if len(markedOID) < 2 || !isCommitOID(markedOID[1:]) {
			return nil
		}
		commits = append(commits, restackCommit{
			oid:              markedOID[1:],
			parents:          strings.Fields(fields[i+1]),
			authorAndMessage: fields[i+2],
			boundary:         markedOID[0] == '-',
		})
	}
	return commits
}

// addPatchIDs sets the stable patch ID of each commit, leaving "" for one
// that changes nothing, and reports whether they could be read.
func addPatchIDs(commits ...*restackCommit) bool {
	if len(commits) == 0 {
		return true
	}
	// Settings that hide part of a change would let two different commits
	// both look empty, and so equal: diff.relative (--no-relative needs git
	// 2.28), diff.ignoreSubmodules and diff.submodule.
	args := append([]string{"-c", "diff.relative=false"}, historyLogArgs("--no-walk=unsorted", "--no-ext-diff", "--no-textconv", "--ignore-submodules=none", "--submodule=short", "--patch", "--format=commit %H")...)
	for _, c := range commits {
		args = append(args, c.oid)
	}
	patches, err := localHistoryCommand(append(args, "--")...).Output()
	if err != nil {
		return false
	}
	cmd := localHistoryCommand("patch-id", "--stable")
	cmd.Stdin = bytes.NewReader(patches)
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	ids := make(map[string]string)
	for line := range strings.Lines(string(out)) {
		patchID, oid, found := strings.Cut(strings.TrimSpace(line), " ")
		if !found || !isCommitOID(oid) {
			return false
		}
		ids[oid] = patchID
	}
	for _, c := range commits {
		c.patchID = ids[c.oid]
	}
	return true
}

// historyLogArgs returns `git log` arguments that keep the user's config
// from changing the output gh-sync parses, followed by extra.
func historyLogArgs(extra ...string) []string {
	return append([]string{"log", "--no-decorate", "--no-notes", "--no-show-signature", "--no-color"}, extra...)
}

func isCommitOID(oid string) bool {
	return (len(oid) == 40 || len(oid) == 64) && strings.IndexFunc(oid, func(r rune) bool {
		return (r < '0' || r > '9') && (r < 'a' || r > 'f')
	}) < 0
}

func localHistoryCommand(args ...string) *exec.Cmd {
	cmd := exec.Command("git", args...)
	// Git before 2.45 ignores GIT_NO_LAZY_FETCH. Disallowing all protocols
	// also prevents those versions from contacting a promisor remote.
	cmd.Env = append(cmd.Environ(), "GIT_NO_LAZY_FETCH=1", "GIT_ALLOW_PROTOCOL=")
	return cmd
}
