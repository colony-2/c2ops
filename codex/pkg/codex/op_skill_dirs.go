package codex

import (
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

type localSkillSources map[string]string

func resolveLocalSkillSources(workdir string, paths []string) (localSkillSources, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	base, err := filepath.Abs(workdir)
	if err != nil {
		return nil, fmt.Errorf("skill_dirs: resolve operation workdir: %w", err)
	}
	canonicalBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		return nil, fmt.Errorf("skill_dirs: resolve operation workdir: %w", err)
	}
	boundary, err := os.OpenRoot(canonicalBase)
	if err != nil {
		return nil, fmt.Errorf("skill_dirs: open operation workdir: %w", err)
	}
	defer boundary.Close()
	sources := make(localSkillSources)
	seen := make(map[string]struct{}, len(paths))
	for idx, raw := range paths {
		rel, err := resolveLocalSkillDir(base, canonicalBase, raw)
		if err != nil {
			return nil, fmt.Errorf("skill_dirs[%d] %q: %w", idx, raw, err)
		}
		if _, ok := seen[rel]; ok {
			continue
		}
		root, err := boundary.OpenRoot(rel)
		if err != nil {
			return nil, fmt.Errorf("skill_dirs[%d] %q: cannot open as a directory inside the operation workdir: %w", idx, raw, err)
		}
		err = collectLocalSkills(root, sources)
		_ = root.Close()
		if err != nil {
			return nil, fmt.Errorf("skill_dirs[%d] %q: %w", idx, raw, err)
		}
		seen[rel] = struct{}{}
	}
	return sources, nil
}

func resolveLocalSkillDir(base, canonicalBase, name string) (string, error) {
	if strings.TrimSpace(name) == "" {
		return "", fmt.Errorf("expected a nonblank directory path")
	}
	for _, part := range strings.Split(filepath.ToSlash(name), "/") {
		if part == ".." {
			return "", fmt.Errorf("parent traversal (..) is not allowed; use a path under the operation workdir")
		}
	}
	if !filepath.IsAbs(name) {
		name = filepath.Join(base, name)
	}
	if err := ensureDescendantPath(base, name, "skill directory"); err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(name)
	if err != nil {
		return "", fmt.Errorf("cannot resolve directory %q; check that it was staged for this operation: %w", name, err)
	}
	rel, err := filepath.Rel(canonicalBase, resolved)
	if err != nil || !filepath.IsLocal(rel) {
		return "", fmt.Errorf("directory resolves outside the operation workdir %q", base)
	}
	if rel == "." {
		return "", fmt.Errorf("specify a skill directory below the operation workdir, not the workdir itself")
	}
	return rel, nil
}

func collectLocalSkills(root *os.Root, sources localSkillSources) error {
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		manifest := filepath.Join(name, "SKILL.md")
		info, err := root.Lstat(manifest)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%q must be a regular file", manifest)
		}
		if err := validateLinkedSkill(root.FS(), name); err != nil {
			return err
		}
		sources[name] = filepath.Join(root.Name(), name)
	}
	return nil
}

func validateLinkedSkill(source fs.FS, skill string) error {
	return fs.WalkDir(source, skill, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() && !entry.Type().IsRegular() {
			return fmt.Errorf("%q is not a regular file or directory; linked skills cannot contain symlinks or special files", name)
		}
		return nil
	})
}

func (sources localSkillSources) install(targetDir string) error {
	if len(sources) == 0 {
		return nil
	}
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(sources)) {
		target := filepath.Join(targetDir, name)
		if err := os.Symlink(sources[name], target); err != nil {
			return fmt.Errorf("link private skill %q: %w", name, err)
		}
	}
	return nil
}

func (sources localSkillSources) shadowedWorktreeSkills(worktreeSkills string) []string {
	if len(sources) == 0 {
		return nil
	}
	base, err := filepath.Abs(worktreeSkills)
	if err != nil {
		return nil
	}
	base, err = filepath.EvalSymlinks(base)
	if err != nil {
		return nil
	}
	winningDirs := make(map[string]bool, len(sources))
	for _, path := range sources {
		winningDirs[path] = true
	}
	var paths []string
	for _, name := range slices.Sorted(maps.Keys(sources)) {
		entryPath := filepath.Join(base, name)
		cell, err := filepath.EvalSymlinks(entryPath)
		if err != nil || winningDirs[cell] {
			continue
		}
		if rel, err := filepath.Rel(base, cell); cell != entryPath && err == nil && filepath.IsLocal(rel) {
			continue
		}
		_ = filepath.WalkDir(cell, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if entry.IsDir() && (winningDirs[path] || strings.HasPrefix(entry.Name(), ".")) {
				return fs.SkipDir
			}
			if entry.Name() == "SKILL.md" && entry.Type().IsRegular() {
				paths = append(paths, path)
			}
			return nil
		})
	}
	return paths
}
