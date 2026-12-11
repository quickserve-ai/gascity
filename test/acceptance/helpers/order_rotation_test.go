package acceptancehelpers

import (
	"reflect"
	"testing"
)

func TestNeverFiredOrders(t *testing.T) {
	// The wording of each line is the check's own, from the run on ga-riugvm
	// (48645482030, attempt 1).
	tests := []struct {
		name    string
		details []string
		except  []string
		want    []string
	}{
		{
			name: "seconds after start: the check grades every line ok",
			details: []string{
				"gate-sweep: never fired (controller running 9s, within first cycle)",
				"reaper: never fired (controller running 9s, within first cycle)",
				"mol-dog-stale-db: never fired (controller running 9s, within first cycle)",
			},
			except: []string{"mol-dog-stale-db"},
			want:   []string{"gate-sweep", "reaper"},
		},
		{
			name: "a minute in: one order is already late",
			details: []string{
				"dolt-health: last fired 1m ago, expected every 1m (overdue)",
				"gate-sweep: never fired since controller start 1m ago",
			},
			want: []string{"gate-sweep"},
		},
		{
			name:    "rotation done: only the cron order has not fired",
			details: []string{"mol-dog-stale-db: never fired (controller running 3m, within first cycle)"},
			except:  []string{"mol-dog-stale-db"},
		},
		{
			name:    "fired orders and the trailing count are not listed",
			details: []string{"dolt-health: last fired 1m ago, expected every 1m (overdue)", "23 other scheduled order(s) current"},
		},
		{name: "no details"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := NeverFiredOrders(tt.details, tt.except...); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("NeverFiredOrders() = %q, want %q", got, tt.want)
			}
		})
	}
}
