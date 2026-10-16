package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	convoycore "github.com/gastownhall/gascity/internal/convoy"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/git"
	"github.com/gastownhall/gascity/internal/pathutil"
	"github.com/gastownhall/gascity/internal/sling"
	"github.com/gastownhall/gascity/internal/workdir"
)

// reapDecision records one worktree the reaper acted on or declined to act on,
// for the dry-run report and event stream.
type reapDecision struct {
	BeadID string
	Path   string
	Rig    string
	Branch string
	// Reason explains a protected decision (why the worktree was left in
	// place). Empty for a reap/would-reap decision.
	Reason string
}

// reapReport is the outcome of one reapClosedBeadWorktrees pass. Reaped holds
// the worktrees removed (or, in dry-run, the ones that would be removed);
// Protected holds worktrees left in place with the reason (too young/quarantined,
// used within the quiet period, referenced by a non-terminal bead in another
// molecule, live process, active session, unsafe git state, or an
// indeterminate age/last-use/liveness/borrow-veto scan).
type reapReport struct {
	Reaped    []reapDecision
	Protected []reapDecision
	DryRun    bool
}

// reapClosedBeadWorktrees discovers per-bead git worktrees under
// <worktrees root>/<rig>/, the configured worktrees root
// (workdir.WorktreesRoot), and removes any whose associated bead is closed
// and that pass every safety gate. It returns a reapReport describing what was
// reaped and what was protected.
//
// Discovery is authoritative at any nesting depth: for each rig it runs
// `git worktree list --porcelain` from the rig's own repository (the repo that
// owns these worktrees, per worktree-setup.sh's `git -C <rig> worktree add`),
// rather than a single-level directory scan. Per-bead worktrees are nested
// under agent-home directories (depth-2, sometimes deeper); the old
// os.ReadDir(.gc/worktrees/<rig>/) scan saw only the agent homes and reaped
// nothing (gastownhall/gascity#4492 root cause A).
//
// Safety gates, in order, all fail closed toward keeping the worktree:
//  1. Named agent-home directories are never removed.
//  2. The bead named by the worktree must exist and be closed.
//  3. Freshness quarantine: a worktree younger than
//     cfg.Daemon.AutoReapClosedBeadWorktreesMinAge is exempt, protecting
//     against the race between worktree creation and its owning bead's
//     work-dir metadata being stamped by the next reconcile pass. An
//     indeterminate age (the ".git" pointer file cannot be stat'd) protects.
//     Quiet period, in the same pass: a worktree used more recently than
//     cfg.Daemon.AutoReapClosedBeadWorktreesQuietPeriod is exempt
//     (worktreeLastActivity). It covers what gate 6 cannot see: a seat whose
//     resident process sits in its home and works in the tree through
//     short-lived shell calls (pl-4fj). An indeterminate last use or a
//     misconfigured period protects, and the gate runs again immediately
//     before removal (after the borrow-veto query and every other blocking
//     step), on every caller's path, dry-run included.
//     What it does NOT guarantee (see quietPeriodReason): it sees only
//     changes to its four sampled paths (the worktree root directory and the
//     gitdir's HEAD, index and logs/HEAD). A reader moves none of them, and
//     neither does some writing, e.g. appending to an existing git-ignored
//     file in an existing subdirectory, which gate 4 also ignores; such a
//     seat is not protected by it past the quiet period. The final check and
//     the removal are not atomic with an agent already running, and it
//     trusts the wall clock. A shared exclusion mechanism that closes these
//     is follow-on pl-r561.
//  4. Git state: no authored uncommitted changes and no commits that removing
//     the worktree would orphan — commits reachable from no branch, tag, or
//     remote-tracking ref (git.HasUnreachableCommitsResult). The test is
//     deliberately reachability, not push state: `git worktree remove`
//     deletes the checkout, not refs/heads. Gating on push state instead made
//     the reaper a no-op for exactly the worktrees it exists to collect,
//     because a merge queue that deletes the merged branch from origin leaves
//     every merged bead's HEAD permanently unreached by any remote ref
//     (gastownhall/gascity ga-uh1m). gc's own provisioning sediment is not
//     authored work (ga-pi0rzc), and stashes are deliberately not consulted
//     (ga-gsfxag) — see gitSafetyReason. A failed probe protects the tree.
//     This is the CHEAP, LOCAL gate (two git subprocesses against the
//     worktree itself), so it runs before the two expensive signals below;
//     a candidate it protects never triggers them (ga-singc6).
//  5. Borrow-veto scan: batched once per rig per tick over the candidates
//     that survived gate 4, this finds any non-terminal bead — in any
//     molecule — whose gc.work_dir/work_dir metadata still points at the
//     worktree's path and protects it if so. It is a full List of the rig's
//     store (for a hub-backed rig, a remote scan of every open issue and
//     wisp). A query error protects every remaining candidate in that rig's
//     tick.
//  6. Liveness: no live process cwd and no active-session working directory may
//     sit at or beneath the worktree. If the liveness scan is indeterminate
//     (no /proc and no usable fallback), NOTHING is reaped this pass — the
//     reaper cannot prove any tree is idle (root cause B: closed-bead !=
//     end-of-use). The scan is a host-wide process-table enumeration (/proc,
//     or lsof where /proc is absent) and is gathered LAZILY, at most once per
//     pass, and only when a candidate actually reaches this gate — see the
//     ga-singc6 note at the gather site.
//
// Gate order never changes WHICH worktrees are reaped — a worktree is reaped
// only when every gate passes and protected when any gate protects — it only
// decides which reason is recorded and how much the pass costs. Cheap and
// local runs before expensive and remote.
//
// When dryRun is true the reaper performs all discovery and classification and
// emits bead.worktree.reap_skipped events describing what it would reap and
// what it protected, but removes nothing. liveSessionDirs is the active-session
// working-directory set the liveness gate cross-checks against, alongside the
// authoritative /proc cwd scan.
//
// skips carries skip-reporting history across sweeps so an unchanged decision
// is announced once rather than on every tick; a nil tracker reports every
// skip. It never changes what is reaped or what the returned report contains —
// see reapSkipTracker.
//
// rigStores is spelled that way on purpose: the obvious `rigBeadStores` is
// residency-boundary vocabulary (a:rigBeadStores), and ast:vocabulary-alias
// guards that NAME without type resolution, so an unrelated parameter carrying
// it counts as a store-enumeration site. See the alias-rule block in
// scripts/residency-boundary-patterns.txt.
func reapClosedBeadWorktrees(
	cityPath string,
	cfg *config.City,
	rigStores map[string]beads.Store,
	liveSessionDirs []string,
	dryRun bool,
	rec events.Recorder,
	skips *reapSkipTracker,
	stderr io.Writer,
) reapReport {
	return reapClosedBeadWorktreesGuarded(cityPath, cfg, rigStores, liveSessionDirs, dryRun, rec, skips, stderr, nil)
}

// reapPreRemoval is the re-verification a caller whose pass can run long and
// concurrently with the controller tick asks for immediately before each real
// removal (ga-yuiof4 item 3). The background reaper lane is that caller: a
// pass can take as long as its slowest store call, and ticks keep starting
// sessions meanwhile, so verdicts gathered at the pass's gates can be stale by
// the time the candidate's turn to be removed comes. Every check here fails
// CLOSED: an error, an indeterminate answer or a changed answer protects the
// worktree.
//
// A nil *reapPreRemoval (every inline and one-shot caller) changes nothing.
type reapPreRemoval struct {
	// ctx is the pass ctx: removal is refused once it is done, and each
	// removal's git deadline (reaperGitTimeout) derives from it. nil is never
	// done.
	ctx context.Context
	// freshStores are UNCACHED stores keyed by rig, for a fresh bead-status
	// Get right before removal. A rig with no entry protects.
	freshStores map[string]beads.Store
	// stillEnabled reports whether real removal is still configured NOW (a
	// reload may have turned it off or flipped to dry-run). nil protects.
	stillEnabled func() bool
	// currentSessionDirs returns the most recent open-session working-dir set
	// the controller has published, read without blocking on any store, and
	// whether that publication is VALID (the latest tick's session read
	// succeeded). It is checked in ADDITION to the pass's own liveSessionDirs;
	// an invalid publication protects every candidate. nil means none.
	currentSessionDirs func() ([]string, bool)
	// livenessMaxAge bounds how long before the removal decision the
	// process-table scan used for it may have STARTED; an older scan is
	// re-gathered, and one that is still too old when it returns protects.
	livenessMaxAge time.Duration
	// startFence is the session-start generation fence: removal runs under
	// it, and only if no controller session start began, ended or is in
	// flight since the liveness scan used for the decision started. nil
	// removes unfenced.
	startFence *sessionStartFence
}

// reapPreRemovalLivenessMaxAge bounds how long before a removal decision the
// liveness scan used for it may have started. It does not have to be small:
// sessions the controller starts while a pass runs are covered exactly by the
// session-start fence (sessionStartFence), not by scan freshness, so this only
// has to beat the old inline baseline, where ONE scan served the whole pass —
// a pass that could itself run tens of seconds. On darwin the scan is a
// host-wide lsof (about 5s median, up to ~48s on a slow host, ga-singc6);
// 60s lets one scan serve a batch of candidates without re-running lsof back
// to back. Tests shrink it.
var reapPreRemovalLivenessMaxAge = 60 * time.Second

// reapClosedBeadWorktreesGuarded is reapClosedBeadWorktrees with an optional
// pre-removal re-verification (see reapPreRemoval). It only ever ADDS reasons
// to protect; with pre == nil it is exactly reapClosedBeadWorktrees.
func reapClosedBeadWorktreesGuarded(
	cityPath string,
	cfg *config.City,
	rigStores map[string]beads.Store,
	liveSessionDirs []string,
	dryRun bool,
	rec events.Recorder,
	skips *reapSkipTracker,
	stderr io.Writer,
	pre *reapPreRemoval,
) reapReport {
	report := reapReport{DryRun: dryRun}
	if stderr == nil {
		stderr = io.Discard
	}
	if rec == nil {
		rec = events.Discard
	}
	if cfg == nil || len(rigStores) == 0 {
		return report
	}

	skips.beginPass()
	defer skips.endPass()

	// Build a guard set of session home names so agent template directories
	// are never touched.
	sessionHomes := make(map[string]bool, len(cfg.Agents))
	for i := range cfg.Agents {
		if name := cfg.Agents[i].BindingQualifiedName(); name != "" {
			sessionHomes[name] = true
		}
	}

	// Authoritative liveness signal, gathered at most ONCE for the whole pass
	// and only on demand. When the scan is indeterminate the reaper protects
	// every candidate (fail closed).
	//
	// ga-singc6: this used to run unconditionally, before discovering whether
	// any reap candidate existed. On darwin the scan is a host-wide
	// `lsof -a -d cwd` over the entire process table, executed inline in the
	// controller's reconciler tick — and that tick is the city's clock (orders
	// dispatch once per tick). Measured over 70h of reconciler-trace records:
	// this phase ran on 99.9% of ticks while the fleet usually had ZERO eligible
	// candidates (six worktrees, none reapable), and on a slow host it grew from
	// a 5s median to 48s, accounting for ~73% of tick inflation. Gathering it
	// lazily removes the cost entirely in the common zero-candidate case and
	// changes nothing about the verdict: every candidate that reaches the gate
	// still sees the same scan, and an indeterminate scan still protects all.
	var (
		live         liveWorktreeState
		liveGathered bool
		liveAt       time.Time
		// liveGen is the session-start fence generation read as the scan in
		// hand started (see sessionStartFence).
		liveGen uint64
	)
	liveness := func() liveWorktreeState {
		if liveGathered {
			return live
		}
		// Stamped at scan START: the scan describes the process table as of
		// no later than this, so an age measured from here never flatters it.
		// The fence generation is read first, so a start that begins during
		// the scan moves the generation past liveGen.
		if pre != nil {
			liveGen = pre.startFence.generation()
		}
		liveAt = time.Now()
		live = collectLiveWorktreeStateFn()
		liveGathered = true
		if live.scanned && live.source != "" && live.source != liveScanSourceProc {
			// Name the mechanism when it is not the primary one, so a reap
			// decision made on a fallback scan is not indistinguishable from one
			// made on /proc.
			fmt.Fprintf(stderr, "reapClosedBeadWorktrees: liveness scanned via %s (/proc unavailable)\n", live.source) //nolint:errcheck
		}
		return live
	}

	wtRoot := workdir.WorktreesRoot(cityPath)

	for rigName, store := range rigStores {
		if store == nil {
			continue
		}
		rigRoot := rigRootByName(cfg, rigName)
		if rigRoot == "" {
			// No configured filesystem path for this rig — cannot resolve the
			// owning repository, so we cannot safely enumerate or remove.
			continue
		}
		rigWorktreeDir := filepath.Join(wtRoot, rigName)

		// discoverWorktreeLiveness is the shared discovery boundary: it
		// enumerates every worktree git knows about for this rig — including
		// ones outside .gc/worktrees entirely — and pass 1 below narrows that
		// to gc-owned candidates before anything is ever reaped. It gets the
		// session-dir set the pass already holds but not the host scan, which
		// ga-singc6 defers, and with an unscanned live state it reports no
		// liveness from either input. Both are applied at the gate in pass 2 —
		// worktreeIsLive, the predicate discovery applies, against the lazily
		// gathered scan and these same liveSessionDirs — so a pass that yields
		// no candidate never enumerates the host's process table.
		worktrees, err := discoverWorktreeLiveness(rigRoot, liveWorktreeState{}, liveSessionDirs)
		if err != nil {
			fmt.Fprintf(stderr, "reapClosedBeadWorktrees: listing worktrees for rig %s (%s): %v\n", rigName, rigRoot, err) //nolint:errcheck
			continue
		}

		// Pass 1: discover reap-eligible candidates — closed bead, and old
		// enough to be past the quarantine (FR-5) and quiet period. Every other gate
		// (git safety, borrow-veto, liveness) waits until the rig's candidates
		// are known, so the borrow-veto scan below can run as a single batched
		// query per rig (FR-3) instead of once per worktree.
		var candidates []reapCandidate
		for _, wt := range worktrees {
			worktreePath := wt.Path

			// Only per-bead worktrees under this rig's .gc/worktrees/<rig>/
			// subtree are in scope. This excludes the rig's main working tree
			// and any worktree checked out elsewhere.
			if !pathutil.PathWithin(rigWorktreeDir, worktreePath) || pathutil.SamePath(rigWorktreeDir, worktreePath) {
				continue
			}
			// Defense in depth: never act on a path that is not strictly under
			// the city worktree root.
			if !isStrictlyUnderDir(wtRoot, worktreePath) {
				continue
			}

			base := filepath.Base(worktreePath)

			// Session home guard: never touch agent template directories.
			if sessionHomes[base] {
				continue
			}

			// Resolve which bead this worktree belongs to from its path.
			beadID := extractBeadIDFromWorktreePath(cfg, rigWorktreeDir, worktreePath)
			if beadID == "" {
				continue
			}

			// Confirm the bead exists and is closed in this rig's store.
			bead, err := store.Get(beadID)
			if err != nil || bead.Status != "closed" {
				// ErrNotFound, transient error, or bead not yet closed — skip.
				continue
			}

			// Freshness quarantine (FR-5): a worktree younger than the
			// configured minimum age is exempt from reaping, protecting
			// against the race between worktree creation and its owning
			// bead's work-dir metadata being stamped by the next reconcile
			// pass. Age is fail-closed — an indeterminate age protects.
			minAge := cfg.Daemon.AutoReapClosedBeadWorktreesMinAge()
			age, ok := computeWorktreeAge(worktreePath)
			reason := ""
			switch {
			case !ok:
				reason = "worktree age indeterminate (failing closed)"
			case minAge > 0 && age < minAge:
				reason = fmt.Sprintf("worktree too young to reap (quarantine): min_age=%s", minAge)
			default:
				reason = quietPeriodReason(worktreePath, &cfg.Daemon)
			}
			if reason != "" {
				branch, _ := git.New(worktreePath).CurrentBranch()
				if skips.shouldSurface(worktreePath, reason) {
					fmt.Fprintf(stderr, //nolint:errcheck
						"reapClosedBeadWorktrees: protecting %s (bead %s closed but %s)\n",
						worktreePath, beadID, reason,
					)
					recordReapSkipped(rec, beadID, worktreePath, rigName, reason)
				}
				report.Protected = append(report.Protected, reapDecision{
					BeadID: beadID, Path: worktreePath, Rig: rigName, Branch: branch, Reason: reason,
				})
				continue
			}

			candidates = append(candidates, reapCandidate{beadID: beadID, worktreePath: worktreePath})
		}

		if len(candidates) == 0 {
			continue
		}

		// Git safety gate FIRST (ga-singc6). It is local and cheap — two git
		// subprocesses against the worktree — while the two gates after it are
		// a full remote store scan and a host-wide process-table scan. On the
		// live fleet a single worktree sat protected by this gate for 11 hours
		// (a repo-global stash, ga-gsfxag) and every ~20s tick paid the store
		// scan and the process scan anyway, for a verdict this gate had already
		// reached. Protecting here costs nothing downstream: a candidate that
		// fails git safety is dropped before either expensive signal is asked
		// for. Verdict-neutral — see the gate-order note in the doc comment.
		survivors := make([]reapCandidate, 0, len(candidates))
		for _, c := range candidates {
			reason := gitSafetyReason(c.worktreePath)
			if reason == "" {
				survivors = append(survivors, c)
				continue
			}
			branch, _ := git.New(c.worktreePath).CurrentBranch()
			if skips.shouldSurface(c.worktreePath, reason) {
				fmt.Fprintf(stderr, //nolint:errcheck
					"reapClosedBeadWorktrees: protecting %s (bead %s closed but %s)\n",
					c.worktreePath, c.beadID, reason,
				)
				recordReapSkipped(rec, c.beadID, c.worktreePath, rigName, reason)
			}
			report.Protected = append(report.Protected, reapDecision{
				BeadID: c.beadID, Path: c.worktreePath, Rig: rigName, Branch: branch, Reason: reason,
			})
		}
		candidates = survivors
		if len(candidates) == 0 {
			continue
		}

		// Borrow-veto scan (FR-1/FR-2/FR-3): one batched query for every
		// surviving candidate in this rig instead of one query per candidate.
		// A query error fails closed — every remaining candidate in this
		// rig's tick is protected (NFR-1).
		referencingBeads, listErr := scanBorrowVetoReferences(store, candidates)
		if listErr != nil {
			reason := fmt.Sprintf("borrow-veto scan failed (failing closed): %v", listErr)
			for _, c := range candidates {
				branch, _ := git.New(c.worktreePath).CurrentBranch()
				if skips.shouldSurface(c.worktreePath, reason) {
					fmt.Fprintf(stderr, //nolint:errcheck
						"reapClosedBeadWorktrees: protecting %s (bead %s closed but %s)\n",
						c.worktreePath, c.beadID, reason,
					)
					recordReapSkipped(rec, c.beadID, c.worktreePath, rigName, reason)
				}
				report.Protected = append(report.Protected, reapDecision{
					BeadID: c.beadID, Path: c.worktreePath, Rig: rigName, Branch: branch, Reason: reason,
				})
			}
			continue
		}

		// Pass 2: apply the borrow-veto verdict, then the liveness gate, to
		// each surviving candidate. Git safety already ran above.
		for _, c := range candidates {
			worktreePath := c.worktreePath
			beadID := c.beadID

			// Borrow-veto (FR-1/FR-2/FR-7): protect when any non-terminal
			// bead — regardless of molecule — still references this path via
			// work-dir metadata.
			reason := ""
			if refs := referencingBeads[worktreePath]; len(refs) > 0 {
				reason = fmt.Sprintf("borrow-veto: referenced by non-terminal bead(s) %s", strings.Join(refs, ", "))
			}

			// Liveness gate (fail closed). Protect the tree when a live process
			// or active session is working in it, or when liveness could not be
			// determined at all. The scan is gathered here on first use and
			// shared by every later candidate in the pass.
			if reason == "" {
				live := liveness()
				switch {
				case !live.scanned:
					reason = "liveness scan unavailable (failing closed, protecting all)"
				default:
					if isLive, why := worktreeIsLive(worktreePath, live, liveSessionDirs); isLive {
						reason = "live: " + why
					}
				}
			}

			branch, _ := git.New(worktreePath).CurrentBranch()

			if reason != "" {
				if skips.shouldSurface(worktreePath, reason) {
					fmt.Fprintf(stderr, //nolint:errcheck
						"reapClosedBeadWorktrees: protecting %s (bead %s closed but %s)\n",
						worktreePath, beadID, reason,
					)
					recordReapSkipped(rec, beadID, worktreePath, rigName, reason)
				}
				report.Protected = append(report.Protected, reapDecision{
					BeadID: beadID, Path: worktreePath, Rig: rigName, Branch: branch, Reason: reason,
				})
				continue
			}

			if dryRun {
				// Dry-run also runs the final quiet-period check a real
				// removal runs (in remove below), so it never says "would
				// reap" for a tree that check would protect. A real removal
				// has further guards that dry-run skips (preRemovalReason,
				// the session-start fence), and those can protect a tree
				// dry-run lists.
				if why := finalQuietPeriodReason(worktreePath, &cfg.Daemon); why != "" {
					if skips.shouldSurface(worktreePath, why) {
						fmt.Fprintf(stderr, //nolint:errcheck
							"reapClosedBeadWorktrees: protecting %s (bead %s closed but %s)\n",
							worktreePath, beadID, why,
						)
						recordReapSkipped(rec, beadID, worktreePath, rigName, why)
					}
					report.Protected = append(report.Protected, reapDecision{
						BeadID: beadID, Path: worktreePath, Rig: rigName, Branch: branch, Reason: why,
					})
					continue
				}
				const whatIf = "dry-run: would reap (closed bead, clean tree, no live process)"
				if skips.shouldSurface(worktreePath, whatIf) {
					fmt.Fprintf(stderr, //nolint:errcheck
						"reapClosedBeadWorktrees: %s: %s for closed bead %s\n",
						whatIf, worktreePath, beadID,
					)
					recordReapSkipped(rec, beadID, worktreePath, rigName, whatIf)
				}
				report.Reaped = append(report.Reaped, reapDecision{
					BeadID: beadID, Path: worktreePath, Rig: rigName, Branch: branch,
				})
				continue
			}

			// Pre-removal re-verification (background lane only): every
			// verdict above may be as old as the pass, so re-read the ones a
			// concurrently running tick can change, immediately before acting.
			if pre != nil {
				if why := preRemovalReason(pre, rigName, beadID, worktreePath, liveSessionDirs, &live, &liveAt, &liveGen); why != "" {
					if skips.shouldSurface(worktreePath, why) {
						fmt.Fprintf(stderr, //nolint:errcheck
							"reapClosedBeadWorktrees: protecting %s (bead %s closed but %s)\n",
							worktreePath, beadID, why,
						)
						recordReapSkipped(rec, beadID, worktreePath, rigName, why)
					}
					report.Protected = append(report.Protected, reapDecision{
						BeadID: beadID, Path: worktreePath, Rig: rigName, Branch: branch, Reason: why,
					})
					continue
				}
			}

			// Remove the worktree from the OWNING rig repository. git worktree
			// remove must be run from the main repo root, not from within the
			// worktree being removed.
			//
			// Under the lane, removal runs inside the session-start fence and
			// only if no session start began, ended or is in flight since the
			// scan it was judged on started (sessionStartFence.runIfQuiet).
			// Nothing but the remove runs inside the fence.
			var removeErr error
			var recheckWhy string
			var passCtx context.Context
			if pre != nil {
				passCtx = pre.ctx
			}
			remove := func() {
				// Last-use re-check, after every blocking step above:
				// activity that moves a sampled mtime protects it.
				if recheckWhy = finalQuietPeriodReason(worktreePath, &cfg.Daemon); recheckWhy != "" {
					return
				}
				gitCtx, cancel := reaperGitCtx(passCtx)
				defer cancel()
				removeErr = git.New(rigRoot).WorktreeRemoveCtx(gitCtx, worktreePath, false)
			}
			if pre != nil && pre.startFence != nil {
				if !pre.startFence.runIfQuiet(passCtx, liveGen, remove) {
					const why = "pre-removal re-check: a controller session start began, ended or is in flight since the liveness scan started (session-start fence); retried next pass"
					if skips.shouldSurface(worktreePath, why) {
						fmt.Fprintf(stderr, //nolint:errcheck
							"reapClosedBeadWorktrees: protecting %s (bead %s closed but %s)\n",
							worktreePath, beadID, why,
						)
						recordReapSkipped(rec, beadID, worktreePath, rigName, why)
					}
					report.Protected = append(report.Protected, reapDecision{
						BeadID: beadID, Path: worktreePath, Rig: rigName, Branch: branch, Reason: why,
					})
					continue
				}
			} else {
				remove()
			}
			if recheckWhy != "" {
				if skips.shouldSurface(worktreePath, recheckWhy) {
					fmt.Fprintf(stderr, //nolint:errcheck
						"reapClosedBeadWorktrees: protecting %s (bead %s closed but %s)\n",
						worktreePath, beadID, recheckWhy,
					)
					recordReapSkipped(rec, beadID, worktreePath, rigName, recheckWhy)
				}
				report.Protected = append(report.Protected, reapDecision{
					BeadID: beadID, Path: worktreePath, Rig: rigName, Branch: branch, Reason: recheckWhy,
				})
				continue
			}
			if err := removeErr; err != nil {
				fmt.Fprintf(stderr, "reapClosedBeadWorktrees: removing %s: %v\n", worktreePath, err) //nolint:errcheck
				continue
			}
			fmt.Fprintf(stderr, //nolint:errcheck
				"reapClosedBeadWorktrees: removed worktree %s for closed bead %s\n",
				worktreePath, beadID,
			)
			if raw, err := json.Marshal(events.BeadWorktreeReapedPayload{
				BeadID: beadID,
				Path:   worktreePath,
				Rig:    rigName,
				Branch: branch,
			}); err == nil {
				rec.Record(events.Event{
					Type:    events.BeadWorktreeReaped,
					Actor:   "gc",
					Subject: beadID,
					Payload: raw,
				})
			}
			report.Reaped = append(report.Reaped, reapDecision{
				BeadID: beadID, Path: worktreePath, Rig: rigName, Branch: branch,
			})
		}
	}
	return report
}

// preRemovalReason runs the reapPreRemoval checks for one candidate and
// returns the protecting reason, or "" when removal may proceed. The order is
// deliberate: the bead Get is the only step that can block for long, so it
// runs FIRST and everything that can go stale while it blocks — the process
// scan, the session dirs, the reap flag — is read after it returns.
//
// live, liveAt and liveGen are the pass's shared scan; a re-gather here
// replaces them, so later candidates start from the fresher scan.
//
// Freshness rule: the scan used for a removal STARTED no more than
// livenessMaxAge before the removal decision. It is checked after any
// re-gather returns, too: a re-gathered scan that is already over the bound
// when it comes back protects the candidate (no re-scan loop).
func preRemovalReason(pre *reapPreRemoval, rigName, beadID, worktreePath string, liveSessionDirs []string, live *liveWorktreeState, liveAt *time.Time, liveGen *uint64) string {
	// (a) The bead is still closed, read uncached, now.
	store := pre.freshStores[rigName]
	if store == nil {
		return "pre-removal re-check: no uncached store for rig (failing closed)"
	}
	bead, err := store.Get(beadID)
	if err != nil {
		return fmt.Sprintf("pre-removal re-check: bead status unavailable (failing closed): %v", err)
	}
	if bead.Status != "closed" {
		return fmt.Sprintf("pre-removal re-check: bead is now %q", bead.Status)
	}

	// (b) Liveness from a scan no older than the bound, re-gathered if needed.
	maxAge := pre.livenessMaxAge
	if liveAt.IsZero() || time.Since(*liveAt) > maxAge {
		*liveGen = pre.startFence.generation()
		*liveAt = time.Now()
		*live = collectLiveWorktreeStateFn()
	}
	if age := time.Since(*liveAt); age > maxAge {
		return fmt.Sprintf("pre-removal re-check: liveness scan started %s before the removal decision, over the %s bound (failing closed)", age.Round(time.Millisecond), maxAge)
	}
	if !live.scanned {
		return "pre-removal re-check: liveness scan unavailable (failing closed)"
	}
	if isLive, why := worktreeIsLive(worktreePath, *live, liveSessionDirs); isLive {
		return "pre-removal re-check: live: " + why
	}
	// (c) Sessions the controller has seen open since the pass started. A
	// degraded publication (the latest tick's session read failed or was
	// partial) proves nothing about which sessions are open: protect.
	if pre.currentSessionDirs != nil {
		dirs, valid := pre.currentSessionDirs()
		if !valid {
			return "pre-removal re-check: controller session snapshot degraded (failing closed until a tick reads sessions cleanly)"
		}
		if isLive, why := worktreeIsLive(worktreePath, liveWorktreeState{scanned: true}, dirs); isLive {
			return "pre-removal re-check: live: " + why
		}
	}

	// (d) Real removal is still what the controller is configured to do.
	if pre.stillEnabled == nil || !pre.stillEnabled() {
		return "pre-removal re-check: real reaping no longer enabled (reload)"
	}
	return ""
}

// reapCandidate is a worktree that survived the closed-bead check and the
// freshness gates in pass 1, awaiting the git-safety gate, the batched
// borrow-veto scan, and the liveness gate.
type reapCandidate struct {
	beadID       string
	worktreePath string
}

// reapSkipTracker makes the reaper's skip reporting edge-triggered, so a
// worktree is announced when its situation changes rather than on every sweep.
//
// The reaper re-evaluates every worktree on each controller tick (~12s), and a
// tree it cannot reap — unpushed commits, a live process, an indeterminate age
// — stays protected for hours or days. Re-announcing that unchanged decision
// every tick made this one event 95% of all city telemetry (~500 events/min,
// ~260 MB/day of events.jsonl) while carrying no information a reader did not
// already have. The steady state is exactly what is not worth saying.
//
// A worktree is therefore surfaced when it is first skipped and whenever its
// reason changes; while the reason holds, both the event and the log line stay
// silent. Paths absent from a pass are forgotten, so a tree that stops being a
// candidate and later returns announces itself again. Suppression governs
// reporting only — reapReport still lists every worktree acted on, so callers
// reading the report (the dry-run summary, the tick's phase counters) see the
// full picture on every pass.
//
// The tracker is owned by the worktree-reaper lane (worktree_reaper_lane.go),
// whose single flight hands it to exactly one background pass at a time, with
// the handoff ordered through the lane's mutex; it therefore carries no lock of
// its own. A nil *reapSkipTracker surfaces every skip, preserving
// the unsuppressed behavior for one-shot callers that have no pass history to
// compare against.
type reapSkipTracker struct {
	lastReason map[string]string   // worktree path -> reason last surfaced
	thisPass   map[string]struct{} // paths evaluated in the pass under way
}

// newReapSkipTracker returns a tracker with no recorded history, so the first
// pass through it surfaces every skip.
func newReapSkipTracker() *reapSkipTracker {
	return &reapSkipTracker{
		lastReason: make(map[string]string),
		thisPass:   make(map[string]struct{}),
	}
}

// beginPass starts a sweep, clearing the set of paths seen so endPass can
// forget the ones that dropped out.
func (t *reapSkipTracker) beginPass() {
	if t == nil {
		return
	}
	t.thisPass = make(map[string]struct{}, len(t.lastReason))
}

// shouldSurface records that worktreePath is being skipped for reason during
// the pass under way, and reports whether that is news: true when the path was
// not skipped as of the previous pass, or was skipped for a different reason.
// False means the decision is an unchanged repeat, and the caller emits
// neither the event nor the log line.
func (t *reapSkipTracker) shouldSurface(worktreePath, reason string) bool {
	if t == nil {
		return true
	}
	t.thisPass[worktreePath] = struct{}{}
	// A quiet-period reason ends with the tree's activity age, which changes
	// on every pass the tree is used; dedupe on the reason without it.
	key, _, _ := strings.Cut(reason, lastActivityAgeSep)
	if prev, tracked := t.lastReason[worktreePath]; tracked && prev == key {
		return false
	}
	t.lastReason[worktreePath] = key
	return true
}

// endPass forgets every path the pass did not evaluate, bounding the tracker to
// the worktrees currently in the sweep and letting a path that returns later
// surface again.
func (t *reapSkipTracker) endPass() {
	if t == nil {
		return
	}
	for path := range t.lastReason {
		if _, seen := t.thisPass[path]; !seen {
			delete(t.lastReason, path)
		}
	}
}

// gitSafetyReason applies the git-state gate to one worktree and returns the
// protecting reason, or "" when the tree holds no authored uncommitted work and
// no commit that removing it would orphan. A probe error protects the tree: an
// errored probe proves nothing, and treating it as a clean answer would fail
// open.
//
// Uncommitted work is judged on authored lines only: gc's own provisioning
// sediment is filtered out first (nonSedimentStatusLines, ga-pi0rzc), because
// raw `git status --porcelain` output reads every provisioned worktree as dirty
// forever. Commits are judged by reachability, not push state — see gate 4 on
// reapClosedBeadWorktrees (ga-uh1m).
//
// Stashes are deliberately NOT a veto here (ga-gsfxag), even though "protect
// when stashes exist" reads as obviously safe. A stash lives in refs/stash of
// the COMMON repository, never in a linked worktree, and `git stash list` is
// repo-global — so a stash veto lets one stash anywhere in the repo protect
// every worktree of that repo forever (measured on the fleet: 99.1% of all
// reap_skipped events, every one a clean, fully-pushed tree). And STASHED
// WORK specifically cannot be lost by the reap: it removes trees via
// `git worktree remove`, which never touches refs/stash and refuses to remove
// a main worktree — the only tree whose deletion could carry refs/stash away.
// (Removal does discard the worktree's PRIVATE admin state — HEAD reflog,
// refs/worktree/*, refs/bisect/*, config.worktree. This gate has never
// protected those, with or without the stash veto; the uncommitted and
// unreachable-commit probes are the per-worktree signals that guard authored
// work.)
// Do not re-add a stash condition without scoping it to loss that is possible.
func gitSafetyReason(worktreePath string) string {
	wg := git.New(worktreePath)
	status, statusErr := wg.StatusPorcelain()
	hasUnreachable, unreachableErr := wg.HasUnreachableCommitsResult()
	switch {
	case statusErr != nil:
		return fmt.Sprintf("git probe failed (failing closed): %v", statusErr)
	case unreachableErr != nil:
		return fmt.Sprintf("git probe failed (failing closed): %v", unreachableErr)
	}
	hasUncommitted := len(nonSedimentStatusLines(status)) > 0
	if hasUncommitted || hasUnreachable {
		return fmt.Sprintf("unsafe git state: uncommitted=%v unreachable=%v", hasUncommitted, hasUnreachable)
	}
	return ""
}

// provisioningSedimentStatus matches `git status --porcelain` lines that gc's
// own worktree provisioning produces on EVERY per-bead worktree — untracked
// .claude/ and .omp/ materializations (skills, hooks), ANY status under
// .beads/ (that tree is wholly harness-owned provisioning state: staged and
// unstaged deletions and untracked additions all appear during
// normalization), and the reaper's own .worktree-stale marker. Before this
// sediment made every provisioned worktree read uncommitted=true forever, so
// the closed-bead reaper never fired and 27 fully-pushed clean trees
// accumulated 90G before a manual sweep (ga-pi0rzc / ga-mkbux, 2026-09-05).
// Scope deliberately: only harness-owned dotpaths — an authored change
// anywhere else, including a staged or modified tracked file under any other
// path, still vetoes.
var provisioningSedimentStatus = regexp.MustCompile(
	`^(\?\? \.claude/|\?\? \.omp/|.. \.beads/|\?\? \.worktree-stale$|\?\? AGENTS-gc\.md$)`)

// nonSedimentStatusLines returns the porcelain status lines that represent
// authored work — everything except gc's own provisioning sediment.
//
// git.StatusPorcelain trims its output, which strips the FIRST line's leading
// space: " M .beads/config.yaml" (unstaged) arrives as "M .beads/config.yaml"
// and misses the two-column pattern. A porcelain v1 line is always "XY PATH",
// so a status letter followed by ONE space and then a path can only be a
// trimmed " Y PATH"; restore the column before matching.
func nonSedimentStatusLines(porcelain string) []string {
	var authored []string
	for _, line := range strings.Split(porcelain, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if len(line) > 2 && line[0] != ' ' && line[1] == ' ' && line[2] != ' ' {
			line = " " + line
		}
		if provisioningSedimentStatus.MatchString(line) {
			continue
		}
		authored = append(authored, line)
	}
	return authored
}

// computeWorktreeAge returns how long ago worktreePath was created, using the
// mtime of its ".git" pointer file (written once by `git worktree add` and not
// rewritten during normal use) as a creation-time proxy. Worktree structs carry
// no timestamp of their own. ok is false when the file cannot be stat'd, so the
// caller can fail closed instead of treating an indeterminate age as zero.
func computeWorktreeAge(worktreePath string) (age time.Duration, ok bool) {
	info, err := os.Stat(filepath.Join(worktreePath, ".git"))
	if err != nil {
		return 0, false
	}
	return time.Since(info.ModTime()), true
}

// lastActivityAgeSep introduces the activity age at the end of a quiet-period
// reason; reapSkipTracker dedupes on the text before it.
const lastActivityAgeSep = ", last_activity_age="

// quietPeriodReason applies the last-use gate to one worktree and returns the
// protecting reason, or "" when the sampled paths show no recent activity for
// at least the configured quiet period (only an explicit zero disables the
// gate). A misconfigured period or an indeterminate last use protects. The
// reason ends with the activity age (negative for a timestamp in the future,
// which also protects).
//
// The safety claim is narrow, and these are its limits:
//   - It sees only changes to its four sampled paths: the worktree root
//     directory and the gitdir's HEAD, index and logs/HEAD. Reading files,
//     `git log` or `git diff` move none of them, and neither does some
//     writing: appending to an existing git-ignored file in an existing
//     subdirectory changes no sampled mtime, and ignored content does not
//     trip the dirty-tree gate either. A seat whose use is invisible this way
//     is unprotected by this gate once its last sampled change is older than
//     the quiet period (the liveness gate still sees a process whose cwd is
//     in the tree at scan time).
//   - It is check-then-remove, not a lock. The final check runs immediately
//     before `git worktree remove`, but an agent that is already running can
//     start using the tree between the two.
//   - It trusts the wall clock. File mtimes carry no monotonic reading, so a
//     forward jump of the controller's clock, or mtimes written by a host
//     whose clock lags it, reads as that much extra quiet. Only a timestamp
//     in the future is caught.
//
// A shared exclusion mechanism the reaper takes before removal (follow-on
// pl-r561) is what closes all three.
func quietPeriodReason(worktreePath string, d *config.DaemonConfig) string {
	quiet, err := d.AutoReapClosedBeadWorktreesQuietPeriod()
	if err != nil {
		return fmt.Sprintf("quiet period misconfigured (failing closed): %v", err)
	}
	if quiet == 0 {
		return ""
	}
	last, ok := worktreeLastActivity(worktreePath)
	if !ok {
		return "worktree last activity indeterminate (failing closed)"
	}
	if age := time.Since(last); age < quiet {
		return fmt.Sprintf("worktree used within the quiet period: quiet_period=%s%s%s", quiet, lastActivityAgeSep, age.Round(time.Second))
	}
	return ""
}

// finalQuietPeriodReason is the last-use re-check run immediately before a
// removal, and before a dry-run's "would reap": quietPeriodReason with the
// pre-removal prefix, or "". Dry-run runs only this final check, so it never
// says "would reap" for a tree this check would protect; a real removal has
// further guards (preRemovalReason, the session-start fence) that dry-run
// skips and that can protect a tree dry-run lists.
func finalQuietPeriodReason(worktreePath string, d *config.DaemonConfig) string {
	if why := quietPeriodReason(worktreePath, d); why != "" {
		return "pre-removal re-check: " + why
	}
	return ""
}

// worktreeLastActivity returns when worktreePath was last used: the newest
// mtime among its root directory and its private gitdir's HEAD, index and
// logs/HEAD. A `git add` or a file created in the root moves an mtime, and a
// commit, checkout or reset appends to logs/HEAD even when it rewrites
// neither HEAD nor the index (an empty commit on a clean tree), whatever date
// the entry records. The reflog's content is never read, only its mtime, so
// it can only ever protect: `git gc` and `git reflog expire` rewrite every
// worktree's reflog at once, which makes the tree look used for one more
// quiet period, a delay and never a removal. A few stats, never a tree walk.
// ok is false when the gitdir cannot be resolved or any of the four cannot be
// stat'd. That includes a missing index and a missing logs/HEAD: an absent
// reflog cannot tell a HEAD that never moved (or a repository with
// core.logAllRefUpdates off) from a reflog that recorded recent use and was
// then removed, so it protects, and such a tree is never reaped by this gate.
func worktreeLastActivity(worktreePath string) (time.Time, bool) {
	gitDir, ok := worktreeGitDir(worktreePath)
	if !ok {
		return time.Time{}, false
	}
	var newest time.Time
	for _, p := range [...]string{worktreePath, filepath.Join(gitDir, "HEAD"), filepath.Join(gitDir, "index"), filepath.Join(gitDir, "logs", "HEAD")} {
		info, err := os.Stat(p)
		if err != nil {
			return time.Time{}, false
		}
		if info.ModTime().After(newest) {
			newest = info.ModTime()
		}
	}
	return newest, true
}

// worktreeGitDir resolves a linked worktree's private gitdir from the
// "gitdir: <path>" line of its ".git" pointer file, resolving a relative path
// against the worktree root. ok is false when the pointer is missing, is a
// directory (a main worktree, never a reap candidate), or is malformed.
func worktreeGitDir(worktreePath string) (string, bool) {
	raw, err := os.ReadFile(filepath.Join(worktreePath, ".git"))
	if err != nil {
		return "", false
	}
	dir, found := strings.CutPrefix(strings.TrimSpace(string(raw)), "gitdir:")
	dir = strings.TrimSpace(dir)
	if !found || dir == "" {
		return "", false
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(worktreePath, dir)
	}
	return dir, true
}

// scanBorrowVetoReferences issues one batched beads.Store.List query and
// returns, for each candidate's worktree path, the IDs of any non-terminal
// beads — in any molecule — whose gc.work_dir or legacy work_dir metadata
// still points at that path (FR-1/FR-2/FR-3). Terminal status is decided by
// convoycore.IsTerminalStatus, not a bare "!= closed" check, so a tombstoned
// reference does not veto. Path matching is symlink/alias-normalized on both
// sides via pathutil.NormalizePathForCompare, matching the liveness gate, so a
// metadata path recorded in a different-but-equivalent form still vetoes.
// A query error is returned as-is; the caller must fail closed and protect
// every candidate in the rig (NFR-1).
func scanBorrowVetoReferences(store beads.Store, candidates []reapCandidate) (map[string][]string, error) {
	// The query excludes closed beads at the store level (IsTerminalStatus
	// would discard them anyway) and skips label hydration this scan never
	// reads. TierBoth is explicit so the reaper's safety contract does not
	// depend on a wrapping store expanding the default tier for it. Live is
	// explicit because this is a destructive-path safety gate: it must
	// observe a reopen or work_dir stamp written by ANOTHER process
	// immediately, not after a CachingStore reconcile converges — and the
	// ga-singc6 status memo's staleness argument leans on this scan being
	// authoritative at reap time.
	all, err := store.List(beads.ListQuery{AllowScan: true, SkipLabels: true, TierMode: beads.TierBoth, Live: true})
	if err != nil {
		return nil, err
	}
	byNorm := make(map[string]string, len(candidates)) // normalized -> raw candidate path
	for _, c := range candidates {
		byNorm[pathutil.NormalizePathForCompare(c.worktreePath)] = c.worktreePath
	}
	refs := make(map[string][]string)
	for _, b := range all {
		if convoycore.IsTerminalStatus(b.Status) {
			continue
		}
		for _, key := range [...]string{beadmeta.WorkDirMetadataKey, beadmeta.LegacyWorkDirMetadataKey} {
			p := strings.TrimSpace(b.Metadata[key])
			if p == "" {
				continue
			}
			if raw, hit := byNorm[pathutil.NormalizePathForCompare(p)]; hit {
				refs[raw] = append(refs[raw], b.ID)
				break
			}
		}
	}
	return refs, nil
}

// recordReapSkipped emits a bead.worktree.reap_skipped event carrying the
// reason a worktree was protected or (in dry-run) flagged as would-reap.
func recordReapSkipped(rec events.Recorder, beadID, path, rig, reason string) {
	raw, err := json.Marshal(events.BeadWorktreeReapSkippedPayload{
		BeadID: beadID,
		Path:   path,
		Rig:    rig,
		Reason: reason,
	})
	if err != nil {
		return
	}
	rec.Record(events.Event{
		Type:    events.BeadWorktreeReapSkipped,
		Actor:   "gc",
		Subject: beadID,
		Payload: raw,
	})
}

// rigRootByName returns the configured filesystem path of the rig with the
// given name, or "" when the rig is unknown or has no path. This is the
// repository that owns the rig's per-bead worktrees.
func rigRootByName(cfg *config.City, rigName string) string {
	if cfg == nil {
		return ""
	}
	for i := range cfg.Rigs {
		if cfg.Rigs[i].Name == rigName {
			return strings.TrimSpace(cfg.Rigs[i].Path)
		}
	}
	return ""
}

// extractBeadIDFromWorktreePath resolves which bead a worktree belongs to from
// its path: from the leaf directory name, or — only when the leaf carries no
// bead ID — from its parent directory name.
//
// The parent fallback covers worktrees laid out as
// "<bead-id>-<slug>/worktree", where the leaf is a fixed literal and only the
// parent names the bead. Reading the leaf alone resolved those to no bead at
// all, so they were skipped before any safety gate ran and could never be
// reaped or even reported as protected.
//
// The climb is exactly one level and stops at boundary (the rig's worktree
// root), so it can never mistake an ancestor directory outside the rig's
// worktree subtree for the owning bead.
func extractBeadIDFromWorktreePath(cfg *config.City, boundary, worktreePath string) string {
	if beadID := extractBeadIDFromWorktreeName(cfg, filepath.Base(worktreePath)); beadID != "" {
		return beadID
	}
	parent := filepath.Dir(worktreePath)
	if !isStrictlyUnderDir(boundary, parent) {
		return ""
	}
	return extractBeadIDFromWorktreeName(cfg, filepath.Base(parent))
}

// extractBeadIDFromWorktreeName scans consecutive dash-separated segment pairs
// in name for one that LooksLikeConfiguredBeadID. Returns the first match, or
// "" if none. Handles names like "builder-ga-34q3ss-pr2738" → "ga-34q3ss" and
// bare "ga-06kfi6" → "ga-06kfi6".
func extractBeadIDFromWorktreeName(cfg *config.City, name string) string {
	if name == "" || cfg == nil {
		return ""
	}
	parts := strings.Split(name, "-")
	for i := 0; i+1 < len(parts); i++ {
		candidate := parts[i] + "-" + parts[i+1]
		if sling.LooksLikeConfiguredBeadID(cfg, candidate) {
			return candidate
		}
	}
	return ""
}

// isStrictlyUnderDir reports whether path is strictly contained within dir
// (i.e., it is not dir itself and has dir as a prefix component).
func isStrictlyUnderDir(dir, path string) bool {
	// Normalize both sides. git worktree list reports canonical paths, while
	// dir is derived from the configured city path, which may still contain a
	// symlinked ancestor (on macOS every $TMPDIR path does, via /var ->
	// private/var). Comparing the two raw forms makes filepath.Rel return a
	// "../.." escape for a worktree that is plainly inside the city, so this
	// defense-in-depth check silently drops every reap candidate. The
	// PathWithin gate directly above already compares normalized.
	dir = pathutil.NormalizePathForCompare(dir)
	path = pathutil.NormalizePathForCompare(path)
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return false
	}
	return rel != "." && !strings.HasPrefix(rel, "..")
}
