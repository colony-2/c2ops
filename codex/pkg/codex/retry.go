package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	timedVersionEnv = "C2J_EXTENSION_EAGAIN_TIMED_VERSION"
	retryResumeEnv  = "C2J_EXTENSION_EAGAIN_RESUME"
	retryWindow     = 6 * time.Hour
	retryDir        = "codex-retry-checkpoint"
	continuePrompt  = "Continue the unfinished work in this session. Do not repeat completed actions or side effects."
)

type RetryControl struct {
	Version      int             `json:"version"`
	Mode         string          `json:"mode"`
	FailedAt     time.Time       `json:"failed_at"`
	RetryBefore  time.Time       `json:"retry_before"`
	NotBefore    *time.Time      `json:"not_before,omitempty"`
	NextInputs   *map[string]any `json:"next_inputs,omitempty"`
	CheckpointID string          `json:"checkpoint_id,omitempty"`
}

func (control *RetryControl) Error() string { return "Codex provider retry requested" }

type retryResume struct {
	Version      int       `json:"version"`
	Mode         string    `json:"mode"`
	Count        int       `json:"count"`
	EligibleAt   time.Time `json:"eligible_at"`
	RetryBefore  time.Time `json:"retry_before"`
	CheckpointID string    `json:"checkpoint_id"`
}

type retryKey struct{}
type protocolKey struct{}

func RequireManagedRetryRoute(ctx context.Context) context.Context {
	return context.WithValue(ctx, protocolKey{}, true)
}

func requireManagedRetention(ctx context.Context) bool { return ctx.Value(protocolKey{}) == true }

func canRetainFailedArtifacts() bool {
	return os.Getenv(timedVersionEnv) == "2" || (os.Getenv("C2J_CURRENT_JOB_ID") != "" && filepath.IsAbs(os.Getenv("C2J_OBJECT_OUTBOX")))
}

func readRetryResume() (retryResume, error) {
	var resume retryResume
	raw := os.Getenv(retryResumeEnv)
	if raw == "" {
		return resume, nil
	}
	decodeErr := json.Unmarshal([]byte(raw), &resume)
	if os.Getenv(timedVersionEnv) != "2" {
		return resume, failureAt("provider_retry_unsupported", "retry_admission")
	}
	if decodeErr != nil || resume.Version != 2 || resume.Count < 1 ||
		resume.EligibleAt.IsZero() || !resume.EligibleAt.Before(resume.RetryBefore) ||
		(resume.Mode != "persist" && resume.Mode != "abandon") ||
		(resume.Mode == "persist" && !validDigest(resume.CheckpointID)) || (resume.Mode == "abandon" && resume.CheckpointID != "") {
		return resume, failureAt("codex_retry_state", "retry_admission")
	}
	return resume, nil
}

func checkRetryAdmission(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	resume, _ := ctx.Value(retryKey{}).(retryResume)
	if resume.Count == 0 {
		return nil
	}
	now := time.Now()
	if !now.Before(resume.RetryBefore) {
		return failureAt("provider_retry_exhausted", "retry_admission")
	}
	if now.Before(resume.EligibleAt) {
		return failureAt("codex_retry_state", "retry_admission")
	}
	return nil
}

func makeRetryControl(ctx context.Context, failure providerFailure, resume retryResume, checkpointID string, failedAt time.Time) (*RetryControl, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if os.Getenv(timedVersionEnv) != "2" {
		return nil, failureAt("provider_retry_unsupported", "provider")
	}
	cutoff := failedAt.Add(retryWindow)
	if !resume.RetryBefore.IsZero() && resume.RetryBefore.Before(cutoff) {
		cutoff = resume.RetryBefore
	}
	if deadline, ok := ctx.Deadline(); ok && deadline.Before(cutoff) {
		cutoff = deadline
	}
	earliest := failedAt.Add(13500 * time.Millisecond)
	if failure.minimum.After(earliest) {
		earliest = failure.minimum
	}
	if !time.Now().Before(cutoff) || !earliest.Before(cutoff) {
		failure := failureAt("provider_retry_exhausted", "provider")
		failure.Cutoff = &cutoff
		return nil, failure
	}
	control := &RetryControl{Version: 2, Mode: "abandon", FailedAt: failedAt.UTC(), RetryBefore: cutoff.UTC()}
	if !failure.minimum.IsZero() {
		floor := failure.minimum.UTC()
		control.NotBefore = &floor
	}
	if checkpointID != "" {
		control.Mode, control.CheckpointID, control.NextInputs = "persist", checkpointID, &map[string]any{}
	}
	return control, nil
}

type execFailure struct {
	Code         string     `json:"code"`
	Stage        string     `json:"stage"`
	Message      string     `json:"message"`
	Count        int        `json:"retry_count"`
	Cutoff       *time.Time `json:"retry_before,omitempty"`
	Status       int        `json:"provider_status,omitempty"`
	ProviderCode string     `json:"provider_code,omitempty"`
	Exit         *int       `json:"exit_code,omitempty"`
	Diagnostics  []string   `json:"diagnostics,omitempty"`
	Checkpoint   string     `json:"checkpoint,omitempty"`
	cause        error
}

func (failure *execFailure) Error() string {
	return fmt.Sprintf("[%s] %s", failure.Code, failure.Message)
}
func (failure *execFailure) Unwrap() error { return failure.cause }

var failureMessages = map[string]string{
	"codex_input":                "Check the Codex invocation inputs and configuration.",
	"codex_cli_unavailable":      "Codex could not start. Check that the required CLI is installed and runnable on this worker.",
	"codex_startup_timeout":      "Codex did not start a productive turn within the startup window. Check the captured logs.",
	"codex_idle_timeout":         "Codex exceeded the configured idle timeout. Check the captured logs.",
	"codex_protocol":             "Codex did not return a valid completed turn. Check the captured logs.",
	"codex_schema":               "Codex could not produce an answer matching the requested output schema. Check the schema and captured logs.",
	"codex_checkpoint":           "The Codex session checkpoint could not be verified. Check the captured logs; do not replay work blindly.",
	"codex_cleanup":              "Codex process cleanup could not be confirmed. Do not replay work blindly.",
	"codex_retry_state":          "Codex received invalid retry state. Check the worker and orchestrator configuration.",
	"codex_artifacts":            "Codex could not save its diagnostic artifacts. Check the outbox configuration.",
	"codex_canceled":             "Codex execution was canceled.",
	"codex_deadline":             "Codex reached its enclosing deadline.",
	"provider_retry_unsupported": "A temporary provider failure occurred, but this route does not support timed Codex retries. Check the failed task’s artifacts before retrying.",
	"provider_retry_exhausted":   "No permitted Codex restart remains within the retry window.",
	"provider_auth":              "The provider rejected Codex authentication. Check the provider credentials and access.",
	"provider_quota":             "The provider rejected the request for quota or billing. Check the account before retrying.",
	"provider_request":           "The provider rejected the request. Check the model and request configuration.",
}

var transientSummary = map[string]string{
	"provider_capacity":    "The selected model is at capacity.",
	"provider_rate_limit":  "The provider is rate limiting Codex.",
	"provider_unavailable": "The provider is temporarily unavailable.",
	"provider_transport":   "Codex could not maintain a provider connection.",
}

func failureAt(code, stage string) *execFailure {
	return &execFailure{Code: code, Stage: stage, Message: failureMessages[code]}
}

func withCause(failure *execFailure, err error) error {
	failure.cause = err
	return failure
}

func writeExecFailure(ctx context.Context, err error, outbox string, resume retryResume, result ExecOpOutput, currentCheckpoint string) error {
	var control *RetryControl
	if errors.As(err, &control) && ctx.Err() == nil {
		return control
	}
	var failure *execFailure
	if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		cause := firstError(ctx.Err(), err)
		code := "codex_canceled"
		if errors.Is(cause, context.DeadlineExceeded) {
			code = "codex_deadline"
		}
		failure = failureAt(code, "execution")
		failure.cause = cause
	} else if !errors.As(err, &failure) {
		failure = failureAt("codex_input", "setup")
		failure.cause = err
	}
	failure.Count, failure.Exit, failure.Checkpoint = resume.Count, result.ExitCode, currentCheckpoint
	if failure.Cutoff == nil && !resume.RetryBefore.IsZero() {
		failure.Cutoff = &resume.RetryBefore
	}
	if failure.Code == "provider_retry_exhausted" && failure.Stage == "retry_admission" {
		failure.Message = "The retry window expired before Codex could restart."
	}
	if strings.TrimSpace(outbox) != "" {
		for _, name := range []string{"stdout.jsonl", "stderr.txt", "codex-progress.jsonl"} {
			if requireRegularFile(filepath.Join(outbox, name)) == nil {
				failure.Diagnostics = append(failure.Diagnostics, name)
			}
		}
		_ = writeRetryJSON(outbox, "codex-error.json", failure)
	}
	if !requireManagedRetention(ctx) && failure.cause != nil {
		return failure.cause
	}
	return failure
}

func firstError(first, second error) error {
	if first != nil {
		return first
	}
	return second
}

func writeRetryJSON(dir, name string, value any) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
		return fmt.Errorf("not a regular directory")
	}
	file, err := os.CreateTemp(dir, ".codex-json-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	encodeErr := json.NewEncoder(file).Encode(value)
	if err := firstError(encodeErr, file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), filepath.Join(dir, name))
}
