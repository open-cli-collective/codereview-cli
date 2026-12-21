package pricing

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/open-cli-collective/codereview-cli/internal/modelcatalog"
)

func p(v int) *int { return &v }

func TestEstimateUSDKnownModel(t *testing.T) {
	// One million tokens per bucket costs 2 + 10 + 0.10 + 2.50 = 14.60.
	cost, ok := EstimateUsageUSD("claude-sonnet-5-5", Usage{
		TokensIn: p(1_000_000), TokensOut: p(1_000_000), CacheRead: p(1_000_000), CacheCreate5m: p(1_000_000), Speed: "standard",
	})
	if !ok {
		t.Fatal("expected ok for a priced model")
	}
	if want := 14.60; math.Abs(cost-want) > 1e-9 {
		t.Fatalf("cost = %v, want %v", cost, want)
	}
}

func TestEstimateUSDUnknownModelDegrades(t *testing.T) {
	if _, ok := EstimateUsageUSD("some-other-vendor/model-x", Usage{TokensIn: p(1000), TokensOut: p(1000)}); ok {
		t.Fatal("expected ok=false for an unpriced model (any agent's model degrades gracefully)")
	}
}

func TestEstimateUsageUSDRejectsMissingSpeed(t *testing.T) {
	if _, ok := EstimateUsageUSD("claude-fable-5-2", Usage{TokensIn: p(1_000_000)}); ok {
		t.Fatal("expected usage without an observed speed tier to leave cost unavailable")
	}
}

func TestEstimateUSDNilTokensAreZero(t *testing.T) {
	cost, ok := EstimateUsageUSD("claude-opus-5-5", Usage{Speed: "standard"})
	if !ok || cost != 0 {
		t.Fatalf("nil tokens: cost=%v ok=%v, want 0,true", cost, ok)
	}
}

func TestEstimateUSDCurrentClaudeRates(t *testing.T) {
	tests := []struct {
		name      string
		model     string
		input     int
		output    int
		cacheRead int
		want      float64
	}{
		{
			name:   "sonnet 5.6",
			model:  "claude-sonnet-5-6",
			input:  1_000_000,
			output: 1_000_000,
			want:   12,
		},
		{
			name:   "sonnet 5.5",
			model:  "claude-sonnet-5-5",
			input:  1_000_000,
			output: 1_000_000,
			want:   12,
		},
		{
			name:      "fable 5.2 exceptional cache read price",
			model:     "claude-fable-5-2",
			cacheRead: 1_000_000,
			want:      0.2,
		},
		{
			name:   "opus 5.6",
			model:  "claude-opus-5-6",
			input:  1_000_000,
			output: 1_000_000,
			want:   24,
		},
		{
			name:   "opus 5.5",
			model:  "claude-opus-5-5",
			input:  1_000_000,
			output: 1_000_000,
			want:   24,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cost, ok := EstimateUsageUSD(tt.model, Usage{TokensIn: p(tt.input), TokensOut: p(tt.output), CacheRead: p(tt.cacheRead), Speed: "standard"})
			if !ok {
				t.Fatal("expected current Claude model to be priced")
			}
			if math.Abs(cost-tt.want) > 1e-9 {
				t.Fatalf("cost = %v, want %v", cost, tt.want)
			}
		})
	}
}

func TestEstimateUsageUSDPricesCacheTTLAndObservedSpeed(t *testing.T) {
	usage := Usage{
		TokensIn:      p(1_000_000),
		TokensOut:     p(1_000_000),
		CacheRead:     p(1_000_000),
		CacheCreate5m: p(1_000_000),
		CacheCreate1h: p(1_000_000),
		Speed:         "standard",
	}

	standard, ok := EstimateUsageUSD("claude-fable-5-2", usage)
	if !ok {
		t.Fatal("expected standard Fable usage to be priced")
	}
	if want := 74.2; math.Abs(standard-want) > 1e-9 {
		t.Fatalf("standard cost = %v, want %v", standard, want)
	}

	usage.Speed = "fast"
	fast, ok := EstimateUsageUSD("claude-fable-5-2", usage)
	if !ok {
		t.Fatal("expected fast Fable usage to be priced")
	}
	if want := 148.4; math.Abs(fast-want) > 1e-9 {
		t.Fatalf("fast cost = %v, want %v", fast, want)
	}
}

func TestEstimateUsageUSDPricesOpus55ReducedCacheReadAndFastMode(t *testing.T) {
	// Opus 5.5 reads cache at 0.05x input, not the usual 0.1x, and fast mode
	// doubles every bucket: 4 + 20 + 0.20 + 5 + 8 = 37.2 standard.
	usage := Usage{
		TokensIn:      p(1_000_000),
		TokensOut:     p(1_000_000),
		CacheRead:     p(1_000_000),
		CacheCreate5m: p(1_000_000),
		CacheCreate1h: p(1_000_000),
		Speed:         "standard",
	}

	standard, ok := EstimateUsageUSD("claude-opus-5-5", usage)
	if !ok {
		t.Fatal("expected standard Opus 5.5 usage to be priced")
	}
	if want := 37.2; math.Abs(standard-want) > 1e-9 {
		t.Fatalf("standard cost = %v, want %v", standard, want)
	}

	usage.Speed = "fast"
	fast, ok := EstimateUsageUSD("claude-opus-5-5", usage)
	if !ok {
		t.Fatal("expected fast Opus 5.5 usage to be priced")
	}
	if want := 74.4; math.Abs(fast-want) > 1e-9 {
		t.Fatalf("fast cost = %v, want %v", fast, want)
	}
}

func TestEstimateUsageUSDPricesEachSonnetBucketIndependently(t *testing.T) {
	tests := []struct {
		name  string
		usage Usage
		want  float64
	}{
		{name: "input", usage: Usage{TokensIn: p(1_000_000), Speed: "standard"}, want: 2},
		{name: "output", usage: Usage{TokensOut: p(1_000_000), Speed: "standard"}, want: 10},
		{name: "cache read", usage: Usage{CacheRead: p(1_000_000), Speed: "standard"}, want: 0.1},
		{name: "five minute cache write", usage: Usage{CacheCreate5m: p(1_000_000), Speed: "standard"}, want: 2.5},
		{name: "one hour cache write", usage: Usage{CacheCreate1h: p(1_000_000), Speed: "standard"}, want: 4},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cost, ok := EstimateUsageUSD("claude-sonnet-5-5", tt.usage)
			if !ok || math.Abs(cost-tt.want) > 1e-9 {
				t.Fatalf("cost = %v, ok = %v, want %v,true", cost, ok, tt.want)
			}
		})
	}
}

func TestEstimateUsageUSDRejectsUnknownCacheCreateTTL(t *testing.T) {
	usage := Usage{
		TokensIn:         p(1_000_000),
		CacheCreateTotal: p(1),
		Speed:            "standard",
	}
	if _, ok := EstimateUsageUSD("claude-sonnet-5-5", usage); ok {
		t.Fatal("expected unknown nonzero cache-create TTL to leave cost unavailable")
	}
}

func TestEstimateUsageUSDRejectsMismatchedCacheCreateTotal(t *testing.T) {
	usage := Usage{
		CacheCreateTotal: p(10),
		CacheCreate5m:    p(4),
		CacheCreate1h:    p(5),
		Speed:            "standard",
	}
	if _, ok := EstimateUsageUSD("claude-sonnet-5-5", usage); ok {
		t.Fatal("expected mismatched cache-create total and TTL buckets to leave cost unavailable")
	}
}

func TestEstimateUsageUSDAllowsZeroUnknownCacheCreate(t *testing.T) {
	usage := Usage{
		TokensIn:         p(1_000_000),
		CacheCreateTotal: p(0),
		Speed:            "standard",
	}
	cost, ok := EstimateUsageUSD("claude-sonnet-5-5", usage)
	if !ok || math.Abs(cost-2) > 1e-9 {
		t.Fatalf("cost = %v, ok = %v, want 2,true", cost, ok)
	}
}

func TestEstimateUsageUSDRejectsMixedOrUnknownSpeed(t *testing.T) {
	for _, speed := range []string{"mixed", "unknown"} {
		t.Run(speed, func(t *testing.T) {
			if _, ok := EstimateUsageUSD("claude-fable-5-2", Usage{TokensIn: p(1_000_000), Speed: speed}); ok {
				t.Fatalf("speed %q should leave cost unavailable", speed)
			}
		})
	}
}

func TestEstimateUsageUSDForUsesSelectedCatalogRatesAndBasis(t *testing.T) {
	catalog := customPricingCatalog(t)
	cost, ok := EstimateUsageUSDFor(catalog, "pricing-test-model", Usage{
		TokensIn:      p(1_000_000),
		TokensOut:     p(1_000_000),
		CacheRead:     p(1_000_000),
		CacheCreate5m: p(1_000_000),
		CacheCreate1h: p(1_000_000),
		Speed:         "standard",
	})
	if !ok {
		t.Fatal("expected selected catalog rate to be usable")
	}
	if want := 26.7; math.Abs(cost-want) > 1e-9 {
		t.Fatalf("cost = %v, want %v from selected catalog", cost, want)
	}
	if want := "pricing-test-revision/pricing"; EstimateBasis(catalog) != want {
		t.Fatalf("EstimateBasis = %q, want %q", EstimateBasis(catalog), want)
	}
}

func TestEstimateUsageUSDForLeavesUnknownRatesAndContextBandsUnavailable(t *testing.T) {
	catalog, err := modelcatalog.LoadBundled()
	if err != nil {
		t.Fatalf("LoadBundled: %v", err)
	}
	if _, ok := EstimateUsageUSDFor(catalog, "claude-sonnet-4-6", Usage{CacheCreate5m: p(1), Speed: "standard"}); ok {
		t.Fatal("retired models should have no bundled price")
	}
	if _, ok := EstimateUsageUSDFor(catalog, "gpt-6.2-sol", Usage{TokensIn: p(1_000_000), Speed: "standard"}); ok {
		t.Fatal("context-banded rate should remain unavailable without context metadata")
	}
}

func customPricingCatalog(t *testing.T) *modelcatalog.Catalog {
	t.Helper()
	_, testFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	source := t.TempDir()
	dataDir := filepath.Join(filepath.Dir(testFile), "..", "modelcatalog", "data")
	for _, name := range []string{"manifest.json", "runtimes.csv", "models.csv", "defaults.csv", "pricing.csv"} {
		body, err := os.ReadFile(filepath.Join(dataDir, name)) // #nosec G304 -- dataDir is the repository's bundled fixture.
		if err != nil {
			t.Fatalf("read catalog %s: %v", name, err)
		}
		if err := os.WriteFile(filepath.Join(source, name), body, 0o600); err != nil { // #nosec G703 -- source is under t.TempDir.
			t.Fatalf("write catalog %s: %v", name, err)
		}
	}
	appendCatalogRow(t, source, "models.csv", "openai-api-key,pricing-test-model,low,,,,https://example.invalid,2026-10-03\n")
	appendCatalogRow(t, source, "pricing.csv", "pricing-test-model,standard,all,7,11,0.7,,3,5,https://example.invalid,2026-10-03\n")
	manifestPath := filepath.Join(source, "manifest.json")
	manifestBody, err := os.ReadFile(manifestPath) // #nosec G304 -- manifestPath is under t.TempDir.
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	var manifest modelcatalog.Manifest
	if err := json.Unmarshal(manifestBody, &manifest); err != nil {
		t.Fatalf("decode manifest: %v", err)
	}
	manifest.Revision = "pricing-test-revision"
	for _, name := range []string{"models.csv", "pricing.csv"} {
		body, err := os.ReadFile(filepath.Join(source, name)) // #nosec G304 -- source is under t.TempDir.
		if err != nil {
			t.Fatalf("read changed %s: %v", name, err)
		}
		digest := sha256.Sum256(body)
		manifest.Files[name] = fmt.Sprintf("%x", digest)
	}
	manifestBody, err = json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		t.Fatalf("encode manifest: %v", err)
	}
	if err := os.WriteFile(manifestPath, append(manifestBody, '\n'), 0o600); err != nil { // #nosec G703 -- manifestPath is under t.TempDir.
		t.Fatalf("write manifest: %v", err)
	}
	catalog, err := modelcatalog.LoadPath(source)
	if err != nil {
		t.Fatalf("LoadPath: %v", err)
	}
	return catalog
}

func appendCatalogRow(t *testing.T, dir, name, row string) {
	t.Helper()
	path := filepath.Join(dir, name)
	body, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600) // #nosec G304 -- path is under t.TempDir.
	if err != nil {
		t.Fatalf("open %s: %v", name, err)
	}
	defer body.Close()
	if _, err := body.WriteString(row); err != nil {
		t.Fatalf("append %s: %v", name, err)
	}
}
