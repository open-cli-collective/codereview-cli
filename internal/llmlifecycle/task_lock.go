package llmlifecycle

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/open-cli-collective/codereview-cli/internal/runartifact"
	"github.com/open-cli-collective/codereview-cli/internal/runlock"
	"github.com/open-cli-collective/codereview-cli/internal/statepaths"
)

// Task coordination must work on read-only artifact snapshots. Keep lock
// files outside the task directory and separate from accounting data.
type taskLock struct {
	root string
	lock *runlock.Lock
	path string
}

func acquireTaskLock(paths Paths, taskID string) (*taskLock, error) {
	if _, err := paths.TaskDir(taskID); err != nil {
		return nil, err
	}
	root, err := resolvedTaskRoot(paths)
	if err != nil {
		return nil, err
	}
	// Choose the lock location only after resolving aliases. A standalone
	// artifact directory supplies its own writable sibling outside llm-tasks.
	artifactDir := filepath.Dir(root)
	lockDir := filepath.Join(artifactDir, taskLocksDir)
	if ws := runartifact.FromDir(artifactDir).WorkspacesRoot; ws != "" {
		lockDir = filepath.Join(statepaths.NewLayout(filepath.Dir(ws), "").LocksRoot(), "tasks")
	} else if filepath.Base(root) != "llm-tasks" {
		dataRoot, err := statepaths.DataRoot()
		if err != nil {
			return nil, err
		}
		lockDir = filepath.Join(statepaths.NewLayout(dataRoot, "").LocksRoot(), "tasks")
	}
	id := sha256.Sum256([]byte(root + "\x00" + strings.TrimSpace(taskID)))
	path := filepath.Join(lockDir, hex.EncodeToString(id[:])+".lock")
	lock, err := runlock.Acquire(path)
	if err != nil {
		return nil, fmt.Errorf("llmlifecycle: acquire task ownership: %w", err)
	}
	// Another owner may have retired the file between our open and lock.
	if !lock.Current(path) {
		return nil, errors.Join(runlock.ErrHeld, lock.Release())
	}
	return &taskLock{lock: lock, path: path, root: root}, nil
}

func (l *taskLock) Release() error {
	// Unlink only while still the owner. On platforms that disallow
	// unlinking open files, the empty lock file is safe to reuse.
	if l.lock.Current(l.path) {
		_ = os.Remove(l.path)
	}
	return l.lock.Release()
}

// Both task locks and cost history must agree on the artifact root even
// when the caller reaches the same directory through a symlink.
func resolvedTaskRoot(paths Paths) (string, error) {
	root, err := filepath.Abs(paths.LLMTasksDir)
	if err != nil {
		return "", err
	}
	// Resolve aliases even on the first call, before the task directory
	// exists. Creating the missing suffix must not change the lock key.
	var suffix string
	for {
		resolved, err := existingTaskRoot(root)
		if err == nil {
			root = filepath.Join(resolved, suffix)
			break
		}
		if !errors.Is(err, os.ErrNotExist) || filepath.Dir(root) == root {
			return "", err
		}
		suffix = filepath.Join(filepath.Base(root), suffix)
		root = filepath.Dir(root)
	}
	return root, nil
}

// Never take a provisional read/reset lock for a missing root. A concurrent
// writer may create it with another spelling on a case-insensitive volume.
func taskRootExists(paths Paths, taskID string) (bool, error) {
	if _, err := paths.TaskDir(taskID); err != nil {
		return false, err
	}
	_, err := os.Stat(paths.LLMTasksDir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}
