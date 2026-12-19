package profile

import (
	"context"
	"os"
	"os/signal"
	"syscall"
	"time"
)

// RunCmdWithSignals executes `agy` with the specified profile environment,
// isolated in its own process group, and propagates termination signals
// (SIGINT, SIGTERM, SIGHUP) to prevent orphan processes.
func RunCmdWithSignals(ctx context.Context, profileDir string, args ...string) error {
	return RunCmdWithSignalsInDir(ctx, profileDir, "", args...)
}

// RunCmdWithSignalsInDir executes `agy` with the specified profile environment in a specific working directory,
// isolated in its own process group, and propagates termination signals.
func RunCmdWithSignalsInDir(ctx context.Context, profileDir, workingDir string, args ...string) error {
	_, err := RunCmdWithSwitchSignalsInDir(ctx, profileDir, workingDir, "", args...)
	return err
}

// RunCmdWithSwitchSignalsInDir executes `agy` like RunCmdWithSignalsInDir and additionally watches
// switchFile (when non-empty). When a valid SwitchRequest is written (e.g. by the UserPromptSubmit hook
// or `agys switch`), it gracefully terminates the child `agy` process and returns the request.
func RunCmdWithSwitchSignalsInDir(ctx context.Context, profileDir, workingDir, switchFile string, args ...string) (*SwitchRequest, error) {
	execCmd := BuildCmd(profileDir, args...)
	if workingDir != "" {
		if info, err := os.Stat(workingDir); err == nil && info.IsDir() {
			execCmd.Dir = workingDir
		}
	}
	if switchFile != "" {
		execCmd.Env = SanitizeAgyEnv(execCmd.Env, map[string]string{
			SwitchFileEnvVar: switchFile,
		})
	}

	setupProcessGroup(execCmd)

	sigCtx, stopSignal := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stopSignal()

	if err := execCmd.Start(); err != nil {
		return nil, err
	}

	done := make(chan error, 1)
	go func() {
		done <- execCmd.Wait()
	}()

	var switchCh <-chan *SwitchRequest
	stopWatch := make(chan struct{})
	defer close(stopWatch)

	if switchFile != "" {
		ch := make(chan *SwitchRequest, 1)
		switchCh = ch
		go func() {
			ticker := time.NewTicker(100 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-stopWatch:
					return
				case <-ticker.C:
					if req, err := ReadSwitchRequest(switchFile); err == nil && req != nil {
						select {
						case ch <- req:
						default:
						}
						return
					}
				}
			}
		}()
	}

	terminateAndWait := func() error {
		terminateProcessGroup(execCmd, syscall.SIGTERM)
		select {
		case err := <-done:
			return err
		case <-time.After(2 * time.Second):
			killProcessGroup(execCmd)
			return <-done
		}
	}

	select {
	case err := <-done:
		if switchFile != "" {
			if req, readErr := ReadSwitchRequest(switchFile); readErr == nil && req != nil {
				return req, err
			}
		}
		return nil, err

	case req := <-switchCh:
		return req, terminateAndWait()

	case <-sigCtx.Done():
		return nil, terminateAndWait()
	}
}
