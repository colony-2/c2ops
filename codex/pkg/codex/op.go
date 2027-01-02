package codex

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"time"

	"github.com/colony-2/c2ops/codex/pkg/checkpoint"
)

// ExecOpInput defines the codex.exec command input.
type ExecOpInput struct {
	Instructions       string             `json:"instructions,omitempty"`
	InstructionsFile   *ArtifactFileInput `json:"instructions_file,omitempty"`
	PromptPrefixFile   *ArtifactFileInput `json:"prompt_prefix_file,omitempty"`
	Output             ResponseOutputSpec `json:"output,omitempty"`
	Prompt             string             `json:"prompt" validate:"required"`
	Session            *SessionInput      `json:"session,omitempty"`
	Model              string             `json:"model,omitempty"`
	ReasoningEffort    string             `json:"reasoning_effort,omitempty"`
	API                *APIConfig         `json:"api,omitempty"`
	Env                map[string]string  `json:"env,omitempty"`
	Skills             []string           `json:"skills,omitempty"`
	SkillDirs          []string           `json:"skill_dirs,omitempty"`
	ReturnOn           []string           `json:"return_on,omitempty"`
	StatusContract     StatusContractRef  `json:"status_contract,omitempty"`
	IdleTimeout        string             `json:"idle_timeout,omitempty"`
	WorkdirPath        string             `json:"workdir_path,omitempty" default:"{{ context.environment.op.workdir }}"`
	WorktreePath       string             `json:"worktree_path" default:"{{ context.environment.op.worktree_path }}" validate:"required"`
	ArtifactInboxPath  string             `json:"artifact_inbox_path,omitempty" default:"{{ context.environment.op.inbox }}"`
	ArtifactOutboxPath string             `json:"artifact_outbox_path,omitempty" default:"{{ context.environment.op.outbox }}"`

	execution    *sessionExecution
	promptPrefix string
	repairKind   string
	localSkills  localSkillSources
}

// ExecOpOutput exposes native Codex data alongside host-managed session metadata.
type ExecOpOutput struct {
	NativeOutput
	Session         *checkpoint.Marker          `json:"session,omitempty"`
	Objects         map[string]checkpoint.Draft `json:"-"`
	Status          string                      `json:"status"`
	SessionID       string                      `json:"sessionId"`
	ErrorMessage    string                      `json:"errorMessage,omitempty"`
	SkillsInstalled []string                    `json:"skills_installed,omitempty"`
	// Workflow is populated only when an explicit status artifact is requested.
	Workflow  *ExecOutcome `json:"workflow,omitempty"`
	Outcome   ExecOutcome  `json:"-"`
	failure   providerFailure
	uncertain bool
}

type StatusContractRef struct {
	Path string `json:"path,omitempty"`
}

type ExecOutcome struct {
	Summary    ExecOutcomeSummary    `json:"summary"`
	Skill      ExecOutcomeSkill      `json:"skill"`
	Checkpoint ExecOutcomeCheckpoint `json:"checkpoint"`
	Routing    ExecOutcomeRouting    `json:"routing"`
}

type ExecOutcomeSummary struct {
	Human  string `json:"human,omitempty"`
	Reason string `json:"reason,omitempty"`
}

type ExecOutcomeSkill struct {
	NextCandidate string `json:"nextCandidate,omitempty"`
}

type ExecOutcomeCheckpoint struct {
	Status          string                       `json:"status,omitempty"`
	Scope           string                       `json:"scope,omitempty"`
	BlockingSkill   string                       `json:"blockingSkill,omitempty"`
	Stack           []ExecOutcomeCheckpointFrame `json:"stack"`
	StatusArtifact  string                       `json:"statusArtifact,omitempty"`
	ReturnTriggered bool                         `json:"returnTriggered"`
	ReturnReason    string                       `json:"returnReason,omitempty"`
	ContractErrors  []string                     `json:"contractErrors"`
}

type ExecOutcomeCheckpointFrame struct {
	Skill string `json:"skill"`
	Scope string `json:"scope"`
}

type ExecOutcomeRouting struct {
	NextAction string `json:"nextAction,omitempty"`
}

type execRunPaths struct {
	Workdir  string
	Worktree string
	Inbox    string
	Outbox   string
}

// executeLibrary is replaceable for tests.
var executeLibrary = Execute

// Run executes codex.exec via explicit inputs.
func Run(actx context.Context, input ExecOpInput) (result ExecOpOutput, retErr error) {
	paths, err := normalizeExecRunPaths(input)
	if err != nil {
		return ExecOpOutput{}, writeExecFailure(actx, err, "", retryResume{}, result, "")
	}
	resume, err := readRetryResume()
	checkpointName := ""
	defer func() {
		if retErr != nil {
			retErr = writeExecFailure(actx, retErr, paths.Outbox, resume, result, checkpointName)
		}
	}()
	if err != nil {
		return ExecOpOutput{}, err
	}
	actx = context.WithValue(actx, retryKey{}, resume)
	if err := checkRetryAdmission(actx); err != nil {
		return ExecOpOutput{}, err
	}
	var marker retryMarker
	if resume.Mode == "persist" {
		input.Session, marker, err = restoreRetry(paths.Outbox, resume.CheckpointID)
		if err != nil {
			return ExecOpOutput{}, withCause(failureAt("codex_checkpoint", "retry_restore"), err)
		}
		checkpointName = filepath.ToSlash(filepath.Join(retryDir, retryMarkerName))
		input.Prompt = continuePrompt
		input.PromptPrefixFile = nil
	} else {
		if requireManagedRetention(actx) && input.Session != nil && !canRetainFailedArtifacts() {
			return ExecOpOutput{}, failureAt("provider_retry_unsupported", "setup")
		}
		if _, err := os.Lstat(filepath.Join(paths.Outbox, retryDir)); !os.IsNotExist(err) {
			return ExecOpOutput{}, failureAt("codex_retry_state", "retry_admission")
		}
	}
	if err := resolveArtifactTextInputs(&input, paths.Workdir); err != nil {
		failure := failureAt("codex_input", "setup")
		failure.Message = err.Error()
		return ExecOpOutput{}, withCause(failure, err)
	}
	input.localSkills, err = resolveLocalSkillSources(paths.Workdir, input.SkillDirs)
	if err != nil {
		failure := failureAt("codex_input", "setup")
		failure.Message = err.Error()
		return ExecOpOutput{}, withCause(failure, err)
	}
	actx, closeProgress, err := withProgressMode(actx, paths.Outbox, true)
	if err != nil {
		return ExecOpOutput{}, err
	}
	defer closeProgress()
	defer func() { progress(actx, "invocation.end", map[string]any{"failed": retErr != nil}) }()
	startup, endStartup := context.WithTimeout(actx, providerStartupTimeout)
	state, err := prepareSession(startup, input.Session, paths, input.Env)
	startupErr := startup.Err()
	endStartup()
	if err != nil {
		if errors.Is(startupErr, context.DeadlineExceeded) && actx.Err() == nil {
			return ExecOpOutput{}, withCause(failureAt("codex_startup_timeout", "startup"), err)
		}
		return ExecOpOutput{}, err
	}
	defer state.close()
	state.ctx, state.retryMarker, state.logsWritten = actx, marker, resume.Mode == "persist"
	baseline, err := snapshotRollout(state.home, state.id)
	if err != nil {
		return ExecOpOutput{}, withCause(failureAt("codex_checkpoint", "setup"), err)
	}
	input.execution = state
	output, err := runCodexActivity(actx, input)
	if err != nil {
		if output.failure.retry {
			failedAt := time.Now()
			id, retryErr := safeRetryCheckpoint(actx, state, paths.Outbox, resume, baseline, output)
			checkpointName = ""
			if id != "" {
				checkpointName = filepath.ToSlash(filepath.Join(retryDir, retryMarkerName))
			}
			if retryErr == nil {
				var control *RetryControl
				control, retryErr = makeRetryControl(actx, output.failure, resume, id, failedAt)
				if retryErr == nil {
					return output, control
				}
			}
			var failure *execFailure
			if errors.As(retryErr, &failure) {
				failure.Status = output.failure.status
				failure.ProviderCode = output.failure.code
				if cause := transientSummary[output.failure.code]; cause != "" {
					failure.Message = cause + " " + failure.Message
				}
			}
			return output, retryErr
		}
		return output, err
	}
	if ctxErr := actx.Err(); ctxErr != nil {
		return output, ctxErr
	}
	output.Session, output.Objects, err = state.publish()
	if err != nil {
		return output, withCause(failureAt("codex_checkpoint", "publish"), err)
	}
	if resume.Mode == "persist" {
		if err := os.RemoveAll(filepath.Join(paths.Outbox, retryDir)); err != nil {
			output.Session, output.Objects = nil, nil
			return output, withCause(failureAt("codex_checkpoint", "publish"), err)
		}
		checkpointName = ""
	}
	return output, nil
}

func safeRetryCheckpoint(ctx context.Context, state *sessionExecution, outbox string, resume retryResume, baseline rolloutBaseline, output ExecOpOutput) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if output.uncertain || (state.id != "" && output.SessionID != state.id) {
		return "", failureAt("codex_checkpoint", "retry_checkpoint")
	}
	trace, err := observeRetryTrace(output, output.SessionID)
	if err != nil {
		return "", withCause(failureAt("codex_checkpoint", "retry_checkpoint"), err)
	}
	meaningful := len(trace.items) != 0 || trace.completedTurns != 0 || output.OutputRepairAttempts > state.retryMarker.Repairs
	if !meaningful {
		if err := verifyNoRolloutProgress(state.home, output.SessionID, baseline, trace); err != nil {
			return "", withCause(failureAt("codex_checkpoint", "retry_checkpoint"), err)
		}
		if resume.Mode == "persist" {
			if _, _, err := restoreRetry(outbox, resume.CheckpointID); err != nil {
				return "", withCause(failureAt("codex_checkpoint", "retry_checkpoint"), err)
			}
			return resume.CheckpointID, nil
		}
		return "", nil
	}
	if output.SessionID == "" {
		return "", failureAt("codex_checkpoint", "retry_checkpoint")
	}
	if requireManagedRetention(ctx) && !canRetainFailedArtifacts() {
		return "", failureAt("provider_retry_unsupported", "retry_checkpoint")
	}
	id, err := stageRetry(state, outbox, output.SessionID, baseline, output, trace)
	if err != nil {
		return "", withCause(failureAt("codex_checkpoint", "retry_checkpoint"), err)
	}
	return id, nil
}

func verifyNoRolloutProgress(home, thread string, baseline rolloutBaseline, trace retryTrace) error {
	if thread != "" {
		_, err := proveProgress(home, thread, baseline, trace)
		if err == nil || baseline.path != "" {
			return err
		}
	}
	for _, name := range []string{"sessions", "archived_sessions"} {
		root := filepath.Join(home, name)
		if _, err := os.Lstat(root); os.IsNotExist(err) {
			continue
		}
		if err := filepath.WalkDir(root, func(_ string, entry os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !entry.IsDir() {
				return fmt.Errorf("cannot establish that the initial rollout is empty")
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

func runCodexActivity(actx context.Context, input ExecOpInput) (ExecOpOutput, error) {
	prompt := strings.TrimSpace(input.Prompt)
	if prompt == "" {
		return ExecOpOutput{}, fmt.Errorf("prompt is required")
	}

	paths, err := normalizeExecRunPaths(input)
	if err != nil {
		return ExecOpOutput{}, err
	}
	configuredSkillDirs, skillsInstalled, skillSourcesCleanup, err := prepareConfiguredSkillSources(actx, input, paths.Workdir)
	if err != nil {
		return ExecOpOutput{}, err
	}
	if skillSourcesCleanup != nil {
		defer func() {
			_ = skillSourcesCleanup()
		}()
	}
	return runCodexActivityPrepared(actx, input, prompt, paths, configuredSkillDirs, skillsInstalled)
}

func normalizeExecRunPaths(input ExecOpInput) (execRunPaths, error) {
	worktree := strings.TrimSpace(input.WorktreePath)
	if worktree == "" {
		return execRunPaths{}, fmt.Errorf("worktree_path is required")
	}
	workdir := strings.TrimSpace(input.WorkdirPath)
	if workdir == "" {
		workdir = worktree
	}
	inbox := strings.TrimSpace(input.ArtifactInboxPath)
	if inbox == "" {
		inbox = filepath.Join(workdir, "inbox")
	}
	outbox := strings.TrimSpace(input.ArtifactOutboxPath)
	if outbox == "" {
		outbox = filepath.Join(workdir, "outbox")
	}
	return execRunPaths{
		Workdir:  workdir,
		Worktree: worktree,
		Inbox:    inbox,
		Outbox:   outbox,
	}, nil
}

func runCodexActivityPrepared(
	actx context.Context,
	input ExecOpInput,
	prompt string,
	paths execRunPaths,
	configuredSkillDirs []string,
	skillsInstalled []string,
) (ExecOpOutput, error) {
	skillCfg, err := prepareSkillExecutionConfig(input)
	if err != nil {
		return ExecOpOutput{}, err
	}
	promptForExec := renderSkillPrompt(composePrompt(input.promptPrefix, prompt), skillCfg)
	if input.execution.retryMarker.Version == 1 {
		promptForExec = continuePrompt
	}
	idleTimeout, err := parseDurationInput("idle_timeout", input.IdleTimeout, 0)
	if err != nil {
		return ExecOpOutput{}, err
	}

	providerWatch := actx.Value(retryKey{}) != nil
	opts := Options{
		Prompt:              promptForExec,
		Instructions:        input.Instructions,
		StructuredSchema:    input.Output.Schema,
		MaxRepairAttempts:   input.Output.MaxRepairAttempts,
		CodexHome:           input.execution.home,
		SessionID:           input.execution.id,
		metricsRuntime:      input.execution.runtimeVersion,
		repairKind:          input.repairKind,
		Model:               strings.TrimSpace(input.Model),
		ReasoningEffort:     input.ReasoningEffort,
		API:                 input.API,
		ExtraEnv:            input.Env,
		IdleTimeout:         idleTimeout,
		WorkDirRoot:         paths.Workdir,
		WorktreeRoot:        paths.Worktree,
		ArtifactInbox:       paths.Inbox,
		ArtifactOutbox:      paths.Outbox,
		ConfiguredSkillDirs: configuredSkillDirs,
		localSkills:         input.localSkills,
		providerWatch:       providerWatch,
		retrySchemaMode:     input.execution.retryMarker.SchemaMode,
		retryRepairs:        input.execution.retryMarker.Repairs,
	}
	if input.PromptPrefixFile != nil {
		opts.schemaFallbackPrompt = renderSkillPrompt(prompt, skillCfg)
	}

	result, stdoutPath, stderrPath, artifactDir, executeErr := executeLibrary(actx, opts)
	debugArtifactf("stdout=%q stderr=%q artifact_dir=%q err=%v", stdoutPath, stderrPath, artifactDir, executeErr)
	defer cleanupArtifacts(stdoutPath, stderrPath, artifactDir)
	if input.execution.logsWritten {
		if err := appendExecutionLogs(filepath.Join(paths.Outbox, "stdout.jsonl"), filepath.Join(paths.Outbox, "stderr.txt"), stdoutPath, stderrPath); err != nil {
			return ExecOpOutput{}, withCause(failureAt("codex_artifacts", "execution"), err)
		}
	} else {
		if err := writeOutputArtifacts(paths.Outbox, stdoutPath, stderrPath); err != nil {
			return ExecOpOutput{}, withCause(failureAt("codex_artifacts", "execution"), err)
		}
		input.execution.logsWritten = true
	}

	outcome := buildExecOutcome(result, skillCfg, paths.Outbox)
	output := ExecOpOutput{
		NativeOutput: result.NativeOutput,
		Status:       string(result.Status), SessionID: result.SessionID,
		ErrorMessage: result.ErrorMessage,
		Outcome:      outcome, SkillsInstalled: copyStrings(skillsInstalled),
		failure: result.failure, uncertain: result.uncertain,
	}
	if skillCfg.StatusContractPath != "" {
		output.Workflow = &outcome
	}

	if executeErr != nil {
		output.Status = string(StatusError)
		output.ErrorMessage = firstNonEmpty(output.ErrorMessage, executeErr.Error())
		if !providerWatch {
			return output, fmt.Errorf("codex execution error: %w", executeErr)
		}
		output.failure.retry = false
		var failure *execFailure
		if errors.As(executeErr, &failure) || actx.Err() != nil {
			return output, executeErr
		}
		code := "codex_protocol"
		if len(result.Events) == 0 && stdoutPath == "" {
			code = "codex_input"
		}
		return output, withCause(failureAt(code, "execution"), executeErr)
	}
	if result.Status == StatusError {
		msg := strings.TrimSpace(result.ErrorMessage)
		if msg == "" {
			msg = "codex reported an error"
		}
		if !providerWatch {
			return output, fmt.Errorf("codex error: %s", msg)
		}
		code := firstNonEmpty(result.failure.code, "codex_protocol")
		if len(result.OutputSchemaErrors) != 0 && result.failure.code == "" {
			code = "codex_schema"
		}
		if result.failure.retry {
			code = "provider_retry_unsupported"
		}
		failure := failureAt(code, "execution")
		failure.Status = result.failure.status
		return output, withCause(failure, errors.New(msg))
	}
	if result.SessionID == "" {
		if !providerWatch {
			return output, fmt.Errorf("Codex returned no session ID")
		}
		return output, failureAt("codex_protocol", "execution")
	}
	if input.execution.id != "" && input.execution.id != result.SessionID {
		if !providerWatch {
			return output, fmt.Errorf("Codex resumed a different session")
		}
		return output, failureAt("codex_checkpoint", "execution")
	}
	input.execution.id = result.SessionID
	return output, nil
}

func debugArtifactf(format string, args ...interface{}) {
}

func debugArtifactStat(label, path string) {
}

func parseDurationInput(label string, raw string, defaultValue time.Duration) (time.Duration, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return defaultValue, nil
	}
	value, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("%s must be a Go duration string: %w", label, err)
	}
	if value < 0 {
		return 0, fmt.Errorf("%s must not be negative", label)
	}
	return value, nil
}

func writeOutputArtifacts(outbox string, stdoutPath string, stderrPath string) error {
	if strings.TrimSpace(outbox) == "" {
		return nil
	}

	if err := writeOutputArtifact(outbox, "stdout.jsonl", stdoutPath); err != nil {
		return err
	}
	if err := writeOutputArtifact(outbox, "stderr.txt", stderrPath); err != nil {
		return err
	}
	return nil
}

func writeOutputArtifact(outbox string, name string, srcPath string) error {
	if strings.TrimSpace(srcPath) == "" {
		return nil
	}
	dest := filepath.Join(outbox, name)
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return fmt.Errorf("create artifact directory for %s: %w", name, err)
	}
	debugArtifactStat(name+"-source", srcPath)
	src, err := os.Open(srcPath)
	if err != nil {
		return fmt.Errorf("open artifact %s: %w", name, err)
	}
	defer src.Close()
	dst, err := os.Create(dest)
	if err != nil {
		return fmt.Errorf("create outbox artifact %s: %w", name, err)
	}
	defer dst.Close()
	if _, err := io.Copy(dst, src); err != nil {
		return fmt.Errorf("copy artifact %s: %w", name, err)
	}
	debugArtifactStat(name+"-dest", dest)
	return nil
}

func cleanupArtifacts(stdoutPath string, stderrPath string, artifactDir string) {
	for _, path := range []string{stdoutPath, stderrPath} {
		if strings.TrimSpace(path) == "" {
			continue
		}
		err := os.Remove(path)
		debugArtifactf("cleanup path=%q err=%v\nstack=%s", path, err, debug.Stack())
	}
	if strings.TrimSpace(artifactDir) != "" {
		err := os.RemoveAll(artifactDir)
		debugArtifactf("cleanup artifact_dir=%q err=%v\nstack=%s", artifactDir, err, debug.Stack())
	}
}

func copyDependencies(in []Dependency) []Dependency {
	if len(in) == 0 {
		return []Dependency{}
	}
	out := make([]Dependency, len(in))
	copy(out, in)
	return out
}

func copyStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

func safeString(s string) string {
	if s == "" {
		return ""
	}
	return s
}

func digestPrompt(prompt string) string {
	sum := sha256.Sum256([]byte(prompt))
	return hex.EncodeToString(sum[:8])
}

func (input *ExecOpInput) UnmarshalJSON(data []byte) error {
	if err := rejectLegacySessionFields(data); err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	for _, name := range []string{"instructions_file", "prompt_prefix_file"} {
		if raw, exists := fields[name]; exists {
			var file ArtifactFileInput
			dec := json.NewDecoder(bytes.NewReader(raw))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&file); err != nil {
				return fmt.Errorf("%s: expected a runtime-resolved artifact reference: %w", name, err)
			}
			if err := file.validate(name); err != nil {
				return err
			}
		}
	}

	type plain ExecOpInput
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	return dec.Decode((*plain)(input))
}
