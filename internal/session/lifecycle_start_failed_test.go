package session

import (
	"testing"
	"time"
)

// Kills a start-failure reason that hides a hold, or that one of the two
// display twins ranks differently.
func TestDisplayReasonStartFailed(t *testing.T) {
	now := time.Date(2026, 12, 22, 21, 0, 0, 0, time.UTC)
	later := now.Add(time.Hour).Format(time.RFC3339)
	for _, c := range []struct {
		name string
		meta map[string]string
		want string
	}{
		{"count alone", map[string]string{}, "start-failed(6)"},
		{"over a quarantine", map[string]string{"sleep_reason": "quarantine", "quarantined_until": later}, "start-failed(6)"},
		{"zero count", map[string]string{"startup_health_active_count": "0"}, ""},
		{"malformed count", map[string]string{"startup_health_active_count": "x"}, ""},
		{"wait hold", map[string]string{"wait_hold": "true"}, string(SleepReasonWaitHold)},
		{"user hold by timer", map[string]string{"held_until": later}, string(SleepReasonUserHold)},
		{"rate limit", map[string]string{"sleep_reason": "rate_limit", "quarantined_until": later}, "rate_limit"},
	} {
		t.Run(c.name, func(t *testing.T) {
			meta := map[string]string{"state": "asleep", "startup_health_active_count": "6"}
			for k, v := range c.meta {
				meta[k] = v
			}
			if got := LifecycleDisplayReason("open", meta, now); got != c.want {
				t.Errorf("metadata reason = %q, want %q", got, c.want)
			}
			info := Info{}.ApplyPatch(meta)
			if got := LifecycleDisplayReasonWithLivenessInfo(info, now, nil); got != c.want {
				t.Errorf("Info reason = %q, want %q", got, c.want)
			}
		})
	}
}
