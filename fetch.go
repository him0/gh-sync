package main

import (
	"bytes"
	"errors"
	"io"
	"iter"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

// maxFetchJobs limits how many remotes are fetched at once when git's
// fetch.parallel doesn't say.
const maxFetchJobs = 8

// fetchRemotes runs `git fetch --prune` for each of names, several at once
// when fetchJobs allows it, and yields every name with its result, in the
// order of names. While a result is handled, no fetch writes to stderr. When
// the caller stops early, the fetches already running are waited for, since
// killing git could leave lock files behind.
//
// A name checkRemoteName rejects is not passed to git.
func fetchRemotes(cfg runConfig, names []string, stderrIsTerminal bool) iter.Seq2[string, error] {
	return func(yield func(string, error) bool) {
		jobs := 1
		if len(names) > 1 {
			jobs = fetchJobs()
		}
		if jobs == 1 {
			for _, name := range names {
				if !yield(name, fetchRemote(cfg, name, stderrIsTerminal)) {
					return
				}
			}
			return
		}

		type fetch struct {
			name   string
			args   []string
			stderr *heldWriter
			err    error
			done   chan struct{}
		}
		fetches := make([]*fetch, len(names))
		for i, name := range names {
			f := &fetch{
				name:   name,
				args:   append(parallelFetchConfig(i == 0), fetchArgs(name)...),
				stderr: &heldWriter{w: os.Stderr},
				err:    checkRemoteName(name),
				done:   make(chan struct{}),
			}
			fetches[i] = f
			if f.err == nil {
				verboseLog(cfg, "git", f.args)
			}
		}

		go func() {
			slots := make(chan struct{}, jobs)
			for _, f := range fetches {
				if f.err != nil {
					close(f.done)
					continue
				}
				slots <- struct{}{}
				go func() {
					defer close(f.done)
					defer func() { <-slots }()
					if stderrIsTerminal {
						f.err = runGitTo(f.stderr, f.args...)
					} else {
						_, f.err = gitOutput(f.args...)
					}
				}()
			}
		}()
		defer func() {
			for _, f := range fetches {
				<-f.done
			}
		}()

		for _, f := range fetches {
			f.stderr.release()
			<-f.done
			if !yield(f.name, f.err) {
				return
			}
		}
	}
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
	if stderrIsTerminal {
		return runGitStderr(cfg, fetchArgs(name)...)
	}
	return runGitSilent(cfg, fetchArgs(name)...)
}

func fetchArgs(name string) []string {
	return []string{"fetch", "--prune", "--quiet", "--progress", name}
}

// parallelFetchConfig returns the git options that keep fetches running at
// the same time from failing on each other's locks. Remotes of one project
// usually share tags, so their fetches may create the same refs; git gives up
// on a locked ref after 0.1 seconds by default. The commit-graph, which
// fetch.writeCommitGraph turns on, is not waited for at all, so only the
// first fetch writes it.
func parallelFetchConfig(first bool) []string {
	config := []string{
		"-c", "core.filesRefLockTimeout=10000",
		"-c", "core.packedRefsTimeout=10000",
		"-c", "reftable.lockTimeout=10000",
	}
	if !first {
		config = append(config, "-c", "fetch.writeCommitGraph=false")
	}
	return config
}

// fetchJobs returns how many remotes to fetch at once: git's fetch.parallel
// when it is set to a positive number, so 1 turns parallel fetches off (they
// can ask for two passwords at once), and otherwise maxFetchJobs.
//
// It is 1 in a repository with submodules: each fetch may also fetch the
// submodules, and two fetches of the same submodule make one of them fail.
func fetchJobs() int {
	// On an error, git fetch reads the same config and reports it.
	output, _ := gitOutput("config", "--get-regexp", `^(fetch\.parallel|submodule\..*\.url)$`)
	jobs := maxFetchJobs
	for line := range strings.SplitSeq(string(output), "\n") {
		key, value, _ := strings.Cut(strings.TrimSpace(line), " ")
		switch {
		case strings.HasPrefix(key, "submodule."):
			return 1
		case key == "fetch.parallel":
			jobs = maxFetchJobs
			if n, err := strconv.Atoi(value); err == nil && n > 0 {
				jobs = n
			}
		}
	}
	return jobs
}

// runGitTo runs git with its stderr copied to w. Like runGitStderr, it
// returns git's bare exit status.
func runGitTo(w io.Writer, args ...string) error {
	cmd := exec.Command("git", args...)
	cmd.Stderr = w
	// A process git leaves running, such as an ssh ControlPersist master, can
	// keep stderr open long after git has exited.
	cmd.WaitDelay = time.Second
	if err := cmd.Run(); !errors.Is(err, exec.ErrWaitDelay) {
		return err
	}
	return nil
}

// heldWriter holds back what is written to it until release, then passes it
// and everything after it on to w. It keeps the progress of fetches running
// at the same time from overwriting each other.
type heldWriter struct {
	w io.Writer

	mu       sync.Mutex
	held     bytes.Buffer
	released bool
}

func (h *heldWriter) Write(p []byte) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.released {
		return h.w.Write(p)
	}
	return h.held.Write(p)
}

func (h *heldWriter) release() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.released = true
	// Like the other writes to stderr, a failed one has nowhere better to be
	// reported.
	_, _ = h.held.WriteTo(h.w)
}
