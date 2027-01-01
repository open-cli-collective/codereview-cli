package appruntime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/open-cli-collective/codereview-cli/internal/config"
	"github.com/open-cli-collective/codereview-cli/internal/datalifecycle"
)

func TestRetentionPolicyFromConfig(t *testing.T) {
	// The window prune enforces for an unset key is the one cr config reports,
	// and the datalifecycle fallback for callers that bypass config agrees.
	t.Run("omitted max age uses config's default window", func(t *testing.T) {
		got, err := RetentionPolicyFromConfig(config.RetentionConfig{})
		if err != nil {
			t.Fatalf("RetentionPolicyFromConfig: %v", err)
		}
		want, _, err := config.DefaultRetentionConfig().MaxAgeValue()
		if err != nil {
			t.Fatalf("default MaxAgeValue: %v", err)
		}
		if got.LiveForever || got.LiveMaxAge != want || got.DryRunMaxAge != 0 {
			t.Fatalf("retention policy = %#v, want live max age %s", got, want)
		}
		if want != datalifecycle.LiveRetention {
			t.Fatalf("config default window %s, datalifecycle.LiveRetention %s; want equal", want, datalifecycle.LiveRetention)
		}
	})

	t.Run("zero max age keeps live runs forever", func(t *testing.T) {
		maxAgeDays := 0
		got, err := RetentionPolicyFromConfig(config.RetentionConfig{MaxAgeDays: &maxAgeDays})
		if err != nil {
			t.Fatalf("RetentionPolicyFromConfig: %v", err)
		}
		if !got.LiveForever || got.LiveMaxAge != 0 || got.DryRunMaxAge != 0 {
			t.Fatalf("retention policy = %#v, want live forever", got)
		}
	})

	t.Run("max_age maps to its duration", func(t *testing.T) {
		got, err := RetentionPolicyFromConfig(config.RetentionConfig{MaxAge: "8h"})
		if err != nil {
			t.Fatalf("RetentionPolicyFromConfig: %v", err)
		}
		if got.LiveForever || got.LiveMaxAge != 8*time.Hour || got.DryRunMaxAge != 0 {
			t.Fatalf("retention policy = %#v, want 8-hour live retention", got)
		}
	})

	t.Run("zero max_age keeps live runs forever", func(t *testing.T) {
		got, err := RetentionPolicyFromConfig(config.RetentionConfig{MaxAge: "0"})
		if err != nil {
			t.Fatalf("RetentionPolicyFromConfig: %v", err)
		}
		if !got.LiveForever || got.LiveMaxAge != 0 {
			t.Fatalf("retention policy = %#v, want live forever", got)
		}
	})

	t.Run("positive max age maps to day duration", func(t *testing.T) {
		maxAgeDays := 30
		got, err := RetentionPolicyFromConfig(config.RetentionConfig{MaxAgeDays: &maxAgeDays})
		if err != nil {
			t.Fatalf("RetentionPolicyFromConfig: %v", err)
		}
		if got.LiveForever || got.LiveMaxAge != 30*24*time.Hour || got.DryRunMaxAge != 0 {
			t.Fatalf("retention policy = %#v, want 30-day live retention", got)
		}
	})
}

func TestRetentionPolicyFromConfigRejectsInvalidMaxAge(t *testing.T) {
	for _, retention := range []config.RetentionConfig{{MaxAge: "8x"}, {MaxAge: "10m"}, {MaxAgeDays: func() *int { n := -1; return &n }()}} {
		if got, err := RetentionPolicyFromConfig(retention); !errors.Is(err, config.ErrInvalid) {
			t.Errorf("RetentionPolicyFromConfig(%#v) = %#v, %v; want ErrInvalid", retention, got, err)
		}
	}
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
