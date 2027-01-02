package codex

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

var codexCredentialFileNames = []string{
	"auth.json",
	"config.toml",
}

// executeOnce captures one native Codex invocation.
// The caller is responsible for managing the returned stdoutPath, stderrPath, and artifactDir.
func executeOnce(ctx context.Context, opts Options) (Result, string, string, string, error) {
	requestedAPI := opts.API
	if err := opts.validate(); err != nil {
		return Result{}, "", "", "", err
	}
	if err := ensureExecutionPaths(opts); err != nil {
		return Result{}, "", "", "", err
	}
	activeOpts := opts

	artifactDir, err := os.MkdirTemp("", "codex-artifacts-*")
	if err != nil {
		return Result{}, "", "", "", fmt.Errorf("create artifacts dir: %w", err)
	}
	schemaPath, schemaCleanup, err := optionalSchemaFile(activeOpts.StructuredSchema)
	if err != nil {
		_ = os.RemoveAll(artifactDir)
		return Result{}, "", "", "", err
	}
	defer schemaCleanup()

	stdoutPath := opts.stdoutPath(artifactDir)
	stdoutFile, err := os.Create(stdoutPath)
	if err != nil {
		_ = os.RemoveAll(artifactDir)
		return Result{}, "", "", "", fmt.Errorf("create stdout capture: %w", err)
	}
	debugArtifactStat("stdout-create", stdoutPath)

	stderrPath := opts.stderrPath(artifactDir)
	stderrFile, err := os.Create(stderrPath)
	if err != nil {
		stdoutFile.Close()
		_ = os.RemoveAll(artifactDir)
		return Result{}, "", "", "", fmt.Errorf("create stderr capture: %w", err)
	}
	debugArtifactStat("stderr-create", stderrPath)

	// Keep durable CLI logs while exposing progress and diagnostics to the
	// parent runner during execution. Stdout remains the op's JSON protocol.
	var liveStderr io.Writer = io.MultiWriter(stderrFile, os.Stderr)
	if opts.providerWatch {
		liveStderr = stderrFile
	}
	collector := newOutputCollector(stdoutFile, liveStderr)
	if opts.providerWatch {
		collector.provider = newProviderObserver()
	}
	progress(ctx, "exec.start", map[string]any{"stdout_path": stdoutPath, "stderr_path": stderrPath, "idle_timeout": activeOpts.IdleTimeout.String()})

	started := false
	runErr := runCodexExec(ctx, activeOpts, requestedAPI, schemaPath, collector, func() {
		started = true
		if activeOpts.repairKind != "" {
			metricsFrom(ctx).add("codex_repair_attempts_total", "", map[string]string{"repair_kind": activeOpts.repairKind}, 1)
		}
	})
	exitCode := 0
	if runErr != nil {
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = -1
		}
	}
	progress(ctx, "exec.finished", map[string]any{"failed": runErr != nil})
	if sanitizeErr := sanitizeCodexHomeOutput(activeOpts); sanitizeErr != nil {
		if collector.provider != nil {
			collector.provider.uncertain = true
		}
		if runErr == nil {
			runErr = fmt.Errorf("sanitize codex home output: %w", sanitizeErr)
		} else {
			runErr = fmt.Errorf("%v; sanitize codex home output: %w", runErr, sanitizeErr)
		}
	}
	if closeErr := stdoutFile.Close(); closeErr != nil {
		if runErr == nil {
			runErr = fmt.Errorf("close stdout capture: %w", closeErr)
		}
	}
	if closeErr := stderrFile.Close(); closeErr != nil {
		if runErr == nil {
			runErr = fmt.Errorf("close stderr capture: %w", closeErr)
		}
	}

	parseRes, parseErr := parseJSONL(stdoutPath)
	result := parseRes.Result
	result.ExitCode = &exitCode
	if collector.provider != nil {
		result.failure, result.uncertain = collector.provider.finish()
		result.uncertain = result.uncertain || collector.captureFailed.Load()
		var stop *watchdogStop
		if errors.As(runErr, &stop) {
			result.failure.code = stop.code
			result.failure.retry = stop.code == "provider_transport"
		} else if errors.Is(runErr, exec.ErrWaitDelay) {
			result.failure = providerFailure{code: "codex_cleanup"}
		} else if errors.Is(runErr, exec.ErrNotFound) || errors.Is(runErr, os.ErrNotExist) || errors.Is(runErr, os.ErrPermission) {
			result.failure = providerFailure{code: "codex_cli_unavailable"}
		}
		if collector.captureFailed.Load() {
			result.failure = providerFailure{code: "codex_artifacts"}
		}
		if runErr == nil && result.Status == StatusCompleted && !result.uncertain {
			result.failure = providerFailure{}
		}
		if result.uncertain && result.Status == StatusCompleted {
			result.Status = StatusError
			result.ErrorMessage = "invalid Codex event stream"
		}
	}

	if runErr != nil {
		result.Status = StatusError
		if result.ErrorMessage == "" {
			result.ErrorMessage = runErr.Error()
		} else {
			result.ErrorMessage = fmt.Sprintf("%s; %v", result.ErrorMessage, runErr)
		}
	}

	if result.SessionID == "" {
		if parseRes.SessionID != "" {
			result.SessionID = parseRes.SessionID
		} else if activeOpts.SessionID != "" {
			result.SessionID = activeOpts.SessionID
		}
	}
	if parseErr != nil {
		result.Status = StatusError
		result.ErrorMessage = firstNonEmpty(result.ErrorMessage, parseErr.Error())
	}
	if started {
		metricsFrom(ctx).observeLaunch(activeOpts, result.Events, runErr == nil && parseErr == nil && ctx.Err() == nil && result.Status == StatusCompleted)
	}
	var failure *execFailure
	if opts.providerWatch && errors.As(runErr, &failure) {
		return result, stdoutPath, stderrPath, artifactDir, failure
	}
	return result, stdoutPath, stderrPath, artifactDir, parseErr
}

func runCodexExec(ctx context.Context, opts Options, requestedAPI *APIConfig, schemaPath string, collector *outputCollector, afterStart func()) error {
	if err := prepareDirectCodexHome(opts); err != nil {
		return fmt.Errorf("prepare codex home: %w", err)
	}
	progress(ctx, "exec.config", executionConfig(opts, requestedAPI))
	cmdArgs := buildCommand(opts, schemaPath)
	cmd := exec.Command(cmdArgs[0], cmdArgs[1:]...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	nullStdin, err := os.Open(os.DevNull)
	if err != nil {
		return fmt.Errorf("open null stdin: %w", err)
	}
	defer nullStdin.Close()
	cmd.Env = os.Environ()
	for k, v := range buildEnv(opts) {
		cmd.Env = append(cmd.Env, fmt.Sprintf("%s=%s", k, v))
	}
	cmd.Dir = opts.WorktreeRoot
	cmd.Stdin = nullStdin
	cmd.Stdout = collector.stdoutWriter()
	cmd.Stderr = collector.stderrWriter()
	if opts.providerWatch {
		if err := checkRetryAdmission(ctx); err != nil {
			return err
		}
	}
	return runCommandWithWatchdog(ctx, cmd, opts.IdleTimeout, collector, afterStart)
}

type watchdogStop struct{ code string }

func (stop *watchdogStop) Error() string { return stop.code }

func runCommandWithWatchdog(ctx context.Context, cmd *exec.Cmd, idleTimeout time.Duration, collector *outputCollector, afterStart ...func()) error {
	// A descendant can inherit stdout/stderr after the CLI exits. Bound Go's
	// pipe-copy wait even if that descendant escapes the process group.
	cmd.WaitDelay = 2 * time.Second
	var lastActivity atomic.Int64
	recordActivity := func() {
		lastActivity.Store(time.Now().UnixNano())
	}
	recordActivity()
	collector.onActivity = recordActivity

	if err := cmd.Start(); err != nil {
		return err
	}
	for _, callback := range afterStart {
		callback()
	}
	progress(ctx, "exec.running", map[string]any{"pid": cmd.Process.Pid})
	started := time.Now()
	heartbeat := time.NewTicker(30 * time.Second)
	defer heartbeat.Stop()

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()

	var idleTimer *time.Timer
	var idleC <-chan time.Time
	if idleTimeout > 0 {
		idleTimer = time.NewTimer(idleTimeout)
		defer idleTimer.Stop()
		idleC = idleTimer.C
	}
	var providerC <-chan time.Time
	var providerChanged <-chan struct{}
	var providerTimer *time.Timer
	refreshProviderTimer := func() {
		if collector.provider == nil {
			return
		}
		deadline, _ := collector.provider.deadline(started)
		if providerTimer != nil {
			providerTimer.Stop()
		}
		providerC = nil
		if !deadline.IsZero() {
			if providerTimer == nil {
				providerTimer = time.NewTimer(time.Until(deadline))
			} else {
				providerTimer.Reset(time.Until(deadline))
			}
			providerC = providerTimer.C
		}
	}
	if collector.provider != nil {
		providerChanged = collector.provider.changed
		refreshProviderTimer()
		defer func() {
			if providerTimer != nil {
				providerTimer.Stop()
			}
		}()
	}

	for {
		select {
		case <-heartbeat.C:
			progress(ctx, "exec.wait", map[string]any{
				"pid": cmd.Process.Pid, "elapsed_seconds": int(time.Since(started).Seconds()),
				"idle_seconds": int(time.Since(time.Unix(0, lastActivity.Load())).Seconds()),
				"stdout_bytes": collector.stdoutBytes.Load(), "stderr_bytes": collector.stderrBytes.Load(),
			})
		case err := <-waitCh:
			// Stop descendants before the caller snapshots durable state.
			if cleanupErr := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); collector.provider != nil && cleanupErr != nil && !errors.Is(cleanupErr, syscall.ESRCH) {
				return &watchdogStop{code: "codex_cleanup"}
			}
			return err
		case <-ctx.Done():
			terminateProcessGroup(cmd)
			<-waitCh
			return fmt.Errorf("codex execution canceled: %w", ctx.Err())
		case <-idleC:
			elapsed := time.Since(time.Unix(0, lastActivity.Load()))
			if elapsed >= idleTimeout {
				terminateProcessGroup(cmd)
				<-waitCh
				if collector.provider != nil {
					return &watchdogStop{code: "codex_idle_timeout"}
				}
				return fmt.Errorf("codex execution idle timeout after %s without stdout/stderr activity", idleTimeout)
			}
			idleTimer.Reset(idleTimeout - elapsed)
		case <-providerChanged:
			refreshProviderTimer()
		case <-providerC:
			deadline, code := collector.provider.deadline(started)
			if !deadline.IsZero() && !time.Now().Before(deadline) {
				cleanupErr := terminateProcessGroup(cmd)
				waitErr := <-waitCh
				if cleanupErr != nil || errors.Is(waitErr, exec.ErrWaitDelay) {
					return &watchdogStop{code: "codex_cleanup"}
				}
				return &watchdogStop{code: code}
			}
			refreshProviderTimer()
		}
	}
}

func terminateProcessGroup(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	pid := cmd.Process.Pid
	if pid <= 0 {
		return nil
	}
	if err := syscall.Kill(-pid, syscall.SIGTERM); err == nil {
		time.Sleep(100 * time.Millisecond)
	}
	err := syscall.Kill(-pid, syscall.SIGKILL)
	_ = cmd.Process.Kill()
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}

func writeSchemaTempFile(schema []byte) (string, func(), error) {
	file, err := os.CreateTemp("", "codex-schema-*.json")
	if err != nil {
		return "", nil, fmt.Errorf("create schema temp file: %w", err)
	}
	if _, err := file.Write(schema); err != nil {
		_ = file.Close()
		_ = os.Remove(file.Name())
		return "", nil, fmt.Errorf("write schema: %w", err)
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(file.Name())
		return "", nil, fmt.Errorf("close schema file: %w", err)
	}
	cleanup := func() {
		_ = os.Remove(file.Name())
	}
	return file.Name(), cleanup, nil
}

func ensureExecutionPaths(opts Options) error {
	if err := os.MkdirAll(opts.WorktreeRoot, 0o755); err != nil {
		return fmt.Errorf("create worktree path: %w", err)
	}
	if err := os.MkdirAll(opts.ArtifactInbox, 0o755); err != nil {
		return fmt.Errorf("create inbox path: %w", err)
	}
	if err := os.MkdirAll(opts.ArtifactOutbox, 0o755); err != nil {
		return fmt.Errorf("create outbox path: %w", err)
	}
	if err := os.MkdirAll(opts.CodexHome, 0o755); err != nil {
		return fmt.Errorf("create codex home path: %w", err)
	}
	return nil
}

func sanitizeCodexHomeOutput(opts Options) error {
	return removeSensitiveCodexFiles(opts.CodexHome)
}

func removeSensitiveCodexFiles(codexHomeDir string) error {
	for _, name := range codexCredentialFileNames {
		targetPath := filepath.Join(codexHomeDir, name)
		if err := os.Remove(targetPath); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove sensitive codex file %q: %w", targetPath, err)
		}
	}
	return nil
}

func prepareDirectCodexHome(opts Options) error {
	if err := ensureCodexHomeExists(opts.CodexHome); err != nil {
		return err
	}
	if err := installSkillSourcesIfExists(opts); err != nil {
		return err
	}
	// External providers own authentication. Do not import subscription tokens
	// or host configuration that could select another provider or login method.
	if opts.API == nil {
		if err := seedCodexCredentialsIfNeeded(opts.HostCodexHome, opts.CodexHome); err != nil {
			return err
		}
	}
	return nil
}

func installSkillSourcesIfExists(opts Options) error {
	targetDir := opts.codexHomeSkillsPath()
	if err := os.RemoveAll(targetDir); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("reset codex skills %q: %w", targetDir, err)
	}
	for _, sourceDir := range opts.skillSourceDirs() {
		if err := copyDirContentsIfExists(sourceDir, targetDir, opts.localSkills); err != nil {
			return err
		}
	}
	if err := opts.localSkills.install(targetDir); err != nil {
		return fmt.Errorf("install skill_dirs: %w", err)
	}
	return nil
}

func ensureCodexHomeExists(codexHomeDir string) error {
	if err := os.MkdirAll(codexHomeDir, 0o755); err != nil {
		return fmt.Errorf("create codex home %q: %w", codexHomeDir, err)
	}
	return nil
}

func copyDirContentsIfExists(sourceDir, targetDir string, linkedSkills localSkillSources) error {
	if filepath.Clean(sourceDir) == filepath.Clean(targetDir) {
		return nil
	}
	info, err := os.Stat(sourceDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("stat inbox codex home %q: %w", sourceDir, err)
	}
	if !info.IsDir() {
		return nil
	}
	return copyDirContentsExcept(sourceDir, targetDir, linkedSkills)
}

func copyDirContents(sourceDir string, targetDir string) error {
	return copyDirContentsExcept(sourceDir, targetDir, nil)
}

func copyDirContentsExcept(sourceDir, targetDir string, linkedSkills localSkillSources) error {
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return fmt.Errorf("create target directory %q: %w", targetDir, err)
	}
	entries, err := os.ReadDir(sourceDir)
	if err != nil {
		return fmt.Errorf("read directory %q: %w", sourceDir, err)
	}
	for _, entry := range entries {
		if _, linked := linkedSkills[entry.Name()]; linked {
			continue
		}
		sourcePath := filepath.Join(sourceDir, entry.Name())
		targetPath := filepath.Join(targetDir, entry.Name())
		if entry.Type()&os.ModeSymlink != 0 {
			continue
		}

		info, err := entry.Info()
		if err != nil {
			return fmt.Errorf("stat source path %q: %w", sourcePath, err)
		}

		if info.IsDir() {
			if err := copyDirContents(sourcePath, targetPath); err != nil {
				return err
			}
			continue
		}

		if !info.Mode().IsRegular() {
			continue
		}
		if err := copyRegularFile(sourcePath, targetPath, info.Mode().Perm()); err != nil {
			return err
		}
	}
	return nil
}

func seedCodexCredentialsIfNeeded(sourceHomeDir string, targetHomeDir string) error {
	sourceHomeDir = strings.TrimSpace(sourceHomeDir)
	if sourceHomeDir == "" {
		return nil
	}
	info, err := os.Stat(sourceHomeDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("stat host codex home %q: %w", sourceHomeDir, err)
	}
	if !info.IsDir() {
		return nil
	}
	if err := os.MkdirAll(targetHomeDir, 0o755); err != nil {
		return fmt.Errorf("create codex home %q: %w", targetHomeDir, err)
	}

	for _, name := range codexCredentialFileNames {
		sourcePath := filepath.Join(sourceHomeDir, name)
		targetPath := filepath.Join(targetHomeDir, name)
		if _, err := os.Stat(targetPath); err == nil {
			continue
		}

		sourceInfo, err := os.Stat(sourcePath)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return fmt.Errorf("stat credential source %q: %w", sourcePath, err)
		}
		if !sourceInfo.Mode().IsRegular() {
			continue
		}
		if err := copyRegularFile(sourcePath, targetPath, sourceInfo.Mode().Perm()); err != nil {
			return err
		}
	}
	return nil
}

func copyRegularFile(sourcePath string, targetPath string, mode os.FileMode) error {
	sourceFile, err := os.Open(sourcePath)
	if err != nil {
		return fmt.Errorf("open source file %q: %w", sourcePath, err)
	}
	defer sourceFile.Close()

	if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
		return fmt.Errorf("create target parent %q: %w", filepath.Dir(targetPath), err)
	}
	if mode == 0 {
		mode = 0o644
	}
	targetFile, err := os.OpenFile(targetPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		return fmt.Errorf("open target file %q: %w", targetPath, err)
	}
	defer targetFile.Close()

	if _, err := io.Copy(targetFile, sourceFile); err != nil {
		return fmt.Errorf("copy %q to %q: %w", sourcePath, targetPath, err)
	}
	return nil
}
