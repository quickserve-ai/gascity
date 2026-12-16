package beads

import (
	"context"
	"slices"
	"testing"

	beadslib "github.com/steveyegge/beads"
	"github.com/steveyegge/beads/issueops"
)

// readyPrefilterStorage is the List-answering veto fake plus a Ready frontier,
// and it records every candidate id the veto's ReadEdges asks about, so a test
// can see which candidates the work-outcome veto actually paid for.
type readyPrefilterStorage struct {
	*readyOutcomeFanoutListStorage
	frontier []*beadslib.Issue
	edgeIDs  []string
}

func (f *readyPrefilterStorage) IssueReader() (issueops.Reader, error) {
	inner, err := f.readyOutcomeFanoutListStorage.IssueReader()
	if err != nil {
		return nil, err
	}
	return readyPrefilterReader{Reader: inner, parent: f}, nil
}

func (f *readyPrefilterStorage) EdgeReader() (issueops.EdgeReader, error) {
	inner, err := f.readyOutcomeFanoutListStorage.EdgeReader()
	if err != nil {
		return nil, err
	}
	return readyPrefilterEdges{EdgeReader: inner, parent: f}, nil
}

type readyPrefilterReader struct {
	issueops.Reader
	parent *readyPrefilterStorage
}

func (r readyPrefilterReader) Ready(context.Context, issueops.ReadyRequest) (issueops.IssuePage, error) {
	var page issueops.IssuePage
	for _, issue := range r.parent.frontier {
		cp := *issue
		page.Items = append(page.Items, &issueops.IssueWithCounts{Issue: &cp})
	}
	return page, nil
}

type readyPrefilterEdges struct {
	issueops.EdgeReader
	parent *readyPrefilterStorage
}

func (e readyPrefilterEdges) ReadEdges(ctx context.Context, req issueops.EdgeReadRequest) (issueops.EdgeReadResult, error) {
	e.parent.edgeIDs = append(e.parent.edgeIDs, req.IDs...)
	return e.EdgeReader.ReadEdges(ctx, req)
}

func readyPrefilterCandidate(id, assignee string) *beadslib.Issue {
	return &beadslib.Issue{ID: id, Status: beadslib.StatusOpen, IssueType: "task", Assignee: assignee}
}

func newReadyPrefilterStorage() *readyPrefilterStorage {
	return &readyPrefilterStorage{
		readyOutcomeFanoutListStorage: &readyOutcomeFanoutListStorage{
			edges: map[string][]*beadslib.Dependency{
				"gc-mine-vetoed":  {fanoutEdge("gc-mine-vetoed", "gc-blocker-blocked")},
				"gc-theirs-gated": {fanoutEdge("gc-theirs-gated", "gc-blocker-open")},
			},
			issues: map[string]*beadslib.Issue{
				"gc-blocker-blocked": fanoutIssue("gc-blocker-blocked", beadslib.StatusClosed, fanoutBlockedMeta),
				"gc-blocker-open":    fanoutIssue("gc-blocker-open", beadslib.StatusOpen, ""),
			},
		},
		frontier: []*beadslib.Issue{
			readyPrefilterCandidate("gc-mine-vetoed", ""),
			readyPrefilterCandidate("gc-mine-a", ""),
			readyPrefilterCandidate("gc-theirs-gated", "someone"),
			readyPrefilterCandidate("gc-mine-b", ""),
		},
	}
}

func unassignedOnly(b Bead) bool { return b.Assignee == "" }

// TestNativeDoltStoreReadyPrefilterRunsTheVetoOnlyOnSurvivors pins ga-yysbeu's
// reorder: a caller's row predicate (gc ready's --unassigned and friends) runs
// on the candidates BEFORE the work-outcome veto, so the veto reads edges and
// blockers only for rows the caller will keep. On a 4,565-row frontier where
// the caller keeps 23, that is the difference between 32 s and well under one.
// The answer must be the one the caller would get by filtering afterwards.
func TestNativeDoltStoreReadyPrefilterRunsTheVetoOnlyOnSurvivors(t *testing.T) {
	storage := newReadyPrefilterStorage()
	store := newNativeDoltStoreForTest(storage)
	got, err := store.Ready(ReadyQuery{Prefilter: &ReadyPrefilter{Keep: unassignedOnly}})
	if err != nil {
		t.Fatalf("Ready with prefilter: %v", err)
	}
	if ids := readyOutcomeFanoutIDs(got); !slices.Equal(ids, []string{"gc-mine-a", "gc-mine-b"}) {
		t.Errorf("Ready with prefilter = %v, want [gc-mine-a gc-mine-b]", ids)
	}
	if slices.Contains(storage.edgeIDs, "gc-theirs-gated") {
		t.Errorf("the veto read edges for %v, including gc-theirs-gated, a row the prefilter drops", storage.edgeIDs)
	}

	// Same answer as reading everything and filtering afterwards.
	plain := newReadyPrefilterStorage()
	all, err := newNativeDoltStoreForTest(plain).Ready()
	if err != nil {
		t.Fatalf("Ready without prefilter: %v", err)
	}
	var after []Bead
	for _, b := range all {
		if unassignedOnly(b) {
			after = append(after, b)
		}
	}
	if !slices.Equal(readyOutcomeFanoutIDs(after), readyOutcomeFanoutIDs(got)) {
		t.Errorf("prefiltered %v != filtered afterwards %v", readyOutcomeFanoutIDs(got), readyOutcomeFanoutIDs(after))
	}
}

// TestNativeDoltStoreReadyPrefilterKeepsTheLimitAfterTheVeto: filtering early
// is safe, truncating before the veto is not (navani, 2026-12-16). With a
// limit of 1 the vetoed first survivor must be skipped and the next one served.
func TestNativeDoltStoreReadyPrefilterKeepsTheLimitAfterTheVeto(t *testing.T) {
	store := newNativeDoltStoreForTest(newReadyPrefilterStorage())
	got, err := store.Ready(ReadyQuery{Limit: 1, Prefilter: &ReadyPrefilter{Keep: unassignedOnly}})
	if err != nil {
		t.Fatalf("Ready: %v", err)
	}
	if ids := readyOutcomeFanoutIDs(got); !slices.Equal(ids, []string{"gc-mine-a"}) {
		t.Errorf("Ready(limit 1) = %v, want [gc-mine-a]: the vetoed gc-mine-vetoed is skipped before the limit cuts", ids)
	}
}
