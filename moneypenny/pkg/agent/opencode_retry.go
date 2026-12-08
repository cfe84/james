package agent

import (
	"net/http"
	"strconv"
	"strings"
	"time"
)

func openCodeRetryAfter(headers map[string]any, now time.Time) time.Duration {
	for _, hint := range []struct {
		name string
		unit time.Duration
	}{
		{"retry-after", time.Second},
		{"retry-after-ms", time.Millisecond},
		{"x-ms-retry-after-ms", time.Millisecond},
	} {
		for name, raw := range headers {
			if !strings.EqualFold(name, hint.name) {
				continue
			}
			value, ok := raw.(string)
			if !ok {
				continue
			}
			value = strings.TrimSpace(value)
			if n, err := strconv.ParseUint(value, 10, 32); err == nil && n > 0 {
				return time.Duration(n) * hint.unit
			}
			if hint.unit == time.Second {
				if until, err := http.ParseTime(value); err == nil && until.After(now) {
					return until.Sub(now.Truncate(time.Second))
				}
			}
		}
	}
	return 0
}
