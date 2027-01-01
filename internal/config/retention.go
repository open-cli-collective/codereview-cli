package config

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// MinRetentionMaxAge is the shortest non-zero retention window. Prune treats
// artifacts younger than an hour as possibly mid-setup, so a shorter window
// would keep nothing it could act on.
const MinRetentionMaxAge = time.Hour

// ParseRetentionMaxAge parses a retention window: a Go duration ("8h",
// "90m", "1h30m") or a whole number of days ("7d"). "0" keeps data forever.
// A non-zero window must be at least MinRetentionMaxAge.
func ParseRetentionMaxAge(raw string) (time.Duration, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return 0, fmt.Errorf("a duration such as 8h or 7d is required")
	}
	var age time.Duration
	if days, ok := strings.CutSuffix(value, "d"); ok {
		n, err := strconv.Atoi(days)
		if err != nil {
			return 0, fmt.Errorf("%q: use whole days (7d) or a duration (36h)", value)
		}
		if n < 0 || n > int(maxRetentionDays) {
			return 0, fmt.Errorf("%q is out of range", value)
		}
		age = time.Duration(n) * 24 * time.Hour
	} else {
		parsed, err := time.ParseDuration(value)
		if err != nil {
			return 0, fmt.Errorf("%q: use a duration such as 8h, 90m or 7d", value)
		}
		age = parsed
	}
	if age < 0 {
		return 0, fmt.Errorf("%q is negative", value)
	}
	if age != 0 && age < MinRetentionMaxAge {
		return 0, fmt.Errorf("%q is shorter than the %s minimum", value, FormatRetentionMaxAge(MinRetentionMaxAge))
	}
	return age, nil
}

// maxRetentionDays keeps day counts inside time.Duration's range.
const maxRetentionDays = int64(time.Duration(1<<63-1) / (24 * time.Hour))

// MaxAgeValue returns the effective retention window, from max_age or
// max_age_days, with the default when neither is set. keepForever reports an
// explicit zero, which keeps live run data indefinitely. A value that does not
// parse is an error rather than a fallback to some other window.
func (r RetentionConfig) MaxAgeValue() (maxAge time.Duration, keepForever bool, err error) {
	r = r.normalized()
	if r.MaxAge != "" {
		age, err := ParseRetentionMaxAge(r.MaxAge)
		if err != nil {
			return 0, false, invalid("data.retention.max_age %v", err)
		}
		return age, age == 0, nil
	}
	days := r.MaxAgeDaysValue()
	if days < 0 {
		return 0, false, invalid("data.retention.max_age_days %d is invalid", days)
	}
	if days == 0 {
		return 0, true, nil
	}
	return time.Duration(days) * 24 * time.Hour, false, nil
}

// FormatRetentionMaxAge renders a window the way max_age accepts it: whole
// days as "7d", anything else as a compact duration ("8h", "1h30m"), and zero
// as "0".
func FormatRetentionMaxAge(age time.Duration) string {
	if age == 0 {
		return "0"
	}
	if age%(24*time.Hour) == 0 {
		return fmt.Sprintf("%dd", age/(24*time.Hour))
	}
	text := age.String()
	if strings.HasSuffix(text, "m0s") {
		text = strings.TrimSuffix(text, "0s")
	}
	if strings.HasSuffix(text, "h0m") {
		text = strings.TrimSuffix(text, "0m")
	}
	return text
}
