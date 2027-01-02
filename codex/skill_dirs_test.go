package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/colony-2/c2ops/codex/pkg/codex"
	"github.com/stretchr/testify/require"
)

func TestSkillDirsOpProcess(t *testing.T) {
	if os.Getenv("C2OPS_TEST_SKILL_DIRS_PROCESS") == "1" {
		main()
	}
}

func TestSkillDirsOp(t *testing.T) {
	fixture := t.TempDir()
	seed := filepath.Join(fixture, "seed")
	writeSkillFixtureFile(t, filepath.Join(seed, "sessions", "fixture.jsonl"), "original", 0600)
	for _, name := range []string{"state_5", "thread_history_1", "goals_1", "queue_1", "memories_1"} {
		db, err := sql.Open("sqlite", filepath.Join(seed, name+".sqlite"))
		require.NoError(t, err)
		_, err = db.Exec(`CREATE TABLE threads (id TEXT PRIMARY KEY, rollout_path TEXT, cwd TEXT);
			INSERT INTO threads VALUES ('fixture', 'sessions/fixture.jsonl', '')`)
		require.NoError(t, err)
		require.NoError(t, db.Close())
	}
	t.Setenv("C2OPS_TEST_SKILL_SEED", seed)
	codexBin := filepath.Join(fixture, "fake-codex")
	writeSkillFixtureFile(t, codexBin, `#!/bin/sh
set -eu
if [ "$1" = "--version" ]; then echo codex-cli 0.161.0; exit 0; fi
printf '%s\n' "$@" > "$SKILL_TEST_CAPTURE/argv"
printf '%s\n' "$CODEX_HOME" > "$SKILL_TEST_CAPTURE/home"
cp -pRL "$CODEX_HOME/skills" "$SKILL_TEST_CAPTURE/skills"
for skill in "$CODEX_HOME"/skills/*; do
  if [ -L "$skill" ]; then readlink "$skill" > "$SKILL_TEST_CAPTURE/link-${skill##*/}"; fi
done
if [ ! -f "$CODEX_HOME/state_5.sqlite" ]; then cp -R "$C2OPS_TEST_SKILL_SEED/." "$CODEX_HOME/"; fi
printf '%s\n' '{"type":"thread.started","thread_id":"fixture"}' \
  '{"type":"turn.started"}' \
  '{"type":"item.completed","item":{"id":"answer","type":"agent_message","text":"done"}}' \
  '{"type":"turn.completed","usage":{"input_tokens":1,"output_tokens":1}}'
`, 0700)

	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", output)
		return strings.TrimSpace(string(output))
	}
	repo := filepath.Join(fixture, "git-repo")
	writeSkillFixtureFile(t, filepath.Join(repo, "skills", "git-only", "SKILL.md"), "git", 0600)
	writeSkillFixtureFile(t, filepath.Join(repo, "skills", "shared", "SKILL.md"), "git shared", 0600)
	const gitScript = "#!/bin/sh\nprintf git"
	writeSkillFixtureFile(t, filepath.Join(repo, "skills", "shared", "run.sh"), gitScript, 0700)
	git(repo, "init", "-b", "main")
	git(repo, "-c", "core.filemode=true", "add", ".")
	git(repo, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.test", "-c", "commit.gpgsign=false", "commit", "-m", "skills")
	commit := git(repo, "rev-parse", "HEAD")
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "url.file://"+repo+".insteadOf")
	t.Setenv("GIT_CONFIG_VALUE_0", "https://example.test/org/repo.git")

	invoke := func(t *testing.T, workdir string, dirs []string, gitSkills bool, session *codex.SessionInput, want map[string]string, checkInstalled ...func(string)) *codex.SessionInput {
		t.Helper()
		worktree := filepath.Join(workdir, "worktree")
		cellRoot := filepath.Join(worktree, ".agents", "skills")
		writeSkillFixtureFile(t, filepath.Join(cellRoot, "cell-only", "SKILL.md"), "cell", 0600)
		writeSkillFixtureFile(t, filepath.Join(cellRoot, "shared", "SKILL.md"), "cell shared", 0600)
		writeSkillFixtureFile(t, filepath.Join(cellRoot, "shared", "cell-guide.md"), "preserved", 0600)
		capture := t.TempDir()
		gitTrace := filepath.Join(capture, "git-trace")
		input := map[string]any{"prompt": "test", "workdir_path": workdir, "worktree_path": worktree,
			"env": map[string]string{"SKILL_TEST_CAPTURE": capture}}
		if dirs != nil {
			input["skill_dirs"] = dirs
		}
		if gitSkills {
			input["skills"] = []string{"example.test/org/repo/skills@main"}
		}
		if session != nil {
			input["session"] = session
		}
		stdout, stderr, err := runSkillDirsOp(t, input, codexBin, "GIT_TRACE="+gitTrace)
		if err != nil {
			for _, name := range []string{"codex-error.json", "stderr.txt", "stdout.jsonl"} {
				data, readErr := os.ReadFile(filepath.Join(workdir, "outbox", name))
				if readErr != nil {
					t.Logf("%s unavailable: %v", name, readErr)
					continue
				}
				t.Logf("%s: %s", name, data)
			}
			t.Fatalf("op failed: %v\nstderr: %s\nstdout: %s", err, stderr, stdout)
		}
		var result struct {
			Output  codex.ExecOpOutput
			Objects map[string]codex.SessionInput
		}
		require.NoError(t, json.Unmarshal(stdout, &result))
		if gitSkills {
			require.Equal(t, []string{"example.test/org/repo/skills@" + commit}, result.Output.SkillsInstalled)
			require.Equal(t, 1, strings.Count(readSkillFixtureFile(t, gitTrace), "built-in: git fetch"))
		} else {
			require.Empty(t, result.Output.SkillsInstalled)
			require.NoFileExists(t, gitTrace)
		}
		installed := filepath.Join(capture, "skills")
		got := make(map[string]string)
		require.NoError(t, filepath.WalkDir(installed, func(path string, entry os.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			rel, err := filepath.Rel(installed, path)
			if err != nil {
				return err
			}
			got[filepath.ToSlash(rel)] = readSkillFixtureFile(t, path)
			return nil
		}))
		want["cell-only/SKILL.md"] = "cell"
		require.Equal(t, want, got)
		for _, check := range checkInstalled {
			check(installed)
		}
		require.Equal(t, "cell shared", readSkillFixtureFile(t, filepath.Join(cellRoot, "shared", "SKILL.md")))
		require.NoDirExists(t, filepath.Join(cellRoot, "git-only"))
		require.NoDirExists(t, filepath.Join(cellRoot, "staged"))
		require.NoDirExists(t, strings.TrimSpace(readSkillFixtureFile(t, filepath.Join(capture, "home"))))
		checkpoint := result.Objects["session"]
		require.DirExists(t, checkpoint.Files["home"])
		require.NoDirExists(t, filepath.Join(checkpoint.Files["home"], "skills"))
		if session != nil {
			require.Contains(t, readSkillFixtureFile(t, filepath.Join(capture, "argv")), "\nresume\nfixture\n")
		}
		return &checkpoint
	}

	first := filepath.Join(fixture, "first-op")
	staged := filepath.Join(first, "resources", "runtime", "skills")
	writeSkillFixtureFile(t, filepath.Join(staged, "staged", "SKILL.md"), "first invocation", 0600)
	writeSkillFixtureFile(t, filepath.Join(staged, "shared", "SKILL.md"), "first root", 0600)
	writeSkillFixtureFile(t, filepath.Join(staged, "staged", "references", "guide.md"), "staged guide", 0600)
	writeSkillFixtureFile(t, filepath.Join(first, "extra", "shared", "SKILL.md"), "second root", 0600)
	const localScript = "#!/bin/sh\nprintf local"
	writeSkillFixtureFile(t, filepath.Join(staged, "shared", "run.sh"), "first script", 0600)
	writeSkillFixtureFile(t, filepath.Join(staged, "shared", "old.md"), "only in first root", 0600)
	writeSkillFixtureFile(t, filepath.Join(first, "extra", "shared", "run.sh"), localScript, 0700)
	writeSkillFixtureFile(t, filepath.Join(staged, "shared", "not-executable.sh"), "first executable", 0700)
	writeSkillFixtureFile(t, filepath.Join(first, "extra", "shared", "not-executable.sh"), "second non-executable", 0600)
	require.NoError(t, os.Symlink("extra", filepath.Join(first, "alias")))
	session := invoke(t, first, []string{staged, "alias"}, false, nil, map[string]string{
		"staged/SKILL.md": "first invocation", "staged/references/guide.md": "staged guide", "shared/SKILL.md": "second root",
		"shared/run.sh": localScript, "shared/not-executable.sh": "second non-executable",
	}, func(installed string) {
		target, err := filepath.EvalSymlinks(filepath.Join(first, "extra", "shared"))
		require.NoError(t, err)
		require.Equal(t, target+"\n", readSkillFixtureFile(t, filepath.Join(filepath.Dir(installed), "link-shared")))
		output, err := exec.Command(filepath.Join(installed, "shared", "run.sh")).CombinedOutput()
		require.NoError(t, err, "%s", output)
		require.Equal(t, "local", string(output))
		info, err := os.Stat(filepath.Join(installed, "shared", "not-executable.sh"))
		require.NoError(t, err)
		require.Zero(t, info.Mode().Perm()&0111)
	})
	require.NoError(t, os.RemoveAll(staged))

	second := filepath.Join(fixture, "resume-op")
	writeSkillFixtureFile(t, filepath.Join(second, "resources", "runtime", "skills", "staged", "SKILL.md"), "current invocation", 0600)
	writeSkillFixtureFile(t, filepath.Join(second, "extra", "shared", "SKILL.md"), "local beats git", 0600)
	resumed := invoke(t, second, []string{"resources/runtime/skills", "extra"}, true, session, map[string]string{
		"staged/SKILL.md": "current invocation", "git-only/SKILL.md": "git", "shared/SKILL.md": "local beats git",
	}, func(installed string) {
		target, err := filepath.EvalSymlinks(filepath.Join(second, "resources", "runtime", "skills", "staged"))
		require.NoError(t, err)
		require.Equal(t, target+"\n", readSkillFixtureFile(t, filepath.Join(filepath.Dir(installed), "link-staged")))
	})
	legacy := filepath.Join(fixture, "legacy-op")
	writeSkillFixtureFile(t, filepath.Join(legacy, "worktree", ".agents", "skills", "shared", "run.sh"), "cell script", 0600)
	invoke(t, legacy, nil, true, resumed, map[string]string{
		"git-only/SKILL.md": "git", "shared/SKILL.md": "git shared",
		"shared/run.sh": gitScript, "shared/cell-guide.md": "preserved",
	}, func(installed string) {
		info, err := os.Stat(filepath.Join(installed, "shared", "run.sh"))
		require.NoError(t, err)
		require.Zero(t, info.Mode().Perm()&0111)
	})

	for _, entry := range []string{"alias", "actual "} {
		t.Run("exact_root_"+entry, func(t *testing.T) {
			workdir := t.TempDir()
			writeSkillFixtureFile(t, filepath.Join(workdir, "actual ", "shared", "SKILL.md"), "requested root", 0600)
			writeSkillFixtureFile(t, filepath.Join(workdir, "actual", "shared", "SKILL.md"), "wrong sibling", 0600)
			require.NoError(t, os.Symlink("actual ", filepath.Join(workdir, "alias")))
			invoke(t, workdir, []string{entry}, false, nil, map[string]string{"shared/SKILL.md": "requested root"})
		})
	}
	t.Run("explicit_cell_root_overrides_git", func(t *testing.T) {
		invoke(t, t.TempDir(), []string{"worktree/.agents/skills"}, true, nil, map[string]string{
			"git-only/SKILL.md": "git", "shared/SKILL.md": "cell shared", "shared/cell-guide.md": "preserved",
		})
	})
}

func TestSkillDirsOpRejectsInvalidPaths(t *testing.T) {
	parent := t.TempDir()
	workdir := filepath.Join(parent, "op")
	outside := filepath.Join(parent, "outside")
	require.NoError(t, os.Mkdir(outside, 0700))
	writeSkillFixtureFile(t, filepath.Join(workdir, "file"), "not a directory", 0600)
	require.NoError(t, os.Mkdir(filepath.Join(workdir, "valid"), 0700))
	require.NoError(t, os.Symlink(outside, filepath.Join(workdir, "escape")))
	writeSkillFixtureFile(t, filepath.Join(workdir, "linked-files", "example", "SKILL.md"), "example", 0600)
	require.NoError(t, os.Symlink(outside, filepath.Join(workdir, "linked-files", "example", "outside")))
	for _, tc := range []struct{ name, path, diagnostic string }{
		{"missing", "resources/runtime/skills", "check that it was staged for this operation"},
		{"blank", " ", "expected a nonblank directory path"},
		{"file", "file", "cannot open as a directory"},
		{"traversal", "../outside", "parent traversal (..) is not allowed"},
		{"absolute outside", outside, "escapes workdir"},
		{"symlink escape", "escape", "resolves outside the operation workdir"},
		{"symlink within skill", "linked-files", "linked skills cannot contain symlinks or special files"},
		{"workdir itself", ".", "not the workdir itself"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stdout, stderr, err := runSkillDirsOp(t, map[string]any{
				"prompt": "test", "workdir_path": workdir, "worktree_path": workdir,
				"skill_dirs": []string{"valid", tc.path},
			}, filepath.Join(workdir, "codex-must-not-run"))
			var exit *exec.ExitError
			require.ErrorAs(t, err, &exit)
			require.Equal(t, 1, exit.ExitCode())
			require.Empty(t, stdout)
			require.Contains(t, stderr, "skill_dirs[1]")
			require.Contains(t, stderr, tc.diagnostic)
		})
	}
}

func runSkillDirsOp(t *testing.T, input map[string]any, binary string, env ...string) ([]byte, string, error) {
	t.Helper()
	payload, err := json.Marshal(input)
	require.NoError(t, err)
	cmd := exec.Command(os.Args[0], "-test.run=^TestSkillDirsOpProcess$")
	cmd.Env = append(os.Environ(), "C2OPS_TEST_SKILL_DIRS_PROCESS=1", "C2OPS_CODEX_BIN="+binary,
		"CODEX_HOME="+t.TempDir(), "C2J_CURRENT_JOB_ID=fixture", "C2J_OBJECT_OUTBOX="+t.TempDir(),
		"C2J_EXTENSION_EAGAIN_RESUME=", "C2J_EXTENSION_EAGAIN_VERSION=", "C2J_EXTENSION_EAGAIN_TIMED_VERSION=")
	cmd.Env = append(cmd.Env, env...)
	cmd.Stdin = bytes.NewReader(payload)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err = cmd.Run()
	return stdout.Bytes(), stderr.String(), err
}

func writeSkillFixtureFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
	require.NoError(t, os.WriteFile(path, []byte(content), mode))
}

func readSkillFixtureFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(data)
}
