package codex

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

const retryMarkerName = "marker.json"

type retryMarker struct {
	Version int `json:"version"`
	SessionMetadata
	ExportDigest string `json:"export_digest"`
	SchemaMode   string `json:"schema_mode,omitempty"`
	Repairs      int    `json:"output_repair_attempts"`
}

type rolloutBaseline struct {
	path   string
	size   int64
	digest string
}

func validDigest(text string) bool {
	decoded, err := hex.DecodeString(text)
	return err == nil && len(decoded) == sha256.Size && text == strings.ToLower(text)
}

func digestBytes(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }

func digestTree(home string) (string, error) {
	if info, err := os.Lstat(home); err != nil || !info.IsDir() {
		return "", fmt.Errorf("invalid retry home")
	}
	manifest := sha256.New()
	err := filepath.WalkDir(home, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		if err := requireRegularFile(path); err != nil {
			return err
		}
		rel, err := filepath.Rel(home, path)
		if err != nil {
			return err
		}
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		defer file.Close()
		digest := sha256.New()
		if _, err := io.Copy(digest, file); err != nil {
			return err
		}
		_, err = fmt.Fprintf(manifest, "%q %x\n", filepath.ToSlash(rel), digest.Sum(nil))
		return err
	})
	return fmt.Sprintf("%x", manifest.Sum(nil)), err
}

func openRollout(home, thread string) (*os.File, string, error) {
	state := filepath.Join(home, "state_5.sqlite")
	if err := requireRegularFile(state); err != nil {
		return nil, "", err
	}
	db, err := openStateDB(state)
	if err != nil {
		return nil, "", err
	}
	defer db.Close()
	var path string
	if err := db.QueryRow("SELECT rollout_path FROM threads WHERE id = ?", thread).Scan(&path); err != nil {
		return nil, "", err
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(home, path)
	}
	realHome, err := filepath.EvalSymlinks(home)
	if err != nil {
		return nil, "", err
	}
	if err := requireRegularFile(path); err != nil {
		return nil, "", err
	}
	path, err = filepath.EvalSymlinks(path)
	if err != nil {
		return nil, "", err
	}
	rel, err := filepath.Rel(realHome, path)
	if err != nil || !(strings.HasPrefix(filepath.ToSlash(rel), "sessions/") || strings.HasPrefix(filepath.ToSlash(rel), "archived_sessions/")) {
		return nil, "", fmt.Errorf("rollout is outside the session directories")
	}
	file, err := os.Open(path)
	return file, rel, err
}

func snapshotRollout(home, thread string) (rolloutBaseline, error) {
	if thread == "" {
		return rolloutBaseline{}, nil
	}
	file, path, err := openRollout(home, thread)
	if err != nil {
		return rolloutBaseline{}, err
	}
	defer file.Close()
	digest := sha256.New()
	size, err := io.Copy(digest, file)
	return rolloutBaseline{path, size, fmt.Sprintf("%x", digest.Sum(nil))}, err
}

func restoreRetry(outbox, expected string) (*SessionInput, retryMarker, error) {
	var marker retryMarker
	dir := filepath.Join(outbox, retryDir)
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
		return nil, marker, fmt.Errorf("retry directory is missing or invalid")
	}
	path := filepath.Join(dir, retryMarkerName)
	if err := requireRegularFile(path); err != nil {
		return nil, marker, err
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, marker, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, 4097))
	if err != nil || len(data) > 4096 || digestBytes(data) != expected {
		return nil, marker, fmt.Errorf("retry marker does not match the committed identity")
	}
	if err := json.Unmarshal(data, &marker); err != nil || marker.Version != 1 || marker.SessionID == "" || !validDigest(marker.ExportDigest) ||
		marker.Repairs < 0 || (marker.SchemaMode != "" && marker.SchemaMode != "native" && marker.SchemaMode != "prompt") {
		return nil, marker, fmt.Errorf("invalid retry marker")
	}
	home := filepath.Join(dir, "home")
	if digest, err := digestTree(home); err != nil || digest != marker.ExportDigest {
		return nil, marker, fmt.Errorf("restored retry export does not match the marker")
	}
	return &SessionInput{Metadata: marker.SessionMetadata, Files: map[string]string{"home": home}}, marker, nil
}

func stageRetry(state *sessionExecution, outbox, thread string, baseline rolloutBaseline, output ExecOpOutput, observed retryTrace) (string, error) {
	staging, err := os.MkdirTemp(outbox, ".codex-retry-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(staging)
	home := filepath.Join(staging, "home")
	if err := exportSessionHome(state.home, home); err != nil {
		return "", err
	}
	if err := relocateSessionIndex(home, thread, "", true); err != nil {
		return "", err
	}
	if _, err := proveProgress(home, thread, baseline, observed); err != nil {
		return "", err
	}
	digest, err := digestTree(home)
	if err != nil {
		return "", err
	}
	marker := retryMarker{Version: 1, ExportDigest: digest, SessionMetadata: SessionMetadata{thread, state.runtimeVersion, sessionStateFormat}, SchemaMode: output.SchemaMode, Repairs: output.OutputRepairAttempts}
	data, err := json.Marshal(marker)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(staging, retryMarkerName), data, 0600); err != nil {
		return "", err
	}
	target := filepath.Join(outbox, retryDir)
	previous := staging + "-previous"
	if err := os.Rename(target, previous); err != nil && !os.IsNotExist(err) {
		return "", err
	}
	if err := os.Rename(staging, target); err != nil {
		_ = os.Rename(previous, target)
		return "", err
	}
	if err := os.RemoveAll(previous); err != nil {
		return "", err
	}
	return digestBytes(data), nil
}

type progressItem struct {
	ID      string `json:"id"`
	Type    string `json:"type"`
	Text    string `json:"text"`
	Command string `json:"command"`
	Status  string `json:"status"`
	Output  string `json:"aggregated_output"`
	Exit    *int   `json:"exit_code"`
	turn    int
}

type retryTrace struct {
	items          []progressItem
	completedTurns int
}

func observeRetryTrace(output ExecOpOutput, expected string) (retryTrace, error) {
	var trace retryTrace
	turn := 0
	pending := map[string]string{}
	for _, raw := range output.Events {
		var event codexEvent
		if err := json.Unmarshal(raw, &event); err != nil {
			return trace, err
		}
		switch event.Type {
		case "thread.started", "session.created":
			if id := firstNonEmpty(event.ThreadID, event.SessionID); id == "" || id != expected {
				return trace, fmt.Errorf("unexpected Codex thread")
			}
		case "turn.started", "turn.completed":
			if len(pending) != 0 {
				return trace, fmt.Errorf("unfinished Codex action")
			}
			if event.Type == "turn.completed" {
				trace.completedTurns++
			} else {
				turn++
			}
		case "item.started", "item.updated", "item.completed":
			var item progressItem
			if err := json.Unmarshal(event.Item, &item); err != nil {
				return trace, err
			}
			if item.Type == "error" {
				continue
			}
			if item.ID == "" || turn == 0 {
				return trace, fmt.Errorf("Codex item missing identity")
			}
			if previous, ok := pending[item.ID]; ok && previous != item.Type {
				return trace, fmt.Errorf("Codex item identity changed")
			}
			if event.Type != "item.completed" {
				pending[item.ID] = item.Type
				continue
			}
			delete(pending, item.ID)
			switch item.Type {
			case "agent_message", "reasoning":
				if item.Text == "" {
					return trace, fmt.Errorf("Codex progress has no matchable content")
				}
			case "command_execution":
				if item.Command == "" || item.Exit == nil || (item.Status != "completed" && item.Status != "failed") {
					return trace, fmt.Errorf("Codex command result could not be established")
				}
			default:
				return trace, fmt.Errorf("unsupported Codex checkpoint item")
			}
			item.turn = turn
			trace.items = append(trace.items, item)
		}
	}
	if len(pending) != 0 {
		return trace, fmt.Errorf("unfinished Codex action")
	}
	return trace, nil
}

func proveProgress(home, thread string, before rolloutBaseline, observed retryTrace) (bool, error) {
	file, path, err := openRollout(home, thread)
	if err != nil {
		return false, err
	}
	defer file.Close()
	if before.path != "" {
		if path != before.path {
			return false, fmt.Errorf("retry rollout path changed")
		}
		digest := sha256.New()
		if _, err := io.CopyN(digest, file, before.size); err != nil || fmt.Sprintf("%x", digest.Sum(nil)) != before.digest {
			return false, fmt.Errorf("retry rollout prefix changed")
		}
	}
	records := bufio.NewScanner(file)
	records.Buffer(make([]byte, 4096), maxObserverLine)
	var durable []progressItem
	turns := 0
	turn := 0
	activeTurn := ""
	metadata := before.path != ""
	calls := map[string]string{}
	results := map[string]string{}
	commands := map[string]progressItem{}
	responses := map[string]progressItem{}
	items := map[string]progressItem{}
	for records.Scan() {
		var line struct {
			Type    string          `json:"type"`
			Payload json.RawMessage `json:"payload"`
		}
		var p struct {
			Type     string          `json:"type"`
			ID       string          `json:"id"`
			ThreadID string          `json:"thread_id"`
			TurnID   string          `json:"turn_id"`
			CallID   string          `json:"call_id"`
			Name     string          `json:"name"`
			Role     string          `json:"role"`
			Message  string          `json:"message"`
			Output   json.RawMessage `json:"output"`
			Item     json.RawMessage `json:"item"`
			Content  json.RawMessage `json:"content"`
			Summary  json.RawMessage `json:"summary"`
		}
		if err := json.Unmarshal(records.Bytes(), &line); err != nil {
			return false, err
		}
		switch line.Type {
		case "turn_context", "token_usage_record", "world_state":
			continue
		}
		if err := json.Unmarshal(line.Payload, &p); err != nil {
			return false, fmt.Errorf("decode rollout payload %s: %w", line.Type, err)
		}
		switch line.Type {
		case "session_meta":
			if metadata || p.ID != thread {
				return false, fmt.Errorf("rollout session metadata does not match")
			}
			metadata = true
		case "event_msg":
			switch p.Type {
			case "task_started", "turn_started":
				if p.TurnID == "" || p.TurnID == activeTurn {
					return false, fmt.Errorf("invalid rollout turn identity")
				}
				activeTurn = p.TurnID
				turn++
			case "task_complete", "turn_complete":
				if p.TurnID == "" || p.TurnID != activeTurn {
					return false, fmt.Errorf("unmatched rollout turn")
				}
				turns++
			case "agent_message", "agent_reasoning":
				kind := "agent_message"
				if p.Type == "agent_reasoning" {
					kind = "reasoning"
				}
				durable = append(durable, progressItem{Type: kind, Text: p.Message, turn: turn})
			case "item_completed":
				if p.ThreadID != thread || p.TurnID == "" || p.TurnID != activeTurn {
					return false, fmt.Errorf("rollout item is from the wrong turn")
				}
				item, err := decodeRolloutProgress(p.Item)
				if err != nil {
					return false, err
				}
				if item.Type == "" {
					continue
				}
				if item.Type == "command_execution" {
					if item.ID == "" || commands[item.ID].ID != "" {
						return false, fmt.Errorf("ambiguous command identity")
					}
					commands[item.ID] = item
				} else if item.ID != "" {
					if items[item.ID].ID != "" {
						return false, fmt.Errorf("ambiguous response identity")
					}
					items[item.ID] = item
				}
				item.turn = turn
				durable = append(durable, item)
			case "token_count", "user_message", "turn_aborted", "thread_settings_applied":
			default:
				return false, fmt.Errorf("unrecognized rollout event")
			}
		case "response_item":
			switch p.Type {
			case "function_call":
				if p.CallID == "" || calls[p.CallID] != "" || p.Name != "exec_command" {
					return false, fmt.Errorf("ambiguous tool call")
				}
				calls[p.CallID] = p.Name
			case "function_call_output":
				var result string
				if _, exists := results[p.CallID]; calls[p.CallID] == "" || exists || bytes.Equal(p.Output, []byte("null")) || json.Unmarshal(p.Output, &result) != nil {
					return false, fmt.Errorf("ambiguous tool result")
				}
				results[p.CallID] = result
			case "message":
				if p.Role != "assistant" {
					continue
				}
				parts, err := rolloutTextParts(p.Content)
				if err != nil {
					return false, err
				}
				if p.ID == "" || responses[p.ID].ID != "" {
					return false, fmt.Errorf("ambiguous assistant response")
				}
				responses[p.ID] = progressItem{ID: p.ID, Type: "agent_message", Text: strings.Join(parts, "")}
			case "reasoning":
				summary, err := rolloutTextParts(p.Summary)
				if err != nil {
					return false, err
				}
				if len(summary) == 0 {
					continue
				}
				if p.ID == "" || responses[p.ID].ID != "" {
					return false, fmt.Errorf("ambiguous reasoning response")
				}
				responses[p.ID] = progressItem{ID: p.ID, Type: "reasoning", Text: strings.Join(summary, "\n")}
			default:
				return false, fmt.Errorf("unsupported rollout action")
			}
		default:
			return false, fmt.Errorf("unrecognized rollout record")
		}
	}
	if err := records.Err(); err != nil {
		return false, err
	}
	if !metadata || len(durable) != len(observed.items) || turns < observed.completedTurns || len(calls) != len(results) || len(calls) != len(commands) {
		return false, fmt.Errorf("rollout does not contain the full observed progress")
	}
	for id, command := range commands {
		result, ok := results[id]
		if !ok || !matchesCommandOutput(command, result) {
			return false, fmt.Errorf("command has no corresponding durable result")
		}
	}
	for id, response := range responses {
		item := items[id]
		if response.Type != item.Type || response.Text != item.Text {
			return false, fmt.Errorf("rollout contains unobserved assistant progress")
		}
	}
	for id := range items {
		if responses[id].ID == "" {
			return false, fmt.Errorf("rollout item has no durable response")
		}
	}
	for index, item := range observed.items {
		saved := durable[index]
		if item.turn != saved.turn || item.Type != saved.Type || item.Text != saved.Text || item.Command != saved.Command || item.Output != saved.Output || item.Status != saved.Status ||
			(item.Exit == nil) != (saved.Exit == nil) || (item.Exit != nil && *item.Exit != *saved.Exit) {
			return false, fmt.Errorf("rollout progress is stale or differs from the observed attempt")
		}
	}
	return len(durable) != 0 || observed.completedTurns != 0, nil
}

func rolloutTextParts(raw []byte) ([]string, error) {
	var parts []struct {
		Text *string `json:"text"`
	}
	if err := json.Unmarshal(raw, &parts); err != nil {
		return nil, err
	}
	var texts []string
	for _, part := range parts {
		if part.Text == nil {
			return nil, fmt.Errorf("unsupported rollout text content")
		}
		texts = append(texts, *part.Text)
	}
	return texts, nil
}

func matchesCommandOutput(command progressItem, result string) bool {
	if command.Exit == nil {
		return false
	}
	parts := strings.SplitN(result, "\nOutput:\n", 2)
	if len(parts) != 2 || parts[1] != command.Output || !strings.HasPrefix(parts[0], "Chunk ID: ") {
		return false
	}
	for _, line := range strings.Split(parts[0], "\n") {
		if line == "Process exited with code "+strconv.Itoa(*command.Exit) {
			return true
		}
	}
	return false
}

func decodeRolloutProgress(raw []byte) (progressItem, error) {
	var item struct {
		ID      string   `json:"id"`
		Type    string   `json:"type"`
		Command []string `json:"command"`
		Status  string   `json:"status"`
		Output  string   `json:"aggregated_output"`
		Exit    *int     `json:"exit_code"`
		Summary []string `json:"summary_text"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &item); err != nil {
		return progressItem{}, err
	}
	switch item.Type {
	case "AgentMessage":
		var text strings.Builder
		for _, part := range item.Content {
			if !slices.Contains([]string{"Text", "text"}, part.Type) {
				return progressItem{}, fmt.Errorf("unsupported rollout message content")
			}
			text.WriteString(part.Text)
		}
		return progressItem{ID: item.ID, Type: "agent_message", Text: text.String()}, nil
	case "Reasoning":
		return progressItem{ID: item.ID, Type: "reasoning", Text: strings.Join(item.Summary, "\n")}, nil
	case "CommandExecution":
		return progressItem{ID: item.ID, Type: "command_execution", Command: displayCommand(item.Command), Status: item.Status, Output: item.Output, Exit: item.Exit}, nil
	case "UserMessage", "FunctionCallOutput":
		return progressItem{}, nil
	default:
		return progressItem{}, fmt.Errorf("unrecognized completed rollout item")
	}
}

func displayCommand(args []string) string {
	quoted := make([]string, 0, len(args))
	for _, arg := range args {
		if arg == "" || strings.ContainsAny(arg, " \t\n\r'\"\\|&;<>()[{}]*?!#$`~") {
			arg = "'" + strings.ReplaceAll(arg, "'", "'\\''") + "'"
		}
		quoted = append(quoted, arg)
	}
	return strings.Join(quoted, " ")
}
