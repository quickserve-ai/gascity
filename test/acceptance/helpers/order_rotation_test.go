package acceptancehelpers

import (
	"reflect"
	"testing"
)

func TestNeverFiredOrders(t *testing.T) {
	tests := []struct {
		name    string
		details []string
		want    []string
	}{
		{
			// The check grades every one of these lines ok.
			name: "seconds after start",
			details: []string{
				"gate-sweep: never fired (controller running 0s, within first cycle)",
				"reaper: never fired (controller running 0s, within first cycle)",
			},
			want: []string{"gate-sweep", "reaper"},
		},
		{
			// Lines from the failing run on ga-riugvm (48645482030).
			name: "a minute in, one order already late",
			details: []string{
				"dolt-health: last fired 1m ago, expected every 1m (overdue)",
				"convoy-autoclose-backstop: never fired (controller running 1m, within first cycle)",
				"gate-sweep: never fired since controller start 1m ago",
			},
			want: []string{"convoy-autoclose-backstop", "gate-sweep"},
		},
		{
			name:    "every order fired",
			details: []string{"dolt-health: last fired 1m ago, expected every 1m (overdue)", "23 other scheduled order(s) current"},
		},
		{name: "no details"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := NeverFiredOrders(tt.details); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("NeverFiredOrders() = %q, want %q", got, tt.want)
			}
		})
	}
}
