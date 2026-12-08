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
func RetentionPolicyFromConfig(retention config.RetentionConfig) datalifecycle.RetentionPolicy {
	if strings.TrimSpace(retention.MaxAge) == "" && retention.MaxAgeDays == nil {
		return datalifecycle.RetentionPolicy{}
	}
	maxAge, keepForever := retention.MaxAgeValue()
	if keepForever {
		return datalifecycle.RetentionPolicy{LiveForever: true}
	}
	return datalifecycle.RetentionPolicy{LiveMaxAge: maxAge}
}

// ResolveRepoRoot returns the current invocation worktree root or
// reporoot.ErrUnavailable when the command is not running inside a Git
// worktree.
func ResolveRepoRoot(ctx context.Context) (string, error) {
	return reporoot.Resolve(ctx, "", nil)
}
