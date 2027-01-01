package llmlifecycle

import (
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"
)

// On case-insensitive mounts even /proc/self/fd can repeat the spelling
// supplied by the caller. For ASCII names probe a second spelling to
// avoid scanning ordinary mounts. Unicode aliases require an identity
// check because filesystem normalization can differ from Go case folding.
func existingTaskRoot(path string) (string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	root := "/"
	for _, name := range strings.Split(resolved, "/") {
		if name == "" {
			continue
		}
		stored, err := storedDirectoryName(root, name)
		if err != nil {
			return "", err
		}
		root = filepath.Join(root, stored)
	}
	return root, nil
}

func storedDirectoryName(parent, name string) (string, error) {
	alt := strings.Map(func(r rune) rune {
		if unicode.IsUpper(r) {
			return unicode.ToLower(r)
		}
		return unicode.ToUpper(r)
	}, name)
	if len(name) == utf8.RuneCountInString(name) {
		if alt == name {
			return name, nil
		}
		other, err := os.Lstat(filepath.Join(parent, alt))
		if err != nil || !other.IsDir() {
			return name, nil
		}
		actual, err := os.Lstat(filepath.Join(parent, name))
		if err != nil || !os.SameFile(actual, other) {
			return name, err
		}
	}
	actual, err := os.Lstat(filepath.Join(parent, name))
	if err != nil {
		return "", err
	}
	entries, err := os.ReadDir(parent)
	if err != nil {
		return "", err
	}
	for _, entry := range entries {
		if entry.IsDir() {
			info, err := entry.Info()
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return "", err
			}
			if os.SameFile(actual, info) {
				return entry.Name(), nil
			}
		}
	}
	return "", os.ErrNotExist
}
