package cienv

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestRepoFromURL(t *testing.T) {
	for url, want := range map[string]string{
		"https://github.com/acme/app.git":         "acme/app",
		"https://github.com/acme/app":             "acme/app",
		"https://user@ghe.acme.com/acme/app.git/": "acme/app",
		"git@github.com:acme/app.git":             "acme/app",
		"ssh://git@github.com/acme/app.git":       "acme/app",
		"https://github.com/acme":                 "",
		"":                                        "",
	} {
		if got := RepoFromURL(url); got != want {
			t.Errorf("RepoFromURL(%q) = %q, want %q", url, got, want)
		}
	}
}

func TestDetect(t *testing.T) {
	sha := strings.Repeat("ab", 20)
	env := map[string]string{
		"GIT_URL":    "https://github.com/acme/app.git",
		"GIT_COMMIT": strings.ToUpper(sha),
		"BUILD_URL":  "https://jenkins/job/app/42/",
		"GIT_BRANCH": "origin/main",
	}
	b, err := Detect(Build{}, func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	if b != (Build{Repo: "acme/app", Commit: sha, BuildURL: "https://jenkins/job/app/42/", Branch: "main"}) {
		t.Errorf("Detect = %+v", b)
	}

	b, err = Detect(Build{Repo: "acme/other", Commit: sha}, func(k string) string { return env[k] })
	if err != nil || b.Repo != "acme/other" {
		t.Errorf("flags not preferred: %+v, %v", b, err)
	}

	env["JENKINS_URL"] = "https://jenkins/"
	env["STAGE_NAME"] = "py312"
	if b, _ := Detect(Build{}, func(k string) string { return env[k] }); b.Variant != "py312" {
		t.Errorf("Jenkins stage not the default variant: %q", b.Variant)
	}
	if b, _ := Detect(Build{Variant: "linux"}, func(k string) string { return env[k] }); b.Variant != "linux" {
		t.Errorf("--variant not preferred: %q", b.Variant)
	}

	t.Chdir(t.TempDir())
	if _, err := Detect(Build{Commit: sha}, func(string) string { return "" }); err == nil {
		t.Error("no repo should fail")
	}
	if _, err := Detect(Build{Repo: "acme/app", Commit: "abc123"}, func(string) string { return "" }); err == nil {
		t.Error("short sha should fail")
	}
}

func TestDetectGitHubActionsAndBuildkite(t *testing.T) {
	head, merge := strings.Repeat("ab", 20), strings.Repeat("cd", 20)
	event := filepath.Join(t.TempDir(), "event.json")
	if err := os.WriteFile(event, []byte(`{"pull_request":{"head":{"sha":"`+head+`"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	gh := map[string]string{
		"GITHUB_REPOSITORY": "acme/app",
		"GITHUB_REF":        "refs/pull/12/merge",
		"GITHUB_EVENT_PATH": event,
		"GITHUB_SHA":        merge,
		"GITHUB_SERVER_URL": "https://github.com",
		"GITHUB_RUN_ID":     "7",
		"GITHUB_ACTIONS":    "true",
	}
	b, err := Detect(Build{}, func(k string) string { return gh[k] })
	if err != nil {
		t.Fatal(err)
	}
	if b.Repo != "acme/app" || b.Commit != head || b.BuildURL != "https://github.com/acme/app/actions/runs/7" || !b.LogsOnGitHub {
		t.Errorf("GitHub Actions: %+v", b)
	}
	// pull_request_target runs on the base branch, so the event's head isn't checked out.
	gh["GITHUB_REF"] = "refs/heads/main"
	gh["GIT_COMMIT"] = merge
	if b, err := Detect(Build{}, func(k string) string { return gh[k] }); err != nil || b.Commit != merge {
		t.Errorf("used the PR head off a merge ref: %+v, %v", b, err)
	}

	bk := map[string]string{
		"BUILDKITE_REPO":                     "git@github.com:acme/app.git",
		"BUILDKITE_BUILD_URL":                "https://buildkite.com/acme/app/builds/9",
		"BUILDKITE_PULL_REQUEST_HEAD_COMMIT": head,
	}
	b, err = Detect(Build{}, func(k string) string { return bk[k] })
	if err != nil || b.Repo != "acme/app" || b.Commit != head || b.BuildURL != "https://buildkite.com/acme/app/builds/9" || b.LogsOnGitHub {
		t.Errorf("Buildkite: %+v, %v", b, err)
	}
}

func TestDetectJenkinsMergedPullRequest(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	run := func(committer string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...) //nolint:noctx // test fixture
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL="+committer)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("t@t", "init", "-q", "-b", "main")
	run("t@t", "commit", "-q", "--allow-empty", "-m", "base")
	run("t@t", "checkout", "-q", "-b", "pr")
	run("t@t", "commit", "-q", "--allow-empty", "-m", "pr")
	run("t@t", "checkout", "-q", "main")
	run("t@t", "commit", "-q", "--allow-empty", "-m", "target moved")
	run("t@t", "checkout", "-q", "pr")
	// A PR head that is itself a merge, as queue drafts can be.
	run("t@t", "merge", "-q", "--no-ff", "--no-edit", "main")
	prHead := run("t@t", "rev-parse", "HEAD")
	run("t@t", "checkout", "-q", "main")
	run("t@t", "commit", "-q", "--allow-empty", "-m", "target moved again")
	run("t@t", "checkout", "-q", "--detach", "pr")
	// Jenkins checks out the PR head and merges the target into it.
	run(jenkinsMergeCommitter, "merge", "-q", "--no-ff", "--no-edit", "main")
	merge := run("t@t", "rev-parse", "HEAD")

	env := map[string]string{"GIT_URL": "https://github.com/acme/app.git", "GIT_COMMIT": merge, "CHANGE_ID": "12"}
	b, err := Detect(Build{}, func(k string) string { return env[k] })
	if err != nil || b.Commit != prHead {
		t.Errorf("Jenkins merge: commit %s (%v), want the PR head %s", b.Commit, err, prHead)
	}

	run("t@t", "checkout", "-q", "--detach", prHead)
	env["GIT_COMMIT"] = prHead
	b, err = Detect(Build{}, func(k string) string { return env[k] })
	if err != nil || b.Commit != prHead {
		t.Errorf("PR head that is a merge: commit %s (%v), want %s", b.Commit, err, prHead)
	}

	delete(env, "CHANGE_ID")
	env["GIT_COMMIT"] = merge
	b, err = Detect(Build{}, func(k string) string { return env[k] })
	if err != nil || b.Commit != merge {
		t.Errorf("branch build: commit %s (%v), want GIT_COMMIT %s", b.Commit, err, merge)
	}
}

func TestDetectBranchPrefersThePullRequestBranch(t *testing.T) {
	env := map[string]string{"CHANGE_BRANCH": "feature", "BRANCH_NAME": "PR-12"}
	if got := detectBranch(func(k string) string { return env[k] }); got != "feature" {
		t.Errorf("detectBranch = %q", got)
	}
}

func TestDetectPullRequest(t *testing.T) {
	for _, tc := range []struct {
		env  map[string]string
		want int
	}{
		{map[string]string{"CHANGE_ID": "12"}, 12},
		{map[string]string{"GITHUB_REF": "refs/pull/34/merge"}, 34},
		{map[string]string{"GITHUB_REF": "refs/heads/main"}, 0},
		{map[string]string{"BUILDKITE_PULL_REQUEST": "false"}, 0},
		{map[string]string{"BUILDKITE_PULL_REQUEST": "56"}, 56},
		{map[string]string{"CIRCLE_PULL_REQUEST": "https://github.com/acme/app/pull/78"}, 78},
		{map[string]string{}, 0},
	} {
		if got := detectPullRequest(func(k string) string { return tc.env[k] }); got != tc.want {
			t.Errorf("detectPullRequest(%v) = %d, want %d", tc.env, got, tc.want)
		}
	}
}

func TestDetectRepoFromTheGitRemote(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, args := range [][]string{
		{"init", "-q"},
		{"remote", "add", "origin", "git@github.com:acme/app.git"},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil { //nolint:noctx // test fixture
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	sha := strings.Repeat("ab", 20)
	b, err := Detect(Build{Commit: sha}, func(string) string { return "" })
	if err != nil || b.Repo != "acme/app" {
		t.Errorf("Detect = %+v, %v", b, err)
	}
	env := map[string]string{"GITHUB_REPOSITORY": "acme/other"}
	if b, _ := Detect(Build{Commit: sha}, func(k string) string { return env[k] }); b.Repo != "acme/other" {
		t.Errorf("CI environment not preferred over the remote: %q", b.Repo)
	}
}
