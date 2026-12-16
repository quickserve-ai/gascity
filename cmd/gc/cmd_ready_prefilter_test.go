package main

import (
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/beads/splittest"
)

// readyPrefilterRecordingStore records the ReadyQuery each leg is asked.
type readyPrefilterRecordingStore struct {
	beads.Store
	queries *[]beads.ReadyQuery
}

func (s readyPrefilterRecordingStore) Ready(query ...beads.ReadyQuery) ([]beads.Bead, error) {
	var q beads.ReadyQuery
	if len(query) > 0 {
		q = query[0]
	}
	*s.queries = append(*s.queries, q)
	return s.Store.Ready(query...)
}

// TestReadyHandsItsRowFiltersToEveryLegAsAPrefilter pins ga-yysbeu's reorder on
// the CLI side: gc ready's own row filters reach every leg's Ready as a
// prefilter, so a store's work-outcome veto runs only on rows the CLI will
// keep. The prefilter must agree row for row with filterReadyBeads, which still
// runs over the merged set afterwards.
func TestReadyHandsItsRowFiltersToEveryLegAsAPrefilter(t *testing.T) {
	var queries []beads.ReadyQuery
	legs := []readyLeg{
		readyTestLeg("city", readyPrefilterRecordingStore{Store: splittest.NewWorkStore(t, "gc"), queries: &queries}),
		readyTestLeg("rig", readyPrefilterRecordingStore{Store: splittest.NewWorkStore(t, "ra"), queries: &queries}),
	}
	opts := readyOpts{
		unassigned:     true,
		excludeTypes:   []string{"epic"},
		excludeLabels:  []string{"hold:mayor"},
		metadataFields: []string{"gc.routed_to"},
	}
	if _, err := readyBeadsForOpts(legs, opts); err != nil {
		t.Fatalf("gc ready: %v", err)
	}
	if len(queries) != len(legs) {
		t.Fatalf("recorded %d Ready calls over %d legs", len(queries), len(legs))
	}
	filters, err := parseMetadataFieldFilters(opts.metadataFields)
	if err != nil {
		t.Fatal(err)
	}
	samples := []beads.Bead{
		{ID: "gc-routed", Type: "task", Metadata: map[string]string{"gc.routed_to": "pool"}},
		{ID: "gc-unrouted", Type: "task"},
		{ID: "gc-assigned", Type: "task", Assignee: "worker-1", Metadata: map[string]string{"gc.routed_to": "pool"}},
		{ID: "gc-epic", Type: "epic", Metadata: map[string]string{"gc.routed_to": "pool"}},
		{ID: "gc-held", Type: "task", Labels: []string{"hold:mayor"}, Metadata: map[string]string{"gc.routed_to": "pool"}},
	}
	for i, q := range queries {
		if q.Prefilter == nil || q.Prefilter.Keep == nil {
			t.Fatalf("leg %d was asked Ready with no prefilter; its veto would run over every candidate", i)
		}
		if q.TierMode != beads.FederatedReadTier {
			t.Errorf("leg %d tier = %v, want the federated tier", i, q.TierMode)
		}
		for _, b := range samples {
			want := len(filterReadyBeads([]beads.Bead{b}, opts, filters)) == 1
			if got := q.Prefilter.Keep(b); got != want {
				t.Errorf("leg %d prefilter keeps %s = %v, filterReadyBeads says %v", i, b.ID, got, want)
			}
		}
	}
}

// TestReadyWithNoRowFiltersSendsNoPrefilter: a bare gc ready keeps the zero
// ready question it always asked.
func TestReadyWithNoRowFiltersSendsNoPrefilter(t *testing.T) {
	var queries []beads.ReadyQuery
	legs := []readyLeg{readyTestLeg("city", readyPrefilterRecordingStore{Store: splittest.NewWorkStore(t, "gc"), queries: &queries})}
	if _, err := readyBeadsForOpts(legs, readyOpts{}); err != nil {
		t.Fatalf("gc ready: %v", err)
	}
	if len(queries) != 1 || queries[0].Prefilter != nil {
		t.Fatalf("queries = %+v, want one with no prefilter", queries)
	}
}
