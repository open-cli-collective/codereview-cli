package llmlifecycle

import (
	"os"
	"path/filepath"
	"strings"
	"unicode"
)

// On case-insensitive mounts even /proc/self/fd can repeat the spelling
// supplied by the caller. Look up the stored name only when a second case
// spelling actually names the same directory. Ordinary mounts need no scan.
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
	if alt == name {
		return name, nil
	}
	other, err := os.Lstat(filepath.Join(parent, alt))
	if err != nil || !other.IsDir() {
		return name, nil
	}
	actual, err := os.Lstat(filepath.Join(parent, name))
	if err != nil {
		return "", err
	}
	if !os.SameFile(actual, other) {
		return name, nil
	}
	entries, err := os.ReadDir(parent)
	if err != nil {
		return "", err
	}
	for _, entry := range entries {
		if strings.EqualFold(name, entry.Name()) {
			info, err := entry.Info()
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
