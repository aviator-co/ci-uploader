package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"sync/atomic"
	"time"

	"github.com/aviator-co/ci-uploader/internal/capture"
	"github.com/aviator-co/ci-uploader/internal/upload"
	"github.com/spf13/cobra"
)

// Shell conventions, for a command that never ran.
const (
	exitNotExecutable = 126
	exitNotFound      = 127
)

func runCmd() *cobra.Command {
	var t target
	cmd := &cobra.Command{
		Use:   "run --check <name> [flags] -- <command> [args...]",
		Short: "Run a test command and upload its JUnit reports, and its output if it fails",
		Long: `Run a test command and upload its JUnit reports, and its output if it fails.

A signal to aviator-ci counts as a cancel and uploads nothing, so put a timeout
inside it: aviator-ci run ... -- timeout 30m make test`,
		Args: func(cmd *cobra.Command, args []string) error {
			if cmd.ArgsLenAtDash() != 0 || len(args) == 0 {
				return errors.New("run takes its flags, then -- and the command to run")
			}
			return nil
		},
		RunE: func(_ *cobra.Command, command []string) error {
			if t.check == "" {
				return errors.New("--check can't be empty")
			}
			if err := t.checkQuarantine(); err != nil {
				return err
			}
			return exitError(runRun(t, command))
		},
	}
	t.register(cmd.Flags())
	return cmd
}

func runRun(t target, command []string) int {
	tail := capture.NewTail(upload.LogTailBytes)
	// Truncated: some filesystems keep whole seconds, and a report written in
	// the same second must not read as stale.
	started := time.Now().Truncate(time.Second)
	code, stopped := execute(command, tail)
	if stopped {
		// The build was cancelled, not failed.
		warnf("stopped by a signal; not uploading")
		return code
	}
	switch {
	case code != 0:
		log, total := tail.Bytes()
		result := send(t, outcome{log: log, logSize: total, exitCode: code, started: started, appliesQuarantine: t.appliesTo(code)})
		return applyQuarantine(t, code, result)
	case len(t.junit) > 0:
		// Passing runs are half of what tells a flaky test from a broken one.
		send(t, outcome{exitCode: code, started: started})
	}
	return code
}

// execute runs command with stdout and stderr streamed through and copied into
// tail. It returns the exit code, and whether aviator-ci was signalled to stop.
func execute(command []string, tail io.Writer) (int, bool) {
	cmd := exec.Command(command[0], command[1:]...) //nolint:gosec,noctx // runs the user's own command, for as long as it takes
	cmd.Stdin = os.Stdin
	if sameFile(os.Stdout, os.Stderr) {
		// One writer gives the command one pipe for both, which keeps their
		// lines in order, as they would be without aviator-ci.
		w := io.MultiWriter(os.Stdout, tail)
		cmd.Stdout, cmd.Stderr = w, w
	} else {
		cmd.Stdout = io.MultiWriter(os.Stdout, tail)
		cmd.Stderr = io.MultiWriter(os.Stderr, tail)
	}
	// A background process the command left running can hold the output pipes
	// open; don't wait on it once the command itself has exited.
	cmd.WaitDelay = 10 * time.Second

	// Caught so aviator-ci outlives the command and reports its exit code, and
	// passed on for runners that signal only the process they started.
	signals := make(chan os.Signal, 4)
	signal.Notify(signals, forwardedSignals...)
	defer signal.Stop(signals)

	if err := cmd.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "aviator-ci: %v\n", err)
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
			return exitNotFound, false
		}
		return exitNotExecutable, false
	}
	var stopped atomic.Bool
	done := make(chan struct{})
	go func() {
		for {
			select {
			case sig := <-signals:
				stopped.Store(true)
				_ = cmd.Process.Signal(sig)
			case <-done:
				return
			}
		}
	}()
	err := cmd.Wait()
	close(done)

	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		// The output copy failed; the command itself still exited.
		warnf("%v", err)
	}
	return exitCode(cmd.ProcessState), stopped.Load()
}

func sameFile(a, b *os.File) bool {
	ai, err := a.Stat()
	if err != nil {
		return false
	}
	bi, err := b.Stat()
	return err == nil && os.SameFile(ai, bi)
}
