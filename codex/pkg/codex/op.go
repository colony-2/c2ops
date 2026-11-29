package codex

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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
	Workflow *ExecOutcome `json:"workflow,omitempty"`
	Outcome  ExecOutcome  `json:"-"`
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
		return ExecOpOutput{}, err
	}
	if err := resolveArtifactTextInputs(&input, paths.Workdir); err != nil {
		return ExecOpOutput{}, err
	}
	actx, closeProgress, err := withProgress(actx, paths.Outbox)
	if err != nil {
		return ExecOpOutput{}, err
	}
	defer closeProgress()
	defer func() { progress(actx, "invocation.end", map[string]any{"failed": retErr != nil}) }()
	state, err := prepareSession(actx, input.Session, paths, input.Env)
	if err != nil {
		return ExecOpOutput{}, err
	}
	defer state.close()
	input.execution = state
	output, err := runCodexActivity(actx, input)
	if err != nil {
		return output, err
	}
	output.Session, output.Objects, err = state.publish()
	return output, err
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
	idleTimeout, err := parseDurationInput("idle_timeout", input.IdleTimeout, 0)
	if err != nil {
		return ExecOpOutput{}, err
	}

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
	}
	if input.PromptPrefixFile != nil {
		opts.schemaFallbackPrompt = renderSkillPrompt(prompt, skillCfg)
	}

	result, stdoutPath, stderrPath, artifactDir, executeErr := executeLibrary(actx, opts)
	debugArtifactf("stdout=%q stderr=%q artifact_dir=%q err=%v", stdoutPath, stderrPath, artifactDir, executeErr)
	defer cleanupArtifacts(stdoutPath, stderrPath, artifactDir)
	if input.execution.logsWritten {
		if err := appendExecutionLogs(filepath.Join(paths.Outbox, "stdout.jsonl"), filepath.Join(paths.Outbox, "stderr.txt"), stdoutPath, stderrPath); err != nil {
			return ExecOpOutput{}, err
		}
	} else {
		if err := writeOutputArtifacts(paths.Outbox, stdoutPath, stderrPath); err != nil {
			return ExecOpOutput{}, err
		}
		input.execution.logsWritten = true
	}

	outcome := buildExecOutcome(result, skillCfg, paths.Outbox)
	output := ExecOpOutput{
		NativeOutput: result.NativeOutput,
		Status:       string(result.Status), SessionID: result.SessionID,
		ErrorMessage: result.ErrorMessage,
		Outcome:      outcome, SkillsInstalled: copyStrings(skillsInstalled),
	}
	if skillCfg.StatusContractPath != "" {
		output.Workflow = &outcome
	}

	if executeErr != nil {
		output.Status = string(StatusError)
		output.ErrorMessage = firstNonEmpty(output.ErrorMessage, executeErr.Error())
		return output, fmt.Errorf("codex execution error: %w", executeErr)
	}
	if result.Status == StatusError {
		msg := strings.TrimSpace(result.ErrorMessage)
		if msg == "" {
			msg = "codex reported an error"
		}
		return output, fmt.Errorf("codex error: %s", msg)
	}
	if result.SessionID == "" {
		return output, fmt.Errorf("Codex returned no session ID")
	}
	if input.execution.id != "" && input.execution.id != result.SessionID {
		return output, fmt.Errorf("Codex resumed a different session")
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
