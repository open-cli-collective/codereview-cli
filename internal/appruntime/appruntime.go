// Package appruntime contains command-independent application runtime helpers.
package appruntime

import (
	"context"
	"strings"

	"github.com/open-cli-collective/codereview-cli/internal/config"
	"github.com/open-cli-collective/codereview-cli/internal/datalifecycle"
	"github.com/open-cli-collective/codereview-cli/internal/reporoot"
)

// RetentionPolicyFromConfig maps config retention settings to runtime policy.
// An invalid window is an error, so retention never runs with a window other
// than the one configured.
func RetentionPolicyFromConfig(retention config.RetentionConfig) (datalifecycle.RetentionPolicy, error) {
	if strings.TrimSpace(retention.MaxAge) == "" && retention.MaxAgeDays == nil {
		return datalifecycle.RetentionPolicy{}, nil
	}
	maxAge, keepForever, err := retention.MaxAgeValue()
	if err != nil {
		return datalifecycle.RetentionPolicy{}, err
	}
	if keepForever {
		return datalifecycle.RetentionPolicy{LiveForever: true}, nil
	}
	return datalifecycle.RetentionPolicy{LiveMaxAge: maxAge}, nil
}

// ResolveRepoRoot returns the current invocation worktree root or
// reporoot.ErrUnavailable when the command is not running inside a Git
// worktree.
func ResolveRepoRoot(ctx context.Context) (string, error) {
	return reporoot.Resolve(ctx, "", nil)
}
