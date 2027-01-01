//go:build !darwin && !linux

package llmlifecycle

import "path/filepath"

func existingTaskRoot(path string) (string, error) { return filepath.EvalSymlinks(path) }
