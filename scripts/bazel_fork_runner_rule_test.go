package scripts_test

import (
	"strings"
	"testing"
)

// bazelUpstreamRepository is the one repository Blacksmith runners and the
// remote-execution secrets exist for.
const bazelUpstreamRepository = "github.repository == 'gastownhall/gascity'"

// TestBazelWorkflowForkRunnerRule pins the fork carry's rule for bazel.yml
// (pl-axh9, fork #198; re-expressed at re-sync #6 after upstream #7239 folded
// bazel-test.yml into it), on every job rather than a list of them, so a job
// upstream adds or moves trips it at the next rebase: the quickserve-ai fork
// has no Blacksmith runners, and a job that asks for one sits queued there
// forever. A job on a Blacksmith label either takes the repository-aware
// runs-on (upstream's label upstream, ubuntu-latest anywhere else) or runs
// upstream only by a repository term in its if (or a mode-remote term, which
// the fork never reaches).
func TestBazelWorkflowForkRunnerRule(t *testing.T) {
	wf := readMultiLaneWorkflow(t)
	if len(wf.Jobs) == 0 {
		t.Fatalf("%s: no jobs", bazelMultiLaneWorkflow)
	}
	for id, job := range wf.Jobs {
		if !strings.Contains(job.RunsOn, "blacksmith") {
			continue
		}
		// Upstream's own two forms: Blacksmith by the owner's id, else
		// ubuntu-latest; or, on the lanes, ubuntu-latest first.
		repositoryAware := (strings.HasPrefix(job.RunsOn, "${{ github.repository_owner_id == '"+gastownhallOwnerID+"' && ") &&
			strings.HasSuffix(job.RunsOn, " || 'ubuntu-latest' }}")) ||
			strings.HasPrefix(job.RunsOn, "${{ github.repository_owner_id != '"+gastownhallOwnerID+"' && 'ubuntu-latest' || ")
		// A job whose if already requires mode remote is upstream only as
		// it stands: the fork never reaches mode remote (re-sync #7,
		// upstream's rrc-seed and rrc-verify keep their own conditions).
		upstreamOnly := strings.Contains(job.If, bazelUpstreamRepository) ||
			strings.Contains(job.If, "needs.rbe.outputs.mode == 'remote'")
		if !repositoryAware && !upstreamOnly {
			t.Errorf("job %s runs-on %q, if %q: on the fork it queues forever; give it the repository-aware runs-on or, if it needs the remote-execution secret or a Blacksmith host, %q in its if",
				id, job.RunsOn, job.If, bazelUpstreamRepository)
		}
	}
	// The required checks' jobs and the lanes they wait for must run on the
	// fork, not be skipped there: a skipped required check reads as passed.
	for _, id := range []string{"rbe", "lane", "sync-check", "gate"} {
		job, ok := wf.Jobs[id]
		if !ok {
			t.Errorf("%s: no job %s", bazelMultiLaneWorkflow, id)
			continue
		}
		if strings.Contains(job.If, bazelUpstreamRepository) {
			t.Errorf("job %s is upstream only (if %q); the fork's required checks need it", id, job.If)
		}
	}
}
