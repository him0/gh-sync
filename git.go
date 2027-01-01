package main

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

type Remote struct {
	Name string
	URL  string
}

// fetchRemote runs `git fetch --prune` for name. --progress only shows
// something when git's stderr reaches the user, so stderr is passed through
// when it is a terminal. Otherwise it is captured, so a failure is reported
// once, inside the returned error. A name checkRemoteName rejects is not
// passed to git.
func fetchRemote(cfg runConfig, name string, stderrIsTerminal bool) error {
	if err := checkRemoteName(name); err != nil {
		return err
	}
	args := []string{"fetch", "--prune", "--quiet", "--progress", name}
	if stderrIsTerminal {
		return runGitStderr(cfg, args...)
	}
	return runGitSilent(cfg, args...)
}

// checkRemoteName rejects a remote name git would read as an option: git
// allows names such as "--upload-pack=<command>", and `git fetch` given one
// runs that command. --end-of-options would need git 2.24.
func checkRemoteName(name string) error {
	if strings.HasPrefix(name, "-") {
		return fmt.Errorf("remote name '%s' starts with '-'", name)
	}
	return nil
}

// gitConfigAll returns every value of key in git config, each trimmed, with
// empty ones left out. A key with no value is not an error.
func gitConfigAll(key string) ([]string, error) {
	output, err := gitOutput("config", "--get-all", key)
	if err != nil && !isExitCode(err, 1) {
		return nil, err
	}
	var values []string
	for line := range strings.SplitSeq(string(output), "\n") {
		if v := strings.TrimSpace(line); v != "" {
			values = append(values, v)
		}
	}
	return values, nil
}

// fetchesBranch reports whether refspecs, a remote's fetch refspecs, fetch
// its refs/heads/<branch> into trackingRef. Only then does a missing
// remote-tracking ref after `git fetch --prune` mean that the remote has no
// such branch: a single-branch clone, for one, fetches only its branch. A
// negative refspec (^) that matches the branch excludes it.
func fetchesBranch(refspecs []string, branch, trackingRef string) bool {
	src := "refs/heads/" + branch
	fetched := false
	for _, spec := range refspecs {
		if negative, ok := strings.CutPrefix(spec, "^"); ok {
			if _, matched := matchRefspecSide(negative, src); matched {
				return false
			}
			continue
		}
		from, to, ok := strings.Cut(strings.TrimPrefix(spec, "+"), ":")
		if !ok {
			continue
		}
		if star, matched := matchRefspecSide(from, src); matched && strings.Replace(to, "*", star, 1) == trackingRef {
			fetched = true
		}
	}
	return fetched
}

// matchRefspecSide matches ref against one side of a refspec, which has at
// most one *, and returns what the * stands for.
func matchRefspecSide(pattern, ref string) (string, bool) {
	before, after, glob := strings.Cut(pattern, "*")
	if !glob {
		return "", pattern == ref
	}
	if len(ref) < len(before)+len(after) || !strings.HasPrefix(ref, before) || !strings.HasSuffix(ref, after) {
		return "", false
	}
	return ref[len(before) : len(ref)-len(after)], true
}

// trackedRemotes returns, sorted, the remotes other than main that some
// local branch tracks. Values of branch.<name>.remote that are not a
// configured remote (such as "." for a local upstream) are left out.
func trackedRemotes(remotes []Remote, main string, branchToRemote map[string]string) []string {
	known := make(map[string]bool, len(remotes))
	for _, r := range remotes {
		known[r.Name] = true
	}
	set := make(map[string]bool)
	for _, r := range branchToRemote {
		if r != main && known[r] {
			set[r] = true
		}
	}
	return slices.Sorted(maps.Keys(set))
}

// gitOutput runs git with the given args, captures stdout, and on failure
// wraps the error with the captured stderr so callers can surface git's real
// diagnostic instead of a bare "exit status N".
func gitOutput(args ...string) ([]byte, error) {
	return commandOutput(exec.Command("git", args...))
}

// commandOutput runs cmd and returns its stdout. On failure the captured
// stderr is wrapped into the error.
func commandOutput(cmd *exec.Cmd) ([]byte, error) {
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return out, fmt.Errorf("%w: %s", err, msg)
		}
	}
	return out, err
}

// gitOutputC runs git in the C locale and returns its stdout and stderr
// separately, for callers that read git's own message: to recognize it, or to
// show it without the "exit status N" that gitOutput puts in front.
func gitOutputC(args ...string) (stdout, stderr string, err error) {
	cmd := exec.Command("git", args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	var errBuf bytes.Buffer
	cmd.Stderr = &errBuf
	out, err := cmd.Output()
	return string(out), errBuf.String(), err
}

// gitReason returns the first line of git's error output without its
// "fatal: " or "error: " prefix, to embed in a message of gh-sync's own. When
// git printed nothing it falls back to err.
func gitReason(stderr string, err error) string {
	line, _, _ := strings.Cut(strings.TrimSpace(stderr), "\n")
	line = strings.TrimSpace(line)
	for _, prefix := range []string{"fatal: ", "error: "} {
		line = strings.TrimPrefix(line, prefix)
	}
	if line == "" {
		return err.Error()
	}
	return line
}

// isExitCode reports whether err is a command that exited with code.
func isExitCode(err error, code int) bool {
	var exitErr *exec.ExitError
	return errors.As(err, &exitErr) && exitErr.ExitCode() == code
}

func checkGitRepo() error {
	return exec.Command("git", "rev-parse", "--git-dir").Run()
}

// getMainRemote returns the remote named name, or when name is empty the
// first of upstream, github and origin that exists, else the first remote.
// It also returns all remotes.
func getMainRemote(name string) (Remote, []Remote, error) {
	// Priority order: upstream, github, origin, others
	priorityOrder := []string{"upstream", "github", "origin"}

	remotes, err := getRemotes()
	if err != nil {
		return Remote{}, nil, err
	}

	if name != "" {
		for _, remote := range remotes {
			if remote.Name == name {
				return remote, remotes, nil
			}
		}
		return Remote{}, nil, fmt.Errorf("no such remote '%s'", name)
	}

	if len(remotes) == 0 {
		return Remote{}, nil, errors.New("no git remotes found")
	}

	// Check priority remotes first
	for _, priority := range priorityOrder {
		for _, remote := range remotes {
			if remote.Name == priority {
				return remote, remotes, nil
			}
		}
	}

	// Return first remote if no priority match
	return remotes[0], remotes, nil
}

func getRemotes() ([]Remote, error) {
	output, stderr, err := gitOutputC("remote", "-v")
	if err != nil {
		return nil, fmt.Errorf("couldn't list remotes: %s", gitReason(stderr, err))
	}

	seen := make(map[string]bool)
	var remotes []Remote
	for line := range strings.SplitSeq(strings.TrimSpace(output), "\n") {
		name, url, ok := parseFetchRemoteLine(line)
		if ok && !seen[name] {
			seen[name] = true
			remotes = append(remotes, Remote{Name: name, URL: url})
		}
	}

	return remotes, nil
}

// parseFetchRemoteLine parses one line of `git remote -v` and reports whether
// it is a fetch line. The format is "<name>\t<url> (fetch)", and for a
// promisor remote (partial clone) git appends the filter:
// "<name>\t<url> (fetch) [blob:none]".
func parseFetchRemoteLine(line string) (name, url string, ok bool) {
	name, rest, found := strings.Cut(line, "\t")
	if !found || name == "" {
		return "", "", false
	}
	if i := strings.LastIndex(rest, " (fetch)"); i >= 0 {
		tail := rest[i+len(" (fetch)"):]
		if tail == "" || strings.HasPrefix(tail, " [") {
			return name, rest[:i], true
		}
	}
	return "", "", false
}

func getDefaultBranch(remote Remote) (string, error) {
	// Try to get symbolic ref for remote HEAD first. The ref it points at may
	// have been pruned (e.g. the default branch was renamed on the remote, and
	// `git fetch --prune` does not update HEAD), so it is only trusted when the
	// target still exists.
	output, err := gitOutput("symbolic-ref", fmt.Sprintf("refs/remotes/%s/HEAD", remote.Name))
	if err == nil {
		ref := strings.TrimSpace(string(output))
		prefix := fmt.Sprintf("refs/remotes/%s/", remote.Name)
		if strings.HasPrefix(ref, prefix) && refExists(ref) {
			name := strings.TrimPrefix(ref, prefix)
			// The remote chooses its HEAD, and ref names may start with
			// "-"; git checkout would read such a name as an option.
			if strings.HasPrefix(name, "-") {
				return "", fmt.Errorf("default branch name '%s' starts with '-'", name)
			}
			return name, nil
		}
	}

	// Otherwise fall back to main, then master.
	if refExists(fmt.Sprintf("refs/remotes/%s/main", remote.Name)) {
		return "main", nil
	}
	if refExists(fmt.Sprintf("refs/remotes/%s/master", remote.Name)) {
		return "master", nil
	}

	return "", fmt.Errorf("could not determine default branch (no remote HEAD, no main, no master on %s); set it with `git remote set-head %s --auto`", remote.Name, remote.Name)
}

// getCurrentBranch returns the name of the checked-out branch. It strips
// "refs/heads/" itself rather than using `symbolic-ref --short`, which prints
// "heads/<name>" when a tag has the same name, so the result matches the
// names returned by readRefs.
func getCurrentBranch() (string, error) {
	output, err := gitOutput("symbolic-ref", "HEAD")
	if err != nil {
		return "", err
	}
	return strings.TrimPrefix(strings.TrimSpace(string(output)), "refs/heads/"), nil
}

// configRemoteRe matches lines from `git config --get-regexp branch\..*\.remote`.
// The remote name is captured as a non-whitespace run so trailing CR (CRLF
// inputs on Windows) or trailing spaces are not absorbed into the value.
var configRemoteRe = regexp.MustCompile(`^branch\.(.+?)\.remote\s+(\S+)`)

// getBranchToRemoteMapping returns a map of local branch → configured remote.
// A missing config entry (git config exits non-zero when no keys match) is
// reported as nil error with an empty map, distinguishing it from a true
// failure (corrupt config, permission denied) which is returned to the caller.
func getBranchToRemoteMapping() (map[string]string, error) {
	branchToRemote := make(map[string]string)

	output, err := gitOutput("config", "--get-regexp", `^branch\..*\.remote$`)
	if err != nil {
		// git config exits 1 when no entries match — that's expected for a
		// fresh repo with no tracked branches and is not a failure.
		if isExitCode(err, 1) {
			return branchToRemote, nil
		}
		return nil, err
	}

	for line := range strings.SplitSeq(strings.TrimSpace(string(output)), "\n") {
		if matches := configRemoteRe.FindStringSubmatch(line); len(matches) > 0 {
			branchToRemote[matches[1]] = matches[2]
		}
	}

	return branchToRemote, nil
}

// localBranch is a local branch as read by readRefs.
type localBranch struct {
	name string
	// tip is the commit the branch points at.
	tip string
	// upstream is the remote-tracking ref the branch tracks, or "" when git
	// cannot resolve one (no upstream config, a broken one, or an upstream
	// outside the remote's fetch refspec).
	upstream string
	// gone reports that upstream is set but the remote-tracking ref does not
	// exist (it was pruned).
	gone bool
	// ahead and behind count the commits only in the branch and only in
	// upstream. Both are 0 when upstream is "" or gone.
	ahead, behind int
	// worktreePath is the worktree the branch is checked out in, or "" when
	// it is not checked out. For the current worktree's branch it is the
	// current worktree.
	worktreePath string
}

// refSnapshot is the state of the local branches and of the remote-tracking
// refs of the fetched remotes, read with one git call.
type refSnapshot struct {
	branches []localBranch
	// remoteRefs holds the full names of those remote-tracking refs.
	remoteRefs map[string]bool
}

// refFormat is the for-each-ref format readRefs parses: NUL-separated fields,
// one ref per line. Ref names cannot contain NUL or newline. %(worktreepath)
// needs git 2.23 or later.
const refFormat = "%(refname)%00%(objectname)%00%(upstream)%00%(upstream:track)%00%(worktreepath)"

// readRefs reads every local branch with its tip, upstream and ahead/behind
// counts, and the remote-tracking refs of remotes, with a single for-each-ref,
// instead of a few git calls per branch.
//
// It reads full ref names rather than `git branch --format=%(refname:short)`,
// which prints "heads/<name>" when a tag has the same name and includes a
// "(HEAD detached at ...)" line when HEAD is detached.
func readRefs(remotes []string) (refSnapshot, error) {
	args := []string{"for-each-ref", "--format=" + refFormat, "refs/heads/"}
	for _, r := range remotes {
		args = append(args, "refs/remotes/"+r+"/")
	}
	cmd := exec.Command("git", args...)
	// %(upstream:track) is translated; the C locale keeps it parseable.
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	output, err := commandOutput(cmd)
	if err != nil {
		return refSnapshot{}, err
	}
	return parseRefs(string(output))
}

// parseRefs parses the output of for-each-ref with refFormat.
func parseRefs(output string) (refSnapshot, error) {
	snap := refSnapshot{remoteRefs: make(map[string]bool)}
	remotePrefix := "refs/remotes/"
	for line := range strings.SplitSeq(output, "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line == "" {
			continue
		}
		fields := strings.Split(line, "\x00")
		if len(fields) != 5 {
			return refSnapshot{}, fmt.Errorf("unexpected for-each-ref output: %q", line)
		}
		refname := fields[0]
		if strings.HasPrefix(refname, remotePrefix) {
			snap.remoteRefs[refname] = true
			continue
		}
		name, ok := strings.CutPrefix(refname, "refs/heads/")
		if !ok || name == "" {
			continue
		}
		b := localBranch{name: name, tip: fields[1], upstream: fields[2], worktreePath: fields[4]}
		if b.upstream != "" {
			var err error
			b.ahead, b.behind, b.gone, err = parseTrack(fields[3])
			if err != nil {
				return refSnapshot{}, fmt.Errorf("branch '%s': %w", name, err)
			}
		}
		snap.branches = append(snap.branches, b)
	}
	return snap, nil
}

// parseTrack parses %(upstream:track) in the C locale: "" (in sync),
// "[gone]", "[ahead N]", "[behind M]" or "[ahead N, behind M]".
func parseTrack(track string) (ahead, behind int, gone bool, err error) {
	if track == "" {
		return 0, 0, false, nil
	}
	inner, ok := strings.CutPrefix(track, "[")
	if ok {
		inner, ok = strings.CutSuffix(inner, "]")
	}
	if !ok {
		return 0, 0, false, fmt.Errorf("unexpected upstream track %q", track)
	}
	if inner == "gone" {
		return 0, 0, true, nil
	}
	for part := range strings.SplitSeq(inner, ", ") {
		key, num, found := strings.Cut(part, " ")
		n, convErr := strconv.Atoi(num)
		if !found || convErr != nil || n < 0 {
			return 0, 0, false, fmt.Errorf("unexpected upstream track %q", track)
		}
		switch key {
		case "ahead":
			ahead = n
		case "behind":
			behind = n
		default:
			return 0, 0, false, fmt.Errorf("unexpected upstream track %q", track)
		}
	}
	return ahead, behind, false, nil
}

// refExists reports whether the full ref name exists.
func refExists(ref string) bool {
	return exec.Command("git", "show-ref", "--verify", "--quiet", ref).Run() == nil
}

func getCommitDifference(branch1, branch2 string) (ahead, behind int, err error) {
	// For "branch1...branch2", --left-right --count outputs "<left>\t<right>",
	// where left = commits only in branch1 (ahead) and right = commits only in branch2 (behind).
	// Use `--` to defend against branch names that could be misread as flags.
	output, err := gitOutput("rev-list", "--left-right", "--count", fmt.Sprintf("%s...%s", branch1, branch2), "--")
	if err != nil {
		return 0, 0, err
	}
	fields := strings.Fields(strings.TrimSpace(string(output)))
	if len(fields) != 2 {
		return 0, 0, fmt.Errorf("unexpected rev-list output: %q", string(output))
	}
	ahead, err = strconv.Atoi(fields[0])
	if err != nil {
		return 0, 0, fmt.Errorf("failed to parse ahead count: %w", err)
	}
	behind, err = strconv.Atoi(fields[1])
	if err != nil {
		return 0, 0, fmt.Errorf("failed to parse behind count: %w", err)
	}

	return ahead, behind, nil
}

// countAhead returns, for each of branches, the number of its commits that are
// not in the full ref base, with a single for-each-ref instead of a rev-list
// per branch. A branch that no longer exists is left out.
//
// It needs git 2.41 or later, for both %(ahead-behind:) and --stdin, and fails
// on an older one. The names go through stdin because many of them could
// exceed the command line limit, which is low on Windows.
func countAhead(base string, branches []string) (map[string]int, error) {
	// A ")" would end the format atom early: git would then compare against
	// another ref, and the rest of base could hold atoms that hide it.
	if strings.Contains(base, ")") {
		return nil, fmt.Errorf("can't use '%s' in a for-each-ref format", base)
	}
	var stdin strings.Builder
	for _, b := range branches {
		stdin.WriteString("refs/heads/" + b + "\n")
	}
	cmd := exec.Command("git", "for-each-ref", "--format=%(refname)%00%(ahead-behind:"+base+")", "--stdin")
	cmd.Stdin = strings.NewReader(stdin.String())
	output, err := commandOutput(cmd)
	if err != nil {
		return nil, err
	}
	counts := make(map[string]int, len(branches))
	for line := range strings.Lines(string(output)) {
		refname, count, _ := strings.Cut(strings.TrimRight(line, "\r\n"), "\x00")
		ahead, behind, _ := strings.Cut(count, " ")
		n, err := strconv.Atoi(ahead)
		if _, behindErr := strconv.Atoi(behind); err != nil || behindErr != nil {
			return nil, fmt.Errorf("unexpected for-each-ref output: %q", line)
		}
		counts[strings.TrimPrefix(refname, "refs/heads/")] = n
	}
	return counts, nil
}

// shortSHA renders a SHA prefix safely, returning "unknown" when sha is empty
// and never slicing past the available length.
func shortSHA(sha string) string {
	if sha == "" {
		return "unknown"
	}
	if len(sha) < 7 {
		return sha
	}
	return sha[:7]
}

// runGitSilent runs git and captures its stderr. On failure the captured
// stderr is wrapped into the returned error; callers print that error, so it
// is not printed here as well (even with --verbose).
func runGitSilent(cfg runConfig, args ...string) error {
	verboseLog(cfg, "git", args)
	_, err := gitOutput(args...)
	return err
}

// runGitStderr runs git with its stderr connected to os.Stderr, so progress
// and diagnostics reach the user as git writes them. The returned error is
// git's bare exit status: its message has already been shown.
func runGitStderr(cfg runConfig, args ...string) error {
	verboseLog(cfg, "git", args)
	cmd := exec.Command("git", args...)
	cmd.Stderr = os.Stderr
	return cmd.Run()
}
