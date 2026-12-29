package scripts_test

import (
	"strings"
	"testing"
)

// bazelUpstreamRepository is the one repository Blacksmith runners and the
// remote-execution secrets exist for.
const bazelUpstreamRepository = "github.repository == 'gastownhall/gascity'"

// forkRunnerLabel is the GitHub-hosted runner of the fork's own Bazel jobs. It
// is pinned: on ubuntu-26.04, which ubuntu-latest became on 2026-11-17, the
// hermetic LLVM linker Bazel uses cannot start (no libxml2.so.2).
const forkRunnerLabel = "ubuntu-24.04"

// TestBazelWorkflowForkRunnerRule pins the fork carry's rule for bazel.yml
// (pl-axh9, fork #198; re-expressed at re-sync #6 after upstream #7239 folded
// bazel-test.yml into it), on every job rather than a list of them, so a job
// upstream adds or moves trips it at the next rebase: the quickserve-ai fork
// has no Blacksmith runners, and a job that asks for one sits queued there
// forever. A job on a Blacksmith label either takes the repository-aware
// runs-on (upstream's label upstream, forkRunnerLabel anywhere else) or runs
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
		// forkRunnerLabel; or, on the lanes, forkRunnerLabel first.
		repositoryAware := (strings.HasPrefix(job.RunsOn, "${{ github.repository_owner_id == '"+gastownhallOwnerID+"' && ") &&
			strings.HasSuffix(job.RunsOn, " || '"+forkRunnerLabel+"' }}")) ||
			strings.HasPrefix(job.RunsOn, "${{ github.repository_owner_id != '"+gastownhallOwnerID+"' && '"+forkRunnerLabel+"' || ")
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

// TestBazelWorkflowForkUnitLaneSwap pins the fork's unit-lane swapfile
// (ga-l0b72a.3). Without it the 16 GB GitHub-hosted runner runs out of memory
// at nogo on //cmd/gc:gc_test and the VM shuts the runner down, so the unit
// lane never concludes on the fork. The step must run on the fork only, and
// before the lane's bazel step, and the bazel step caps the fork's unit lane
// at two locally executed actions (the swap alone did not hold it). Since
// ga-ltp626 the fork tests //cmd/gc/... in its own unit-gc lane, so both
// guards key on unit-gc. The bazel step puts its options right after the
// command word, never after the targets: the fork's unit command has a "--",
// after which every word is a target pattern.
func TestBazelWorkflowForkUnitLaneSwap(t *testing.T) {
	wf := readMultiLaneWorkflow(t)
	job, ok := wf.Jobs["lane"]
	if !ok {
		t.Fatalf("%s: no job lane", bazelMultiLaneWorkflow)
	}
	swap, test := -1, -1
	for i, step := range job.Steps {
		switch {
		case step.Name == "Fork runner swap for the unit-gc lane":
			swap = i
			if !strings.Contains(step.If, "github.repository != 'gastownhall/gascity'") || !strings.Contains(step.If, "matrix.lane == 'unit-gc'") {
				t.Errorf("swap step if %q: must be fork-only and unit-gc-lane-only", step.If)
			}
			if !strings.Contains(step.Run, "swapon /swapfile-bazel") {
				t.Errorf("swap step does not enable /swapfile-bazel:\n%s", step.Run)
			}
		case step.ID == "test":
			test = i
			if step.Env["FORK_RUNNER"] != "${{ github.repository != 'gastownhall/gascity' }}" {
				t.Errorf("bazel test step env FORK_RUNNER = %q; want the fork-only repository test", step.Env["FORK_RUNNER"])
			}
			if !strings.Contains(step.Run, `if [ "$FORK_RUNNER" = true ] && [ "$LANE" = unit-gc ]; then`) || !strings.Contains(step.Run, "opts+=(--local_resources=cpu=2)") {
				t.Errorf("bazel test step does not cap the fork's unit-gc lane at --local_resources=cpu=2:\n%s", step.Run)
			}
			if !strings.Contains(step.Run, `bazel "${args[0]}" "${opts[@]}" "${args[@]:1}"`) {
				t.Errorf("bazel test step must pass its options right after the command word, before any \"--\":\n%s", step.Run)
			}
		}
	}
	if swap < 0 {
		t.Fatalf("job lane has no %q step", "Fork runner swap for the unit-gc lane")
	}
	if test < 0 || swap > test {
		t.Errorf("swap step (index %d) must come before the bazel test step (index %d)", swap, test)
	}
}

// TestBazelForkIntegrationLaneFitsItsRunner (fork carry, ga-j63b79): the
// nightly's full integration lane runs on the fork's 4 vCPU runner with no
// remote workers. Without tmux, lsof and ssh its tests skip or fail, and with
// several shards at once their waits run out: one shard at a time passed 14 of
// 14, four at once 7 of 14 (runs 51233554058 and 51218432705).
func TestBazelForkIntegrationLaneFitsItsRunner(t *testing.T) {
	const toolsIf = "(matrix.lane == 'integration' || matrix.lane == 'integration-packages' || matrix.lane == 'integration-packages-realtime' || matrix.lane == 'integration-smoke') && " +
		"(needs.rbe.outputs.mode == 'cache' || needs.rbe.outputs.mode == 'local' || steps.bazel-fallback.outcome == 'success')"
	const capBlock = `if [ "$FORK_RUNNER" = true ] && [ "$LANE" = integration ]; then
  opts+=(--local_test_jobs=1)
fi
`
	var tools, capped bool
	for _, step := range readMultiLaneWorkflow(t).Jobs["lane"].Steps {
		switch {
		case step.Name == "Host tools for locally run integration tests":
			tools = true
			if step.If != toolsIf {
				t.Errorf("host tools step if %q; want %q", step.If, toolsIf)
			}
		case step.ID == "test":
			capped = strings.Contains(step.Run, capBlock)
		}
	}
	if !tools {
		t.Error("job lane has no host tools step")
	}
	if !capped {
		t.Errorf("the bazel test step does not run the fork's integration lane one shard at a time; want this block:\n%s", capBlock)
	}
}
