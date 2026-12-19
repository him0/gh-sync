package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// mergedPR is a merged pull request: the branch it was merged into, the
// commit its head pointed to, the commit the merge created and its commits (at
// most the last mergedPRCommitLimit of them).
type mergedPR struct {
	Number      int
	BaseRefName string
	HeadRefOid  string
	MergeCommit string
	Commits     []string
}

// mergedPRFinder returns, for each name in heads, the merged pull requests in
// remote's repository from a branch with that name, whatever branch they were
// merged into. Branch names are matched without an owner, so pull requests
// opened from forks are included. The caller checks the local commits, and
// that the pull request reached the default branch, before accepting a match
// (see matchMergedPR). An error means the lookup could not be done (gh missing
// or not authenticated, a non-GitHub remote, an API error, or a timeout).
type mergedPRFinder func(cfg runConfig, remote Remote, heads []string) (map[string][]mergedPR, error)

// prOutcome says what the pull request lookup found for a candidate branch.
type prOutcome int

const (
	// prNoMatch: no merged pull request accounts for the branch's commits
	// or has a head that is an ancestor of its tip. The branch is kept.
	prNoMatch prOutcome = iota
	// prMerged: a merged pull request contains the tip or accounts for
	// the rewritten commits. The branch is deleted.
	prMerged
	// prCommitsAdded: the tip descends from the head of a merged pull
	// request, so commits were added locally after the merge. The branch is
	// kept.
	prCommitsAdded
	// prLookupFailed: the pull requests could not be looked up. The branch
	// is kept.
	prLookupFailed
)

// prMatch is the result of the pull request lookup for one candidate branch.
type prMatch struct {
	outcome prOutcome
	number  int // the pull request, for prMerged and prCommitsAdded
	added   int // commits after the pull request head, for prCommitsAdded
}

// mergedPRChunkSize caps how many branch names one GraphQL request looks up.
const mergedPRChunkSize = 50

// lookupMergedPRs returns, for each candidate branch, how it relates to the
// merged pull requests from its upstream branch, or from its own name when it
// is untracked. base is the default branch and defaultRef its remote-tracking
// ref.
//
// A failed request is reported here with a warning, once per distinct reason,
// so the reason precedes the per-branch warnings the caller prints. A branch
// whose upstream name can't be read is only reported with --verbose: that is
// a problem with the branch's config, not with the lookup as a whole.
func lookupMergedPRs(cfg runConfig, remote Remote, base, defaultRef string, candidates []squashCandidate) map[string]prMatch {
	// The upstream ref is gone, so @{upstream} can't be resolved; the branch
	// name on the remote (which may differ from the local name) is still in
	// branch.<name>.merge. Two local branches may track the same one.
	headOf := make(map[string]string, len(candidates))
	var heads []string
	seen := make(map[string]bool)
	for _, c := range candidates {
		head := c.branch.name
		if !c.untracked {
			var err error
			if head, err = upstreamBranchName(c.branch.name); err != nil {
				printVerboseNote(cfg, "couldn't look up a merged pull request for '%s': %s", c.branch.name, err)
				continue
			}
		}
		headOf[c.branch.name] = head
		if !seen[head] {
			seen[head] = true
			heads = append(heads, head)
		}
	}

	// found gets an entry for every head of a chunk that was looked up, even
	// when it has no pull requests, so a missing entry means a failed lookup.
	found := make(map[string][]mergedPR)
	reported := make(map[string]bool)
	// A lookup only for untracked branches is reported with --verbose only:
	// most of them were never pushed, and a remote that isn't on GitHub would
	// otherwise warn on every sync.
	quiet := !slices.ContainsFunc(candidates, func(c squashCandidate) bool { return !c.untracked })
	reportFailure := func(err error) {
		if reason := err.Error(); !reported[reason] {
			reported[reason] = true
			if quiet {
				printVerboseNote(cfg, "couldn't look up merged pull requests: %s", reason)
			} else {
				printWarning(cfg, "couldn't look up merged pull requests: %s", reason)
			}
		}
	}
	for start := 0; start < len(heads); start += mergedPRChunkSize {
		chunk := heads[start:min(start+mergedPRChunkSize, len(heads))]
		prs, err := cfg.findMergedPRs(cfg, remote, chunk)
		if err != nil {
			reportFailure(err)
			continue
		}
		for _, head := range chunk {
			found[head] = prs[head]
		}
	}

	// The pull requests of a parent branch in a stack are looked up only when
	// a candidate needs them (see prLanding), one branch per request.
	failed := make(map[string]bool)
	landing := prLanding{base: base, defaultRef: defaultRef, prsFor: func(head string) ([]mergedPR, bool) {
		if prs, ok := found[head]; ok {
			return prs, true
		}
		if failed[head] {
			return nil, false
		}
		prs, err := cfg.findMergedPRs(cfg, remote, []string{head})
		if err != nil {
			reportFailure(err)
			failed[head] = true
			return nil, false
		}
		found[head] = prs[head]
		return prs[head], true
	}}

	matches := make(map[string]prMatch, len(candidates))
	for _, c := range candidates {
		head, ok := headOf[c.branch.name]
		if !ok {
			matches[c.branch.name] = prMatch{outcome: prLookupFailed}
			continue
		}
		prs, ok := found[head]
		if !ok {
			matches[c.branch.name] = prMatch{outcome: prLookupFailed}
			continue
		}
		matches[c.branch.name] = matchMergedPR(prs, c, landing)
	}
	return matches
}

// upstreamBranchName returns the remote branch name that branch tracks, read
// from branch.<name>.merge.
func upstreamBranchName(branch string) (string, error) {
	merge, err := gitOutput("config", "--get", "branch."+branch+".merge")
	if err != nil {
		return "", err
	}
	mergeRef := strings.TrimSpace(string(merge))
	name, ok := strings.CutPrefix(mergeRef, "refs/heads/")
	if !ok || name == "" {
		return "", fmt.Errorf("unexpected branch.%s.merge value %q", branch, mergeRef)
	}
	return name, nil
}

// matchMergedPR decides what the merged pull requests prs mean for a branch
// at tip.
//
// The branch counts as merged when tip is the head of a pull request that
// reached the default branch (see prLanding), or one of its commits. In the
// second case the local branch is merely behind the
// pull request head (GitHub's "Update branch", or a commit pushed from
// elsewhere before the merge): every local commit is part of the merged pull
// request, so deleting is as safe as fast-forwarding first would have been.
//
// A branch with no SHA match can still have an equivalent history if the
// pull request was rebased and force-pushed before it merged.
//
// Otherwise, a pull request whose head is an ancestor of tip means commits
// were added locally after the merge; the first such pull request is
// reported. A merged match on any pull request wins over that.
func matchMergedPR(prs []mergedPR, c squashCandidate, landing prLanding) prMatch {
	lookupFailed := false
	for _, pr := range prs {
		if pr.HeadRefOid != c.branch.tip && !slices.Contains(pr.Commits, c.branch.tip) {
			continue
		}
		landed, known := landing.landed(pr, 0)
		if landed {
			return prMatch{outcome: prMerged, number: pr.Number}
		}
		lookupFailed = lookupFailed || !known
	}
	if number := matchRewrittenPR(prs, c, landing.defaultRef); number != 0 {
		return prMatch{outcome: prMerged, number: number}
	}
	if lookupFailed {
		return prMatch{outcome: prLookupFailed}
	}
	for _, pr := range prs {
		if added := commitsAddedAfter(pr.HeadRefOid, c.branch.tip); added > 0 {
			return prMatch{outcome: prCommitsAdded, number: pr.Number, added: added}
		}
	}
	return prMatch{outcome: prNoMatch}
}

// stackDepthLimit caps how many parent pull requests prLanding follows.
const stackDepthLimit = 10

// prLanding decides whether a merged pull request reached the default branch
// base, whose remote-tracking ref is defaultRef. prsFor returns the merged
// pull requests from a branch, and false when they can't be looked up.
type prLanding struct {
	base, defaultRef string
	prsFor           func(head string) ([]mergedPR, bool)
}

// landed reports whether pr reached the default branch. known is false when
// that could not be determined because a lookup failed.
//
// A pull request merged into the default branch did. One merged into another
// branch, as the upper pull requests of a stack are, did when the commit its
// merge created is in the default branch, or is part of a pull request from
// that other branch that itself landed: a squash merge of the lower pull
// request carries the upper one's changes without keeping its commits. A
// pull request merged into a branch that was never merged did not.
func (l prLanding) landed(pr mergedPR, depth int) (landed, known bool) {
	if pr.BaseRefName == l.base {
		return true, true
	}
	if !isCommitOID(pr.MergeCommit) {
		return false, true
	}
	if localHistoryCommand("merge-base", "--is-ancestor", pr.MergeCommit, l.defaultRef).Run() == nil {
		return true, true
	}
	if depth >= stackDepthLimit {
		return false, true
	}
	parents, ok := l.prsFor(pr.BaseRefName)
	if !ok {
		return false, false
	}
	known = true
	for _, parent := range parents {
		if parent.HeadRefOid != pr.MergeCommit && !slices.Contains(parent.Commits, pr.MergeCommit) {
			continue
		}
		parentLanded, parentKnown := l.landed(parent, depth+1)
		if parentLanded {
			return true, true
		}
		known = known && parentKnown
	}
	return false, known
}

// commitsAddedAfter returns how many commits tip has on top of head, or 0
// when head is not an ancestor of tip. A head that is missing locally can't
// be an ancestor of tip, and is not fetched to find out.
func commitsAddedAfter(head, tip string) int {
	if !isCommitOID(head) {
		return 0
	}
	if localHistoryCommand("cat-file", "-e", head+"^{commit}").Run() != nil {
		return 0
	}
	if localHistoryCommand("merge-base", "--is-ancestor", head, tip).Run() != nil {
		return 0
	}
	output, err := localHistoryCommand("rev-list", "--count", head+".."+tip, "--").Output()
	if err != nil {
		return 0
	}
	added, err := strconv.Atoi(strings.TrimSpace(string(output)))
	if err != nil {
		return 0
	}
	return added
}

// keptReason returns the part of the warning that says why candidate c is
// kept, for a pull request lookup result m other than prMerged.
func keptReason(c squashCandidate, m prMatch, defaultBranch string) string {
	notInDefault := fmt.Sprintf("%s not in '%s'", pluralize(c.ahead, "commit is", "commits are"), defaultBranch)
	switch m.outcome {
	case prCommitsAdded:
		return fmt.Sprintf("%s added after it was merged via #%d", pluralize(m.added, "commit was", "commits were"), m.number)
	case prLookupFailed:
		if c.untracked {
			return "pull requests couldn't be looked up"
		}
		return notInDefault + " and pull requests couldn't be looked up"
	default:
		if c.untracked {
			return "no merged pull request matches it"
		}
		return notInDefault + " and no merged pull request matches it"
	}
}

// ghTimeout bounds each gh call so a stalled network request ends as a failed
// lookup, which keeps the branch with a warning, instead of hanging the sync.
const ghTimeout = 30 * time.Second

// findMergedPRsWithGh implements mergedPRFinder with one `gh api graphql`
// request. The query is passed on stdin and every value as a raw string
// variable (-f), so branch names never become part of the query text.
func findMergedPRsWithGh(cfg runConfig, remote Remote, heads []string) (map[string][]mergedPR, error) {
	repo, err := parseGitHubURL(remote.URL)
	if err != nil {
		return nil, err
	}
	repo.host = resolveGitHubHost(cfg, repo)
	if err := checkGhHost(cfg, repo.host); err != nil {
		return nil, err
	}
	query, vars := buildMergedPRQuery(repo, heads)
	args := []string{"api", "graphql", "--hostname", repo.host, "-F", "query=@-"}
	for _, v := range vars {
		args = append(args, "-f", v.name+"="+v.value)
	}
	verboseLog(cfg, "gh", args)

	ctx, cancel := context.WithTimeout(context.Background(), ghTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "gh", args...)
	cmd.Stdin = strings.NewReader(query)
	output, err := commandOutput(cmd)
	if ctx.Err() != nil {
		return nil, fmt.Errorf("gh api graphql: timed out after %s", ghTimeout)
	}
	if err != nil {
		// gh's stderr quotes the server's error body.
		return nil, fmt.Errorf("gh api graphql: %s", sanitizeForTerminal(err.Error()))
	}
	return parseMergedPRResponse(output, heads)
}

// queryVar is a GraphQL variable passed to gh as -f name=value.
type queryVar struct {
	name  string
	value string
}

// mergedPRCommitLimit caps how many commits are requested per pull request,
// counted back from its head. A local tip further behind than that is not
// recognized as part of the pull request, and the branch is kept.
const mergedPRCommitLimit = 100

// buildMergedPRQuery builds a GraphQL query with one aliased pullRequests
// field per head (b0, b1, ...) for its merged pull requests, most recently
// updated first, each with its last commits. Branch names only appear as
// variables.
func buildMergedPRQuery(repo gitHubRepo, heads []string) (string, []queryVar) {
	vars := []queryVar{{"owner", repo.owner}, {"name", repo.name}}
	params := []string{"$owner: String!", "$name: String!"}
	var fields strings.Builder
	for i, head := range heads {
		vars = append(vars, queryVar{fmt.Sprintf("h%d", i), head})
		params = append(params, fmt.Sprintf("$h%d: String!", i))
		fmt.Fprintf(&fields, "    b%d: pullRequests(headRefName: $h%d, states: MERGED, first: 20, orderBy: {field: UPDATED_AT, direction: DESC}) {\n      nodes { number baseRefName headRefOid mergeCommit { oid } commits(last: %d) { nodes { commit { oid } } } }\n    }\n", i, i, mergedPRCommitLimit)
	}
	query := fmt.Sprintf("query(%s) {\n  repository(owner: $owner, name: $name) {\n%s  }\n}\n", strings.Join(params, ", "), fields.String())
	return query, vars
}

// mergedPRNode is a pull request in the shape buildMergedPRQuery asks for.
type mergedPRNode struct {
	Number      int    `json:"number"`
	BaseRefName string `json:"baseRefName"`
	HeadRefOid  string `json:"headRefOid"`
	MergeCommit *struct {
		Oid string `json:"oid"`
	} `json:"mergeCommit"`
	Commits struct {
		Nodes []struct {
			Commit struct {
				Oid string `json:"oid"`
			} `json:"commit"`
		} `json:"nodes"`
	} `json:"commits"`
}

// parseMergedPRResponse maps the b<i> aliases of a buildMergedPRQuery
// response back to heads[i].
func parseMergedPRResponse(output []byte, heads []string) (map[string][]mergedPR, error) {
	var resp struct {
		Data struct {
			Repository map[string]*struct {
				Nodes []mergedPRNode `json:"nodes"`
			} `json:"repository"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(output, &resp); err != nil {
		return nil, fmt.Errorf("unexpected gh api graphql output: %w", err)
	}
	if len(resp.Errors) > 0 {
		return nil, fmt.Errorf("GraphQL error: %s", sanitizeForTerminal(resp.Errors[0].Message))
	}
	if resp.Data.Repository == nil {
		return nil, errors.New("repository not found")
	}
	prs := make(map[string][]mergedPR, len(heads))
	for i, head := range heads {
		field := resp.Data.Repository[fmt.Sprintf("b%d", i)]
		if field == nil {
			return nil, fmt.Errorf("missing b%d in gh api graphql output", i)
		}
		list := make([]mergedPR, 0, len(field.Nodes))
		for _, node := range field.Nodes {
			pr := mergedPR{Number: node.Number, BaseRefName: node.BaseRefName, HeadRefOid: node.HeadRefOid}
			if node.MergeCommit != nil {
				pr.MergeCommit = node.MergeCommit.Oid
			}
			for _, c := range node.Commits.Nodes {
				pr.Commits = append(pr.Commits, c.Commit.Oid)
			}
			list = append(list, pr)
		}
		prs[head] = list
	}
	return prs, nil
}

// gitHubRepo identifies a repository on a GitHub host (github.com or GitHub
// Enterprise Server).
type gitHubRepo struct {
	host  string
	owner string
	name  string
	// ssh reports that the remote URL uses SSH, so host may be an alias from
	// ~/.ssh/config that has to be resolved with `ssh -G`.
	ssh bool
}

// scpLikeURLRe matches scp-like git URLs such as git@github.com:owner/repo.git.
var scpLikeURLRe = regexp.MustCompile(`^(?:[^@/]+@)?([^/:]+):(.+)$`)

// parseGitHubURL extracts host, owner and repository name from a remote URL
// in https, ssh (including git+ssh and ssh+git), git or scp-like form. Local
// paths and URLs whose path is not exactly "<owner>/<repo>" are rejected.
// Whether the host is actually a GitHub host is decided by checkGhHost.
func parseGitHubURL(raw string) (gitHubRepo, error) {
	var host, path string
	var ssh bool
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil {
			return gitHubRepo{}, err
		}
		switch u.Scheme {
		case "https", "http", "git":
		case "ssh", "git+ssh", "ssh+git":
			ssh = true
		default:
			return gitHubRepo{}, fmt.Errorf("not a GitHub repository URL: %q", raw)
		}
		host, path = u.Hostname(), u.Path
	} else if m := scpLikeURLRe.FindStringSubmatch(raw); m != nil && len(m[1]) > 1 {
		// A one-letter "host" is a Windows drive (C:/repo or C:\repo).
		host, path, ssh = m[1], m[2], true
	} else {
		return gitHubRepo{}, fmt.Errorf("not a GitHub repository URL: %q", raw)
	}
	parts := strings.Split(strings.TrimSuffix(strings.Trim(path, "/"), ".git"), "/")
	if host == "" || len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return gitHubRepo{}, fmt.Errorf("not a GitHub repository URL: %q", raw)
	}
	return gitHubRepo{host: host, owner: parts[0], name: parts[1], ssh: ssh}, nil
}

// ghTokenEnvVars are the environment variables gh reads a token from.
// GH_ENTERPRISE_TOKEN and GITHUB_ENTERPRISE_TOKEN apply to every host other
// than github.com, whatever it is; in a codespace GITHUB_TOKEN does too.
var ghTokenEnvVars = []string{"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN"}

// checkGhHost returns an error unless host is a GitHub host that gh may send
// a token to. The host comes from the remote URL, which can be any git
// server, and gh sends a token from the environment (see ghTokenEnvVars) to
// any host it is asked to call. So gh is only called for:
//
//   - github.com and GitHub Enterprise Cloud with data residency (*.ghe.com),
//   - the host named by GH_HOST,
//   - a host `gh auth login` stored credentials for.
func checkGhHost(cfg runConfig, host string) error {
	allowed, cached := cfg.ghHosts[host]
	if !cached {
		allowed = isGitHubCloudHost(host) || strings.EqualFold(host, os.Getenv("GH_HOST")) || ghHasStoredToken(cfg, host)
		if cfg.ghHosts != nil {
			cfg.ghHosts[host] = allowed
		}
	}
	if !allowed {
		return fmt.Errorf("%q is not a GitHub host gh is logged in to (run `gh auth login --hostname <host>`, or set GH_HOST for GitHub Enterprise Server)", host)
	}
	return nil
}

// isGitHubCloudHost reports whether host is operated by GitHub: github.com,
// one of its subdomains, or a *.ghe.com tenant.
func isGitHubCloudHost(host string) bool {
	host = strings.ToLower(host)
	return host == "github.com" || strings.HasSuffix(host, ".github.com") || strings.HasSuffix(host, ".ghe.com")
}

// ghHasStoredToken reports whether gh has credentials of its own for host,
// from `gh auth login`. `gh auth token` is run without the token environment
// variables, which would otherwise answer for any host. The token it prints
// is discarded.
func ghHasStoredToken(cfg runConfig, host string) bool {
	args := []string{"auth", "token", "--hostname", host}
	verboseLog(cfg, "gh", args)
	ctx, cancel := context.WithTimeout(context.Background(), ghTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "gh", args...)
	cmd.Env = withoutEnvVars(os.Environ(), ghTokenEnvVars)
	return cmd.Run() == nil
}

// withoutEnvVars returns env ("NAME=value" entries) without the variables in
// names. Names are compared without regard to case, as Windows does.
func withoutEnvVars(env, names []string) []string {
	kept := make([]string, 0, len(env))
	for _, entry := range env {
		name, _, _ := strings.Cut(entry, "=")
		if !slices.ContainsFunc(names, func(n string) bool { return strings.EqualFold(n, name) }) {
			kept = append(kept, entry)
		}
	}
	return kept
}

// sshTimeout bounds `ssh -G`, which only reads the SSH config.
const sshTimeout = 5 * time.Second

// resolveGitHubHost returns the host to pass to gh for repo. For an SSH remote
// the host may be an alias from ~/.ssh/config (Host github-work / HostName
// github.com) or ssh.github.com (SSH over port 443), neither of which gh has
// credentials for, so the real host name is read from `ssh -G`. Other remotes,
// and SSH remotes ssh can't resolve, keep the URL's host.
func resolveGitHubHost(cfg runConfig, repo gitHubRepo) string {
	host := repo.host
	if !repo.ssh {
		return host
	}
	if resolved, ok := cfg.sshHosts[host]; ok {
		return resolved
	}
	var out []byte
	var err error
	if strings.HasPrefix(host, "-") {
		// Never let a host name be read as an ssh option.
		err = fmt.Errorf("invalid host %q", host)
	} else {
		args := []string{"-G", "--", host}
		verboseLog(cfg, "ssh", args)
		ctx, cancel := context.WithTimeout(context.Background(), sshTimeout)
		out, err = exec.CommandContext(ctx, "ssh", args...).Output()
		cancel()
	}
	if err != nil {
		printVerboseNote(cfg, "couldn't resolve SSH host '%s': %s", host, err)
	}
	resolved := sshResolvedHost(host, out, err)
	if cfg.sshHosts != nil {
		cfg.sshHosts[host] = resolved
	}
	return resolved
}

// sshResolvedHost picks the GitHub host from the output of `ssh -G <host>`:
// its hostname line, or host itself when ssh failed or printed none.
// ssh.github.com is mapped to github.com.
func sshResolvedHost(host string, sshOutput []byte, sshErr error) string {
	resolved := host
	if sshErr == nil {
		for line := range strings.SplitSeq(string(sshOutput), "\n") {
			key, value, ok := strings.Cut(strings.TrimSpace(line), " ")
			if ok && strings.EqualFold(key, "hostname") && value != "" {
				resolved = value
				break
			}
		}
	}
	if strings.EqualFold(resolved, "ssh.github.com") {
		return "github.com"
	}
	return resolved
}
