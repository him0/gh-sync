package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"slices"
	"strings"
)

// version is the gh-sync version reported by --version. Release builds
// override it at link time with -ldflags "-X main.version=<tag>" (see
// .github/workflows/release.yml); other builds report "dev".
var version = "dev"

func main() {
	err := run(os.Args[1:], findMergedPRsWithGh)
	if err == nil {
		return
	}
	// --help / -h makes run() print the usage to stdout and return
	// flag.ErrHelp. That's a successful invocation, not a failure.
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	os.Exit(1)
}

// options holds the command-line flags of one run.
type options struct {
	verbose         bool
	dryRun          bool
	removeWorktrees bool
	color           string
	remote          string
	exclude         stringList
	showVersion     bool
}

// newFlagSet returns the FlagSet run parses args with. The usage text is
// printed by printUsage instead of by flag, so Parse can choose the stream:
// see run.
func newFlagSet(o *options) *flag.FlagSet {
	fs := flag.NewFlagSet("gh-sync", flag.ContinueOnError)
	fs.BoolVar(&o.verbose, "verbose", false, "verbose output")
	fs.BoolVar(&o.dryRun, "dry-run", false, "show what would be updated or deleted without changing branches")
	fs.BoolVar(&o.removeWorktrees, "remove-worktrees", false, "remove the clean worktree of a branch to delete, then delete the branch")
	fs.StringVar(&o.color, "color", "auto", "colorize output (always, never, auto)")
	fs.StringVar(&o.remote, "remote", "", "sync against this remote instead of the automatically chosen one")
	fs.Var(&o.exclude, "exclude", "skip local branches matching this glob (repeatable)")
	fs.BoolVar(&o.showVersion, "version", false, "print version and exit")
	fs.Usage = func() {}
	return fs
}

func run(args []string, findMergedPRs mergedPRFinder) error {
	var opts options
	fs := newFlagSet(&opts)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printUsage(os.Stdout)
		} else {
			printUsage(os.Stderr)
		}
		return err
	}
	// gh-sync takes no positional arguments. flag stops parsing at the first
	// non-flag argument, so silently ignoring the rest would turn
	// "gh sync dry-run" or "gh sync foo --dry-run" into a real sync.
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "fatal: unexpected argument: %q\n", fs.Arg(0))
		printUsage(os.Stderr)
		return fmt.Errorf("unexpected argument: %q", fs.Arg(0))
	}

	if opts.showVersion {
		fmt.Printf("gh-sync version %s\n", version)
		return nil
	}

	switch opts.color {
	case "always", "never", "auto":
	default:
		fmt.Fprintf(os.Stderr, "fatal: invalid --color value: %q (must be one of: always, never, auto)\n", opts.color)
		return fmt.Errorf("invalid --color value: %q", opts.color)
	}

	noColor := noColorSet()
	stderrIsTerminal := isTerminal(os.Stderr.Fd())
	cfg := runConfig{
		stdoutColors:  newColorConfig(colorizeOutput(opts.color, isTerminal(os.Stdout.Fd()), noColor)),
		stderrColors:  newColorConfig(colorizeOutput(opts.color, stderrIsTerminal, noColor)),
		verbose:       opts.verbose,
		dryRun:        opts.dryRun,
		findMergedPRs: findMergedPRs,
		sshHosts:      make(map[string]string),
		ghHosts:       make(map[string]bool),
		report:        &syncReport{},
	}

	if err := checkGitRepo(); err != nil {
		printError(cfg.stderrColors, "fatal: Not a git repository")
		return err
	}

	excludes, err := getExcludePatterns(opts.exclude)
	if err != nil {
		printError(cfg.stderrColors, "fatal: %s", err.Error())
		return err
	}

	removeGiven := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "remove-worktrees" {
			removeGiven = true
		}
	})
	cfg.removeWorktrees, err = getRemoveWorktrees(opts.removeWorktrees, removeGiven)
	if err != nil {
		printError(cfg.stderrColors, "fatal: %s", err.Error())
		return err
	}

	remote, remotes, err := getMainRemote(opts.remote)
	if err != nil {
		printError(cfg.stderrColors, "fatal: %s", err.Error())
		return err
	}
	if err := checkRemoteName(remote.Name); err != nil {
		printError(cfg.stderrColors, "fatal: %s", err.Error())
		return err
	}

	currentBranch := ""
	if branch, err := getCurrentBranch(); err == nil {
		currentBranch = branch
	}

	branchToRemote, err := getBranchToRemoteMapping()
	if err != nil {
		printError(cfg.stderrColors, "Failed to read branch tracking config: %s", err.Error())
		return err
	}

	if err := fetchRemote(cfg, remote.Name, stderrIsTerminal); err != nil {
		printError(cfg.stderrColors, "Failed to fetch from %s: %s", remote.Name, err.Error())
		return err
	}

	// Remotes that local branches track, such as a fork's origin when the
	// main remote is upstream, are fetched too, so their branches can be
	// updated and their deleted branches detected. A failure here only
	// affects the branches tracking that remote: they are skipped.
	hadFailure := false
	fetched := map[string]bool{remote.Name: true}
	failed := make(map[string]bool)
	for _, r := range trackedRemotes(remotes, remote.Name, branchToRemote) {
		if err := fetchRemote(cfg, r, stderrIsTerminal); err != nil {
			printWarning(cfg, "couldn't fetch %s; skipping the branches that track it: %s", r, err.Error())
			failed[r] = true
			hadFailure = true
			continue
		}
		fetched[r] = true
	}

	// Determined after the fetch so a remote that was never fetched has its
	// remote-tracking refs, and refs pruned by the fetch are not trusted.
	defaultBranch, err := getDefaultBranch(remote)
	if err != nil {
		printError(cfg.stderrColors, "Failed to determine default branch for %s: %s", remote.Name, err.Error())
		return err
	}

	refs, err := readRefs(slices.Sorted(maps.Keys(fetched)))
	if err != nil {
		printError(cfg.stderrColors, "Failed to get local branches: %s", err.Error())
		return err
	}

	s := &syncer{
		runConfig:         cfg,
		remote:            remote,
		defaultBranch:     defaultBranch,
		fullDefaultBranch: fmt.Sprintf("refs/remotes/%s/%s", remote.Name, defaultBranch),
		fetched:           fetched,
		branchToRemote:    branchToRemote,
		remoteRefs:        refs.remoteRefs,
		currentBranch:     currentBranch,
	}
	for _, branch := range refs.branches {
		if pattern, ok := matchExclude(excludes, branch.name); ok {
			printVerboseNote(cfg, "skipping '%s' (excluded by '%s')", branch.name, pattern)
			continue
		}
		if failed[branchToRemote[branch.name]] {
			continue
		}
		if perr := s.processBranch(branch); perr != nil {
			hadFailure = true
		}
	}

	// Gone branches whose commits are not in the default branch are looked
	// up together, so the number of gh requests doesn't grow with them.
	if len(s.candidates) > 0 {
		matches := lookupMergedPRs(cfg, remote, defaultBranch, s.fullDefaultBranch, s.candidates)
		for _, c := range s.candidates {
			m := matches[c.branch.name]
			if m.outcome != prMerged {
				printWarning(cfg, "'%s' was deleted on %s, but %s; not deleted", c.branch.name, branchToRemote[c.branch.name], keptReason(c, m, defaultBranch))
				continue
			}
			if derr := s.deleteBranch(c.branch, fmt.Sprintf(", merged via #%d", m.number)); derr != nil {
				hadFailure = true
			}
		}
	}

	s.printWorktreeSkips()

	if hadFailure {
		return fmt.Errorf("one or more branches failed to sync")
	}
	// stdout lists only what changed, so scripts can test it for emptiness.
	// The message is for someone at a terminal, like fetch progress.
	if stderrIsTerminal && cfg.report.upToDate() {
		fmt.Fprintln(os.Stderr, "Already up to date.")
	}
	return nil
}

// usageText is printed by --help and after usage errors.
const usageText = `Usage: gh sync [options]

Options:
  --verbose
        verbose output
  --dry-run
        show what would be updated or deleted without changing branches
  --remove-worktrees
        remove the clean worktree of a branch to delete, then delete the branch
  --color string
        colorize output (always, never, auto) (default "auto")
  --remote name
        sync against this remote instead of the automatically chosen one
  --exclude glob
        skip local branches matching this glob (repeatable)
  --version
        print version and exit
`

func printUsage(w io.Writer) {
	// Like the other writes to stdout/stderr, a failed write has nowhere
	// better to be reported.
	_, _ = fmt.Fprint(w, usageText)
}

// stringList is a flag.Value that collects every occurrence of a repeatable
// flag.
type stringList []string

func (l *stringList) String() string { return strings.Join(*l, ",") }

func (l *stringList) Set(v string) error {
	*l = append(*l, v)
	return nil
}

// getExcludePatterns returns the branch exclude patterns: every
// gh-sync.exclude value from git config followed by the --exclude flags.
// Both sources add to the set; neither replaces the other. A pattern that
// path.Match cannot parse is an error, so a typo doesn't silently match
// nothing.
func getExcludePatterns(flags []string) ([]string, error) {
	var patterns []string
	output, err := gitOutput("config", "--get-all", "gh-sync.exclude")
	if err != nil && !isExitCode(err, 1) {
		return nil, fmt.Errorf("couldn't read gh-sync.exclude: %w", err)
	}
	for line := range strings.SplitSeq(string(output), "\n") {
		if p := strings.TrimSpace(line); p != "" {
			patterns = append(patterns, p)
		}
	}
	patterns = append(patterns, flags...)
	for _, p := range patterns {
		if _, err := path.Match(p, ""); err != nil {
			return nil, fmt.Errorf("invalid exclude pattern %q: %w", p, err)
		}
	}
	return patterns, nil
}

// getRemoveWorktrees returns whether worktrees may be removed: the
// --remove-worktrees flag when it was given, with either value, and otherwise
// the gh-sync.removeWorktrees git config, which defaults to false. A config
// value git can't read as a boolean is an error, so a typo doesn't silently
// leave the option off.
//
// The config is not read when the flag was given, so the flag also works as a
// way around a broken config value.
func getRemoveWorktrees(flagValue, flagGiven bool) (bool, error) {
	if flagGiven {
		return flagValue, nil
	}
	stdout, stderr, err := gitOutputC("config", "--type=bool", "--get", "gh-sync.removeWorktrees")
	if isExitCode(err, 1) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("couldn't read gh-sync.removeWorktrees: %s", gitReason(stderr, err))
	}
	return strings.TrimSpace(stdout) == "true", nil
}

// matchExclude returns the first pattern in patterns that matches branch.
// Patterns use path.Match syntax, so "*" does not cross a "/": "wip/*"
// matches "wip/foo" but not "wip/foo/bar".
func matchExclude(patterns []string, branch string) (string, bool) {
	for _, p := range patterns {
		// Patterns were validated by getExcludePatterns.
		if ok, _ := path.Match(p, branch); ok {
			return p, true
		}
	}
	return "", false
}
