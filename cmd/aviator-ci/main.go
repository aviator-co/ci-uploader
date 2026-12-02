// Command aviator-ci uploads CI test results to Aviator: a failed check's
// output, so its merge queue can tell flaky failures from real ones, and JUnit
// reports from every run, for flaky test detection.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"time"

	"github.com/aviator-co/ci-uploader/internal/api"
	"github.com/aviator-co/ci-uploader/internal/cienv"
	"github.com/aviator-co/ci-uploader/internal/quarantine"
	"github.com/aviator-co/ci-uploader/internal/upload"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// Version is set at release time.
var Version = "dev"

// The whole upload, so a slow API never holds up the build for long. A passing
// build only sends history, so it waits less.
const (
	uploadTimeout        = 2 * time.Minute
	passingUploadTimeout = 15 * time.Second
)

func main() {
	os.Exit(run(os.Args[1:]))
}

// run executes args and returns the exit code: the command's own, or 2 for a
// usage error.
func run(args []string) int {
	root := &cobra.Command{
		Use:   "aviator-ci",
		Short: "Upload CI test results to Aviator",
		Long: `Upload CI test results to Aviator.

Set AVIATOR_API_TOKEN to an Aviator API token. For self-hosted Aviator, set
AVIATOR_API_HOST to its URL.`,
		Version:           Version,
		SilenceErrors:     true,
		SilenceUsage:      true,
		CompletionOptions: cobra.CompletionOptions{DisableDefaultCmd: true},
		RunE: func(*cobra.Command, []string) error {
			return errors.New("a command is required")
		},
	}
	root.SetVersionTemplate("{{.Version}}\n")
	runC, uploadC := runCmd(), uploadCmd()
	root.AddCommand(runC, uploadC, versionCmd())
	root.SetArgs(args)
	cmd, err := root.ExecuteC()
	var code exitError
	switch {
	case errors.As(err, &code):
		return int(code)
	case err != nil:
		fmt.Fprintf(os.Stderr, "aviator-ci: %v\n", err)
		return 2
	case cmd == runC || cmd == uploadC:
		// --help: the build's result was never looked at.
		return 2
	}
	return 0
}

// exitError carries what run and upload exit with.
type exitError int

func (c exitError) Error() string { return fmt.Sprintf("exit code %d", int(c)) }

func versionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the version",
		Args:  cobra.NoArgs,
		Run:   func(*cobra.Command, []string) { fmt.Println(Version) },
	}
}

// target is what every command needs to know about the check.
type target struct {
	check      string
	junit      []string
	quarantine bool
	exitCodes  string
	// Parsed from exitCodes by checkQuarantine.
	codes []int
	build cienv.Build
}

func (t *target) register(fs *pflag.FlagSet) {
	fs.StringVar(&t.check, "check", "", "the check's name as it reports to GitHub, matching flaky_retry's retriable_checks (required)")
	fs.StringArrayVar(&t.junit, "junit", nil, "JUnit report files to upload, as a glob such as 'reports/**/*.xml' (repeatable); uploaded on success too, for flaky tests")
	fs.StringVar(&t.build.Variant, "variant", "", "splits a test's history by environment, such as 'linux'; at most 128 characters, no '|' (default: the Jenkins stage's name)")
	fs.BoolVar(&t.quarantine, "quarantine", false, "exit 0 when every failed test is quarantined in Aviator (needs --junit; wrap a single test runner, not a build tool or a fail-fast run)")
	fs.StringVar(&t.exitCodes, "quarantine-exit-codes", "1", "exit codes that mean tests failed, which --quarantine may turn into 0, comma-separated")
	fs.StringVar(&t.build.Branch, "branch", "", "the branch under test (default: from the CI environment, then git)")
	fs.IntVar(&t.build.PullRequest, "pull-request", 0, "the pull request number in a PR build (default: from the CI environment)")
	fs.StringVar(&t.build.Repo, "repo", "", "owner/name of the GitHub repository (default: from GIT_URL, BUILDKITE_REPO or GITHUB_REPOSITORY, then the git remote origin)")
	fs.StringVar(&t.build.Commit, "commit", "", "full SHA of the commit under test (default: the PR head in a Jenkins, GitHub Actions or Buildkite PR build, else GIT_COMMIT, then git HEAD)")
	fs.StringVar(&t.build.BuildURL, "build-url", "", "URL of this build (default: BUILD_URL, BUILDKITE_BUILD_URL or the GitHub Actions run)")
	_ = cobra.MarkFlagRequired(fs, "check")
}

func uploadCmd() *cobra.Command {
	var t target
	var logPath, startedAt string
	var code int
	cmd := &cobra.Command{
		Use:   "upload --check <name> --log <file> --exit-code <code> [flags]",
		Short: "Upload JUnit reports, and a log after a failed test command",
		Args:  cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			if t.check == "" {
				return errors.New("--check can't be empty")
			}
			// Without it a previous build's reports count against this commit.
			if len(t.junit) > 0 && startedAt == "" {
				return errors.New("--started-at is required with --junit")
			}
			return exitError(runUpload(t, logPath, code, startedAt))
		},
	}
	t.register(cmd.Flags())
	cmd.Flags().StringVar(&logPath, "log", "", "the failed command's output; not uploaded on GitHub Actions, where Aviator reads the job's log")
	cmd.Flags().IntVar(&code, "exit-code", 0, "the test command's exit code, which aviator-ci exits with unless --quarantine passes the build; 0 uploads only the JUnit reports (required)")
	cmd.Flags().StringVar(&startedAt, "started-at", "", "when the test command started, as Unix seconds or RFC 3339; reports older than this are left out (required with --junit)")
	// Any default would guess the build's result, and in a Jenkins post block a
	// wrong guess changes it.
	_ = cmd.MarkFlagRequired("exit-code")
	return cmd
}

func runUpload(t target, logPath string, exitCode int, startedAt string) int {
	if err := t.checkQuarantine(); err != nil {
		warnf("%v; keeping the exit code", err)
		t.quarantine = false
	}
	started, err := parseStartedAt(startedAt)
	if err != nil {
		warnf("--started-at: %v; treating the reports as incomplete", err)
	}
	if exitCode == 0 {
		if len(t.junit) > 0 {
			send(t, outcome{started: started})
		}
		return 0
	}
	var log []byte
	var size int64
	if logPath != "" {
		if log, size, err = upload.ReadTail(logPath); err != nil {
			warnf("could not read the log: %v", err)
		}
	}
	result := send(t, outcome{log: log, logSize: size, exitCode: failureCode(exitCode), started: started, appliesQuarantine: t.appliesTo(exitCode)})
	return applyQuarantine(t, exitCode, result)
}

func parseStartedAt(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339, s)
	if secs, perr := strconv.ParseInt(s, 10, 64); perr == nil {
		t, err = time.Unix(secs, 0), nil
	}
	if err == nil && t.After(time.Now()) {
		// Milliseconds read as seconds land here, and would make every report
		// look stale.
		return time.Time{}, fmt.Errorf("%q is in the future", s)
	}
	return t, err
}

// failureCode keeps a negative code, which no process exits with, from
// wrapping to something that reads as success.
func failureCode(code int) int {
	if code < 0 {
		return 1
	}
	return code
}

// outcome is what the test command did.
type outcome struct {
	log      []byte
	logSize  int64
	exitCode int
	// When the command started; zero when aviator-ci didn't run it.
	started time.Time
	// The build passes if every failed test is quarantined.
	appliesQuarantine bool
}

// send uploads whatever it can and only ever warns, so a problem here never
// changes the build's result.
func send(t target, r outcome) upload.Result {
	token := os.Getenv("AVIATOR_API_TOKEN")
	if token == "" {
		warnf("AVIATOR_API_TOKEN is not set; not uploading")
		return upload.Result{}
	}
	build, err := cienv.Detect(t.build, os.Getenv)
	if err != nil {
		warnf("%v; not uploading", err)
		return upload.Result{}
	}
	if build.LogsOnGitHub {
		r.log, r.logSize = nil, 0
	}
	var junit []string
	missing := false
	seen := map[string]bool{}
	for _, pattern := range t.junit {
		paths, err := upload.Glob(pattern)
		if err != nil {
			// Unreadable directories may hold a report; what did match still goes.
			warnf("--junit %q: %v", pattern, err)
			missing = true
		} else if len(paths) == 0 {
			warnf("--junit %q matched no reports", pattern)
			missing = true
		}
		for _, p := range paths {
			if !seen[p] {
				seen[p] = true
				junit = append(junit, p)
			}
		}
	}
	timeout := uploadTimeout
	if r.exitCode == 0 {
		timeout = passingUploadTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	client := api.New(os.Getenv("AVIATOR_API_HOST"), token, "aviator-ci/"+Version)
	result, err := upload.Run(ctx, client, upload.Request{
		Repo:              build.Repo,
		Commit:            build.Commit,
		Check:             t.check,
		BuildURL:          build.BuildURL,
		Branch:            build.Branch,
		PullRequest:       build.PullRequest,
		Variant:           build.Variant,
		ExitCode:          r.exitCode,
		Log:               r.log,
		LogSize:           r.logSize,
		JUnitPaths:        junit,
		JUnitMissing:      missing,
		Since:             r.started,
		Finished:          time.Now(),
		AppliesQuarantine: r.appliesQuarantine,
	}, infof)
	if err != nil {
		warnf("upload failed: %v", err)
	}
	return result
}

// appliesTo is whether quarantine can pass a build that exited with code, as
// given: a negative code never counts as a test failure.
func (t *target) appliesTo(code int) bool {
	return t.quarantine && slices.Contains(t.codes, code)
}

func (t *target) checkQuarantine() error {
	if !t.quarantine {
		return nil
	}
	if len(t.junit) == 0 {
		return errors.New("--quarantine needs --junit")
	}
	codes, err := quarantine.ParseExitCodes(t.exitCodes)
	if err != nil {
		return fmt.Errorf("--quarantine-exit-codes: %w", err)
	}
	t.codes = codes
	return nil
}

// applyQuarantine returns 0 when --quarantine is on and every failure is
// quarantined, and the failing exit code otherwise. It decides on code as
// given, so a negative one never counts as a test failure.
func applyQuarantine(t target, code int, result upload.Result) int {
	if !t.quarantine {
		return failureCode(code)
	}
	d := quarantine.Decide(code, t.codes, result.JUnitComplete, result.ReportsConfirmed, result.Failures, result.Quarantine)
	if d.Pass {
		infof("passing the build: %s", d.Reason)
		return 0
	}
	infof("keeping exit code %d: %s", failureCode(code), d.Reason)
	return failureCode(code)
}

func infof(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "aviator-ci: "+format+"\n", args...)
}

func warnf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "aviator-ci: warning: "+format+"\n", args...)
}
