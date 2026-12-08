package appruntime

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/open-cli-collective/codereview-cli/internal/config"
)

func TestRetentionPolicyFromConfig(t *testing.T) {
	t.Run("omitted max age uses default policy", func(t *testing.T) {
		got := RetentionPolicyFromConfig(config.RetentionConfig{})
		if got.LiveForever || got.LiveMaxAge != 0 || got.DryRunMaxAge != 0 {
			t.Fatalf("retention policy = %#v, want zero-value default policy", got)
		}
	})

	t.Run("zero max age keeps live runs forever", func(t *testing.T) {
		maxAgeDays := 0
		got := RetentionPolicyFromConfig(config.RetentionConfig{MaxAgeDays: &maxAgeDays})
		if !got.LiveForever || got.LiveMaxAge != 0 || got.DryRunMaxAge != 0 {
			t.Fatalf("retention policy = %#v, want live forever", got)
		}
	})

	t.Run("max_age maps to its duration", func(t *testing.T) {
		got := RetentionPolicyFromConfig(config.RetentionConfig{MaxAge: "8h"})
		if got.LiveForever || got.LiveMaxAge != 8*time.Hour || got.DryRunMaxAge != 0 {
			t.Fatalf("retention policy = %#v, want 8-hour live retention", got)
		}
	})

	t.Run("zero max_age keeps live runs forever", func(t *testing.T) {
		got := RetentionPolicyFromConfig(config.RetentionConfig{MaxAge: "0"})
		if !got.LiveForever || got.LiveMaxAge != 0 {
			t.Fatalf("retention policy = %#v, want live forever", got)
		}
	})

	t.Run("positive max age maps to day duration", func(t *testing.T) {
		maxAgeDays := 30
		got := RetentionPolicyFromConfig(config.RetentionConfig{MaxAgeDays: &maxAgeDays})
		if got.LiveForever || got.LiveMaxAge != 30*24*time.Hour || got.DryRunMaxAge != 0 {
			t.Fatalf("retention policy = %#v, want 30-day live retention", got)
		}
	})
}

func TestResolveRepoRoot(t *testing.T) {
	root, err := ResolveRepoRoot(context.Background())
	if err != nil {
		t.Fatalf("ResolveRepoRoot: %v", err)
	}
	info, err := os.Stat(filepath.Join(root, "go.mod"))
	if err != nil {
		t.Fatalf("Stat(go.mod): %v", err)
	}
	if info.IsDir() {
		t.Fatalf("repo root %q has directory go.mod, want module file", root)
	}
}
