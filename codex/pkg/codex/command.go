package codex

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// Standalone CLI coordinate for direct Go callers without a package wrapper.
const codexPackage = "github:colony-2/c2ops/published#codex-cli"

func codexCommand(args ...string) []string {
	// All op manifests launch a package wrapper that binds the native CLI path.
	// Direct Go callers can prepare the standalone CLI for qualified execution.
	// Tests can explicitly override the binary without ambient PATH lookup.
	if binary := os.Getenv("C2OPS_CODEX_BIN"); binary != "" {
		return append([]string{binary}, args...)
	}
	return append([]string{"nix", "run", codexPackage, "--"}, args...)
}

func buildCommand(opts Options, schemaContainerPath string) []string {
	cmd := codexCommand(
		"exec",
		"-c", "sqlite_home="+strconv.Quote(opts.CodexHome),
		"--json",
		"--dangerously-bypass-approvals-and-sandbox",
		"--skip-git-repo-check",
	)
	if paths := opts.localSkills.shadowedWorktreeSkills(opts.worktreeAgentsSkillsPath()); len(paths) > 0 {
		disabled := make([]string, 0, len(paths))
		for _, path := range paths {
			encoded, _ := json.Marshal(path)
			disabled = append(disabled, "{path="+string(encoded)+",enabled=false}")
		}
		cmd = append(cmd, "-c", "skills.config=["+strings.Join(disabled, ",")+"]")
	}
	// A resumed rollout already contains its developer message. Ignore the
	// input on continuations, including internal response/artifact repairs.
	if strings.TrimSpace(opts.SessionID) == "" && strings.TrimSpace(opts.Instructions) != "" {
		// JSON string escapes are valid TOML basic-string escapes (unlike Go's \x/\v).
		instructions, _ := json.Marshal(opts.Instructions)
		cmd = append(cmd, "-c", "developer_instructions="+string(instructions))
	}
	if schemaContainerPath != "" {
		cmd = append(cmd, "--output-schema", schemaContainerPath)
	}
	if opts.API != nil {
		cmd = append(cmd, opts.API.commandArgs()...)
	}
	if strings.TrimSpace(opts.Model) != "" {
		cmd = append(cmd, "--model", strings.TrimSpace(opts.Model))
	}
	if effort := strings.TrimSpace(opts.ReasoningEffort); effort != "" {
		encoded, _ := json.Marshal(effort)
		cmd = append(cmd, "-c", "model_reasoning_effort="+string(encoded))
	}
	if strings.TrimSpace(opts.SessionID) != "" {
		cmd = append(cmd, "resume", opts.SessionID)
	}
	cmd = append(cmd, opts.Prompt)
	return cmd
}

func buildEnv(opts Options) map[string]string {
	env := map[string]string{}
	for k, v := range opts.copyEnv() {
		env[k] = v
	}
	if _, ok := env["CODEX_APPROVAL_POLICY"]; !ok {
		env["CODEX_APPROVAL_POLICY"] = "never"
	}
	if strings.TrimSpace(opts.CodexHome) != "" {
		env["CODEX_HOME"] = opts.CodexHome
	}
	if opts.API != nil && opts.API.APIKey != nil {
		env[resolvedAPIKeyEnv] = *opts.API.APIKey
	} else if opts.API != nil && opts.API.normalizedEnvKey != "" {
		env[opts.API.APIKeyEnv] = opts.API.normalizedEnvKey
	}
	return env
}

func joinBlobURI(baseURI, relative string) string {
	if strings.HasSuffix(baseURI, "/") {
		return baseURI + relative
	}
	return fmt.Sprintf("%s/%s", baseURI, relative)
}
