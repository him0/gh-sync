package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// waitForFile is shell code that waits until the file name exists in the
// repository's git directory, and fails after about 20 seconds.
func waitForFile(name string) string {
	return fmt.Sprintf(`i=0; while [ ! -e "$M/%s" ]; do i=$((i+1)); [ $i -lt 200 ] || exit 1; sleep 0.1; done; `, name)
}

// setUploadPack makes fetches from remote run script, shell code that can use
// $M as a directory for marker files, before the real git-upload-pack.
func (f *syncFixture) setUploadPack(remote, script string) {
	f.t.Helper()
	markers := filepath.ToSlash(filepath.Join(f.local, ".git"))
	f.localGit("config", "remote."+remote+".uploadpack", fmt.Sprintf("M='%s'; %s git-upload-pack", markers, script))
}

// TestRunFetchesRemotesInParallel checks that the remotes are fetched at the
// same time: each fetch here waits until the other one has started.
func TestRunFetchesRemotesInParallel(t *testing.T) {
	f := newSyncFixture(t)
	f.addForkRemote()
	f.pushForkBranch("topic", "topic-1")
	f.advanceOn("fork", "topic", "topic-2")
	f.advanceUpstream("main", "upstream-1")
	f.setUploadPack("origin", `: >"$M/origin-started"; `+waitForFile("fork-started"))
	f.setUploadPack("fork", `: >"$M/fork-started"; `+waitForFile("origin-started"))

	res := f.sync()
	if res.err != nil {
		t.Fatalf("run() error: %v", res.err)
	}
	f.assertBranchAt("main", f.sha(f.upstream, "main"))
	f.assertBranchAt("topic", f.sha(f.upstream, "topic"))
}

// TestRunFetchesSharedTagsInParallel checks that two fetches creating the same
// tag at the same time wait for each other, even when one holds the ref lock
// longer than git waits by default.
func TestRunFetchesSharedTagsInParallel(t *testing.T) {
	f := newSyncFixture(t)
	f.addForkRemote()
	f.pushForkBranch("topic", "topic-1")
	f.advanceUpstream("main", "upstream-1")
	f.upstreamGit("tag", "v1", "main")
	f.upstreamGit("push", "--quiet", "origin", "v1")
	f.upstreamGit("push", "--quiet", "fork", "main", "v1")
	// Runs while the locks are held. Git before 2.28 ignores it.
	hook := "#!/bin/sh\n[ \"$1\" = prepared ] && sleep 0.5\nexit 0\n"
	hooks := filepath.Join(f.local, ".git", "hooks")
	if err := os.MkdirAll(hooks, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hooks, "reference-transaction"), []byte(hook), 0o755); err != nil {
		t.Fatal(err)
	}

	res := f.sync()
	if res.err != nil {
		t.Fatalf("run() error: %v", res.err)
	}
	if got, want := f.sha(f.local, "v1"), f.sha(f.upstream, "v1"); got != want {
		t.Errorf("local tag v1 = %s, want %s", got, want)
	}
}

// TestFetchRemotesOrdersOutput checks that on a terminal the output of each
// fetch is shown together and in order, followed by its result, although the
// second fetch fails first.
func TestFetchRemotesOrdersOutput(t *testing.T) {
	f := newSyncFixture(t)
	f.addForkRemote()
	f.setUploadPack("origin", waitForFile("fork-failed")+`echo origin-output >&2; exit 1;`)
	f.setUploadPack("fork", `echo fork-output >&2; : >"$M/fork-failed"; exit 1;`)

	stderr := captureStderr(t, func() {
		for name, err := range fetchRemotes(runConfig{}, []string{"origin", "fork"}, true) {
			fmt.Fprintf(os.Stderr, "%s-result failed=%v\n", name, err != nil)
		}
	})
	var got []string
	for line := range strings.Lines(stderr) {
		if line = strings.TrimSpace(line); strings.HasPrefix(line, "origin-") || strings.HasPrefix(line, "fork-") {
			got = append(got, line)
		}
	}
	want := []string{"origin-output", "origin-result failed=true", "fork-output", "fork-result failed=true"}
	if !slices.Equal(got, want) {
		t.Errorf("output lines = %q, want %q; stderr:\n%s", got, want, stderr)
	}
}

// TestFetchRemotesWaitsWhenStopped checks that a caller stopping at the first
// result doesn't leave the other fetch running.
func TestFetchRemotesWaitsWhenStopped(t *testing.T) {
	f := newSyncFixture(t)
	f.addForkRemote()
	f.setUploadPack("origin", waitForFile("fork-started")+"exit 1;")
	f.setUploadPack("fork", `: >"$M/fork-started"; sleep 0.5; : >"$M/fork-finished";`)

	for name, err := range fetchRemotes(runConfig{}, []string{"origin", "fork"}, false) {
		if name != "origin" || err == nil {
			t.Errorf("first result = (%q, %v), want origin and an error", name, err)
		}
		break
	}
	if _, err := os.Stat(filepath.Join(f.local, ".git", "fork-finished")); err != nil {
		t.Errorf("the fork's fetch was not waited for: %v", err)
	}
}

func TestFetchJobs(t *testing.T) {
	tests := []struct {
		name   string
		config [][2]string
		want   int
	}{
		{"default", nil, maxFetchJobs},
		{"turned off", [][2]string{{"fetch.parallel", "1"}}, 1},
		{"set", [][2]string{{"fetch.parallel", "3"}}, 3},
		{"git's choice", [][2]string{{"fetch.parallel", "0"}}, maxFetchJobs},
		{"submodules", [][2]string{{"fetch.parallel", "3"}, {"submodule.lib/a.url", "https://example.com/a.git"}}, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Chdir(setupTestRepo(t))
			for _, kv := range tt.config {
				if err := runGitSilent(runConfig{}, "config", kv[0], kv[1]); err != nil {
					t.Fatal(err)
				}
			}
			if got := fetchJobs(); got != tt.want {
				t.Errorf("fetchJobs() = %d, want %d", got, tt.want)
			}
		})
	}
}
