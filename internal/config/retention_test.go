package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseRetentionMaxAge(t *testing.T) {
	valid := []struct {
		raw  string
		want time.Duration
	}{
		{raw: "8h", want: 8 * time.Hour},
		{raw: " 36h ", want: 36 * time.Hour},
		{raw: "90m", want: 90 * time.Minute},
		{raw: "1h30m", want: 90 * time.Minute},
		{raw: "7d", want: 7 * 24 * time.Hour},
		{raw: "1h", want: time.Hour},
		{raw: "0", want: 0},
		{raw: "0d", want: 0},
	}
	for _, tt := range valid {
		got, err := ParseRetentionMaxAge(tt.raw)
		if err != nil || got != tt.want {
			t.Errorf("ParseRetentionMaxAge(%q) = %s, %v; want %s", tt.raw, got, err, tt.want)
		}
	}
	for _, raw := range []string{"", "8", "eight hours", "-8h", "-1d", "1.5d", "1d12h", "59m", "30s", "999999999d"} {
		if got, err := ParseRetentionMaxAge(raw); err == nil {
			t.Errorf("ParseRetentionMaxAge(%q) = %s, want error", raw, got)
		}
	}
}

func TestFormatRetentionMaxAge(t *testing.T) {
	for _, tt := range []struct {
		age  time.Duration
		want string
	}{
		{age: 0, want: "0"},
		{age: 8 * time.Hour, want: "8h"},
		{age: 90 * time.Minute, want: "1h30m"},
		{age: 2 * time.Hour, want: "2h"},
		{age: 90 * 24 * time.Hour, want: "90d"},
		{age: 36 * time.Hour, want: "36h"},
	} {
		if got := FormatRetentionMaxAge(tt.age); got != tt.want {
			t.Errorf("FormatRetentionMaxAge(%s) = %q, want %q", tt.age, got, tt.want)
		}
		if tt.age == 0 {
			continue
		}
		if parsed, err := ParseRetentionMaxAge(FormatRetentionMaxAge(tt.age)); err != nil || parsed != tt.age {
			t.Errorf("round trip of %s = %s, %v", tt.age, parsed, err)
		}
	}
}

func TestRetentionMaxAgeValue(t *testing.T) {
	for _, tt := range []struct {
		name        string
		retention   RetentionConfig
		wantAge     time.Duration
		wantForever bool
	}{
		{name: "omitted uses the 3-day default", retention: RetentionConfig{}, wantAge: 3 * 24 * time.Hour},
		{name: "days", retention: RetentionConfig{MaxAgeDays: intPtr(30)}, wantAge: 30 * 24 * time.Hour},
		{name: "zero days keeps forever", retention: RetentionConfig{MaxAgeDays: intPtr(0)}, wantForever: true},
		{name: "hours", retention: RetentionConfig{MaxAge: "8h"}, wantAge: 8 * time.Hour},
		{name: "zero duration keeps forever", retention: RetentionConfig{MaxAge: "0"}, wantForever: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			age, forever, err := tt.retention.MaxAgeValue()
			if err != nil {
				t.Fatalf("MaxAgeValue: %v", err)
			}
			if age != tt.wantAge || forever != tt.wantForever {
				t.Fatalf("MaxAgeValue = %s forever=%t, want %s forever=%t", age, forever, tt.wantAge, tt.wantForever)
			}
		})
	}
}

// An unparseable window is an error, never a silent fallback to the default.
func TestRetentionMaxAgeValueRejectsInvalidValues(t *testing.T) {
	for _, retention := range []RetentionConfig{{MaxAge: "8x"}, {MaxAge: "30m"}, {MaxAge: "-1h"}, {MaxAgeDays: intPtr(-1)}} {
		if age, forever, err := retention.MaxAgeValue(); !errors.Is(err, ErrInvalid) {
			t.Errorf("MaxAgeValue(%#v) = %s forever=%t err=%v, want ErrInvalid", retention, age, forever, err)
		}
	}
}

func TestValidateRetentionMaxAge(t *testing.T) {
	if err := ValidateRetention(RetentionConfig{MaxAge: "8h"}); err != nil {
		t.Fatalf("ValidateRetention(8h): %v", err)
	}
	for _, tt := range []struct {
		name      string
		retention RetentionConfig
		want      string
	}{
		{name: "both keys", retention: RetentionConfig{MaxAge: "8h", MaxAgeDays: intPtr(90)}, want: "mutually exclusive"},
		{name: "below minimum", retention: RetentionConfig{MaxAge: "10m"}, want: "data.retention.max_age"},
		{name: "no unit", retention: RetentionConfig{MaxAge: "8"}, want: "data.retention.max_age"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateRetention(tt.retention)
			if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("ValidateRetention(%#v) = %v, want ErrInvalid mentioning %q", tt.retention, err, tt.want)
			}
		})
	}
}

// max_age round-trips through Save and Load as written, and normalization
// does not add the max_age_days default beside it.
func TestRetentionMaxAgeRoundTrips(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yml")
	if err := Save(path, File{Data: DataConfig{Retention: RetentionConfig{MaxAge: "8h"}}}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	// #nosec G304 -- test path is under t.TempDir.
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if !strings.Contains(string(raw), "max_age: 8h") || strings.Contains(string(raw), "max_age_days") {
		t.Fatalf("saved config = %s, want max_age: 8h without max_age_days", raw)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Data.Retention.MaxAge != "8h" || cfg.Data.Retention.MaxAgeDays != nil {
		t.Fatalf("loaded retention = %#v, want max_age 8h only", cfg.Data.Retention)
	}
}

func TestLoadRejectsBothRetentionKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yml")
	writeFile(t, path, "data:\n  retention:\n    max_age: 8h\n    max_age_days: 90\n")
	if _, err := Load(path); !errors.Is(err, ErrInvalid) {
		t.Fatalf("Load = %v, want ErrInvalid for both retention keys", err)
	}
}

// Retention keys the config omits stay omitted through Load and Save, so a
// later change to the defaults reaches the config. Reported values still apply
// the defaults.
func TestRetentionDefaultsAreNotWritten(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yml")
	if err := Save(path, File{Data: DataConfig{KeepWorkbench: true}}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Data.Retention != (RetentionConfig{}) {
		t.Fatalf("loaded retention = %#v, want no keys set", cfg.Data.Retention)
	}
	if err := Save(path, cfg); err != nil {
		t.Fatalf("Save loaded: %v", err)
	}
	// #nosec G304 -- test path is under t.TempDir.
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if strings.Contains(string(raw), "retention") {
		t.Fatalf("saved config = %s, want no retention keys", raw)
	}
	effective := cfg.Data.Retention.Effective()
	if effective.MaxAgeDaysValue() != 3 || effective.Enforcement != RetentionAtWrite {
		t.Fatalf("Effective = %#v, want 3 days at_write", effective)
	}
}
