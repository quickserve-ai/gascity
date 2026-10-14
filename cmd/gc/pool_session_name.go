package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gastownhall/gascity/internal/agent"
	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/sling"
	"github.com/gastownhall/gascity/internal/sourceworkflow"
)

// sessionBeadAssigneeIdentities returns every identifier under which a work
// bead could be assigned to this session: the session bead ID, session_name,
// configured_named_identity, current alias, and any prior aliases preserved
// in alias_history. Pool polecat aliases (e.g. "nux") are first-class
// assignment identities, so leaving them out of orphan-detection causes
// in-progress work to be reset under a live owner — see the
// SkipsLiveSessionAssignedByAlias regression tests.
func sessionBeadAssigneeIdentities(sb beads.Bead) []string {
	identities := make([]string, 0, 5)
	if id := strings.TrimSpace(sb.ID); id != "" {
		identities = append(identities, id)
	}
	if sn := strings.TrimSpace(sb.Metadata["session_name"]); sn != "" {
		identities = append(identities, sn)
	}
	if ni := strings.TrimSpace(sb.Metadata["configured_named_identity"]); ni != "" {
		identities = append(identities, ni)
	}
	if al := strings.TrimSpace(sb.Metadata["alias"]); al != "" {
		identities = append(identities, al)
	}
	for _, prior := range session.AliasHistory(sb.Metadata) {
		if prior = strings.TrimSpace(prior); prior != "" {
			identities = append(identities, prior)
		}
	}
	return identities
}

// releasableAssigneeIdentities returns the subset of sessionBeadAssigneeIdentities
// under which a closing session's work may be DETACHED. Capture and release want
// opposite sets from the same function, which is the distinction this exists to make
// explicit (ga-9n8hjv).
//
// The session bead ID and the pool alias (plus alias history) are SESSION HANDLES:
// when the session is gone the handle names nothing, so work still claimed under one
// is genuinely orphaned and must be released or it is held forever.
//
// session_name and configured_named_identity are DURABLE IDENTITIES. A configured
// named agent between sessions is the normal, doctrine-encouraged state — not an
// orphan — and releasing on those identifiers strips the seat's whole portfolio every
// time it cycles. Measured 2026-09-11: 50 beads detached 9s after one session bead
// closed, 11 of them reset in_progress -> open, after which the mechanical resume
// check reported "no work" to a seat that held 11 in-progress items. The more
// disciplined the seat is about cycling at clean boundaries, the more often it was
// stripped.
//
// WHEN cfg IS PRESENT, this consults it. isConfiguredNamedSessionIdentity answers the
// question the metadata alone cannot: it separates a LIVE configured named seat (whose
// work must be withheld) from a SUSPENDED one (whose work must be RELEASED, because the
// named-session tier never claims work for a suspended agent — withholding there would
// orphan the bead with neither tier picking it up). This mirrors the sibling release
// path in cmdSessionClose (unclaimWorkAssignedToRetiredSessionBead) so the two release
// paths cannot disagree about the same seat.
//
// WHEN cfg IS NIL, this falls back to the metadata alone, and MUST NOT call
// isConfiguredNamedSessionIdentity: that function returns false on a nil cfg, so calling
// it blind here would fail OPEN and strip live seats — the original 2026-09-11 bug.
// Withholding both name-shaped identifiers is the conservative cut; it can only ever
// release LESS. The cost is bounded: pool work is routed, and releaseOrphanedPoolAssignments
// at the top of the next reconcile tick is this function's documented idempotent fallback.
// The identifiers pool work is actually claimed under (the bead ID and the alias) are
// retained on BOTH branches, so ordinary polecat orphan release is untouched either way.
func releasableAssigneeIdentities(cfg *config.City, sb beads.Bead) []string {
	withheld := durableSessionIdentities(cfg, sb)
	identities := make([]string, 0, 5)
	for _, id := range sessionBeadAssigneeIdentities(sb) {
		if _, skip := withheld[strings.TrimSpace(id)]; skip {
			continue
		}
		identities = append(identities, id)
	}
	return identities
}

// durableSessionIdentities is the set releasableAssigneeIdentities withholds
// (ga-9n8hjv), by the two branches above: with cfg, every identity of the seat
// that is a configured named-session identity of a LIVE agent
// (isConfiguredNamedSessionIdentity, which already excludes a suspended one);
// without cfg, the metadata-only cut below. The close cascade's release scope
// drops the same set (releaseWorkFromClosedSessionBeadExcept, and the v2 close
// effect).
func durableSessionIdentities(cfg *config.City, sb beads.Bead) map[string]struct{} {
	withheld := map[string]struct{}{}
	if cfg != nil {
		ids := append(sessionBeadAssigneeIdentities(sb), releaseScopeOfBead(sb, cfg).ids...)
		for _, id := range ids {
			if id = strings.TrimSpace(id); id != "" && isConfiguredNamedSessionIdentity(cfg, id) {
				withheld[id] = struct{}{}
			}
		}
		return withheld
	}
	// ONLY a CONFIGURED NAMED session withholds anything. A pool session carries a
	// session_name too, and work claimed under it belongs to a worker that is gone --
	// TestCloseBeadReleasesWorkAssignedBySessionName ("worker-gm-dead"),
	// ...CleanupDeadRuntimeSessionCorpses... ("crashed-worker", "worker-7") are that
	// contract. Withholding there would strand a dead polecat's claim forever, and the
	// pool fallback cannot recover an UNROUTED one. The presence of
	// configured_named_identity on the session bead is what separates the two, and it
	// needs no *config.City to read.
	if strings.TrimSpace(sb.Metadata["configured_named_identity"]) == "" {
		return withheld
	}
	for _, key := range []string{"session_name", "configured_named_identity"} {
		if val := strings.TrimSpace(sb.Metadata[key]); val != "" {
			withheld[val] = struct{}{}
		}
	}
	return withheld
}

// sessionBeadAssigneeIdentitiesInfo is the session.Info mirror of
// sessionBeadAssigneeIdentities. It reads the RAW session_name
// (Info.SessionNameMetadata) and the pre-normalized Info.AliasHistory. The body
// is the confined session.AssigneeIdentities codec; the bead-form peer above
// stays inline to avoid a per-iteration Info projection in the hot reconciler
// loops (the classifier-equivalence oracle guards their agreement).
func sessionBeadAssigneeIdentitiesInfo(i session.Info) []string {
	return session.AssigneeIdentities(i)
}

// sessionBeadAssigneeIdentitiesForConfigInfo is sessionBeadAssigneeIdentitiesInfo
// plus the one form a session row's own metadata cannot carry: its named
// session's runtime name when a requalification renamed the row in place and
// it kept the bare form's runtime name (requalifiedSpecRuntimeNameInfo). A
// claim under that name is the renamed row's, as it is a born-qualified row's
// by its session_name.
func sessionBeadAssigneeIdentitiesForConfigInfo(i session.Info, cfg *config.City) []string {
	identities := sessionBeadAssigneeIdentitiesInfo(i)
	if name := requalifiedSpecRuntimeNameInfo(i, cfg, config.EffectiveCityName(cfg, "")); name != "" {
		identities = append(identities, name)
	}
	return identities
}

type releasedPoolAssignment struct {
	ID    string
	Index int
}

// PoolSessionName derives the bead-ID-scoped runtime session name for a pool
// worker session. Format: {basename(template)}-{beadID} (e.g., "claude-mc-xyz").
//
// It is the runtime name for every unaliased pool session bead (the planner's
// createPoolSessionBeadWithIdentifiers and the sync lane in session_beads.go),
// so a live runtime resolves straight back to its bead. Because a failed create
// is retried under a NEW bead and therefore a new name, the ga-vcjr9 box leak
// is closed by ordering rather than by name reuse: releaseRowOwnedRuntime
// tears the failed attempt's runtime down before its row may close, and
// ensurePoolIdentityNotHeldByOpenRow refuses a successor while that row is open.
func PoolSessionName(template, beadID string) string {
	base := path.Base(template)
	return agent.SanitizeQualifiedNameForSession(base) + "-" + beadID
}

// poolIdentitySessionName returns the tmux-safe encoding of a pool instance's
// resolved identity — the qualified instance name the planner derives from
// config and slot. It is a pure function of the identity, so every create
// attempt for the same slot yields the same value.
//
// For unaliased pools it is NOT the runtime name (that is PoolSessionName,
// bead-ID scoped); it is the slot's identity lease and lock identifier
// (derivePoolSessionIdentifiers, ensurePoolIdentityNotHeldByOpenRow) and the
// base of the startup-health episode key (startupHealthEpisodeKey). tmux_alias
// pools and named sessions still use identity-derived runtime names.
func poolIdentitySessionName(identity, template string) string {
	base := strings.TrimSpace(identity)
	if base == "" {
		base = targetBasename(template)
	}
	if base == "" {
		base = "pool"
	}
	return boundSessionNameLength(agent.SanitizeQualifiedNameForSession(base))
}

// boundSessionNameLength keeps a derived name inside the explicit-name length
// limit without giving up identity stability: the shortened form carries a
// digest of the full name, so identities sharing a long prefix stay distinct
// and each identity always shortens to the same result.
func boundSessionNameLength(name string) string {
	if len(name) <= session.MaxExplicitSessionNameLen {
		return name
	}
	sum := sha256.Sum256([]byte(name))
	suffix := "-" + hex.EncodeToString(sum[:])[:10]
	return name[:session.MaxExplicitSessionNameLen-len(suffix)] + suffix
}

// gcSweepSessionBeadsAt closes open session beads that have no remaining
// open/in-progress work beads on sw's legs, stamping its closes at now. The
// guard (closeSeat's closeAllowed) reads sw, never a pre-close tick
// snapshot of the caller's. Candidates arrive as the typed session.Info
// projection; the close is a session-class op routed through the session
// front door. Returns the IDs of session beads that were closed.
func gcSweepSessionBeadsAt(store beads.Store, sw *SeatWork, sessionInfos []session.Info, now time.Time) []string {
	var closed []string
	for _, info := range sessionInfos {
		if info.Closed {
			continue
		}
		if !closeSeat(store, sw, info, closeWhy{reason: "gc_swept", gate: closeFreeSlot}, now.UTC(), nil) {
			continue
		}
		closed = append(closed, info.ID)
	}
	return closed
}

// releaseOrphanedPoolAssignmentsWhenSnapshotsComplete skips orphan release
// unless both the assigned-work and open-session snapshots are complete.
func releaseOrphanedPoolAssignmentsWhenSnapshotsComplete(
	store beads.Store,
	sessionStore beads.SessionStore,
	cfg *config.City,
	cityPath string,
	openSessionInfos []session.Info,
	result DesiredStateResult,
	rigStores map[string]beads.Store,
	protectedWakeWork map[storeScopedBeadKey]struct{},
	recordPhase func(TraceSiteCode, string, time.Time, map[string]any),
	keeps *deadAssigneeKeepLog,
) []releasedPoolAssignment {
	// Partial input snapshots can make active work look orphaned for this
	// tick only: missing work affects drain decisions, and missing sessions
	// affects assigned-work orphan release.
	if result.snapshotQueryPartial() {
		return nil
	}
	return releaseOrphanedPoolAssignments(store, sessionStore, cfg, cityPath, openSessionInfos, result.AssignedWorkBeads, result.AssignedWorkStores, result.AssignedWorkStoreRefs, rigStores, protectedWakeWork, recordPhase, keeps)
}

// protectedWakeWorkKeys indexes the wake-candidate slice by store ref + bead ID
// for the release arm's retain check. The release pass runs BEFORE the wake arm
// inside one reconcile tick, over the same pre-tick session snapshot; work the
// wake arm is about to act on must not be judged orphaned by the arm that ran
// first (retain rather than reap). Without this, a release in the
// snapshot-staleness window also removes the work from the tick's wake demand,
// the session reconciler then retires the now-workless slot it just created,
// and the reopened work re-creates demand next tick — a wake/release/retire
// treadmill (observed live 12x on one identity).
//
// AssignedWorkBeads can carry the same bead ID from independent city and rig
// stores (storeScopedBeadKey), so a plain-ID key would let a wake candidate in
// one store shield a genuinely orphaned same-ID bead in another.
// wakeCandidateStoreRefs is the second return of
// filterAssignedWorkBeadsForSessionWake and is index-aligned with
// wakeCandidates; an empty refs slice means the caller had no refs either, and
// both sides then key under "".
func protectedWakeWorkKeys(wakeCandidates []beads.Bead, wakeCandidateStoreRefs []string) map[storeScopedBeadKey]struct{} {
	if len(wakeCandidates) == 0 {
		return nil
	}
	scoped := len(wakeCandidateStoreRefs) == len(wakeCandidates)
	keys := make(map[storeScopedBeadKey]struct{}, len(wakeCandidates))
	for i, wb := range wakeCandidates {
		id := strings.TrimSpace(wb.ID)
		if id == "" {
			continue
		}
		ref := ""
		if scoped {
			ref = wakeCandidateStoreRefs[i]
		}
		keys[storeScopedBeadKey{StoreRef: ref, ID: id}] = struct{}{}
	}
	return keys
}

// releaseOrphanedPoolAssignments reopens active pool-routed work whose
// assignee no longer maps to any open session bead. This also recovers
// pool-routed work left in_progress with no assignee, which cannot be claimed
// again until it is moved back to open.
//
// store and sessionStore are deliberately separate parameters because the two
// reads here are different storage classes: sessionStore backs the
// liveOpenSessionAssignmentExists liveness check (session class), while store
// is only the work-class fallback owner for storeForPoolAssignment. On a city
// whose [storage.classes] relocates sessions away from the work store, passing
// the work store for both makes the liveness query run against a store that
// serves zero session beads — an empty-success List that reads as "assignee is
// dead" and releases live work every tick (ga-g3pf0). They are the same store
// value on a single-store city.
func releaseOrphanedPoolAssignments(
	store beads.Store,
	sessionStore beads.SessionStore,
	cfg *config.City,
	cityPath string,
	openSessionInfos []session.Info,
	assignedWorkBeads []beads.Bead,
	assignedWorkStores []beads.Store,
	assignedWorkStoreRefs []string,
	rigStores map[string]beads.Store,
	protectedWakeWork map[storeScopedBeadKey]struct{},
	recordPhase func(TraceSiteCode, string, time.Time, map[string]any),
	keepLog *deadAssigneeKeepLog, // nil: log every keep
) []releasedPoolAssignment {
	if store == nil || cfg == nil || len(assignedWorkBeads) == 0 {
		return nil
	}
	// A missing session store must not read as "every assignee is dead":
	// liveOpenSessionAssignmentExists returns false for a nil store, and false
	// means release. Fall back to the work store, which is what the session
	// class resolves to on a single-store city anyway.
	if sessionStore.Store == nil {
		sessionStore = beads.SessionStore{Store: store}
	}
	storeAware := len(assignedWorkStores) > 0
	if storeAware && len(assignedWorkStores) != len(assignedWorkBeads) {
		log.Printf("releaseOrphanedPoolAssignments: assigned work/store length mismatch: work=%d stores=%d", len(assignedWorkBeads), len(assignedWorkStores))
	}
	storeRefAware := len(assignedWorkStoreRefs) == len(assignedWorkBeads)
	if len(assignedWorkStoreRefs) > 0 && !storeRefAware {
		log.Printf("releaseOrphanedPoolAssignments: assigned work/store-ref length mismatch: work=%d storeRefs=%d", len(assignedWorkBeads), len(assignedWorkStoreRefs))
	}

	// The live gc:session listing inside liveOpenSessionAssignmentExists carries
	// no assignee filter — it lists every session bead in the store and compares
	// identities in Go — so its answer depends only on (store, assignee), and it
	// cannot change while this sweep runs: the sweep writes WORK beads, never
	// session beads. Memoize it per store so the cost is O(distinct assignees)
	// live round-trips instead of O(assigned work beads).
	//
	// MEASURED on gc-management 2026-09-05 (ga-451jnv): 68-69 assigned work beads
	// across 18 distinct assignees re-issued this listing once per bead per store,
	// costing 645-725s per reconcile tick against a 30s patrol interval — and
	// releasing 0 beads on every one of those ticks. buildDesiredState runs once
	// per tick, so that phase alone bounded on-demand named-session wake latency
	// at ~14 minutes.
	sessionStoreLiveAssignee := make(map[string]bool, len(assignedWorkBeads))
	ownerStoreLiveAssignee := make(map[string]bool, len(assignedWorkBeads))
	// No session is in hand here, so only the assignee can mark work as a named
	// agent's. assigneePreservesNamedSessionRoute above skips a named claim on its
	// own template; this guard, at the writer, withholds one on ANY template and
	// for a suspended agent, and proposes it instead (ga-9n8hjv).
	namedGuard := namedReleaseGuardForAssignee(cfg)
	// Work held under a dead named session's bead ID is the one case the
	// assignee alone cannot identify; orphanSweepGuard looks the handle up.
	handleGuards := make(map[string]orphanSweepGuardResult)
	sweepStart := time.Now()
	var probeElapsed time.Duration
	memoizedProbeCount := 0
	fallbackProbeCount := 0

	openIdentifiers := makeOpenSessionStoreRefIndex(cityPath, cfg, store, openSessionInfos, storeRefAware)
	legacyOpenIdentifiers := make(map[string]struct{}, len(openSessionInfos)*5)
	for _, info := range openSessionInfos {
		if info.Closed {
			continue
		}
		for _, id := range sessionBeadAssigneeIdentitiesForConfigInfo(info, cfg) {
			legacyOpenIdentifiers[id] = struct{}{}
		}
	}

	var currentBeadClaimRefs []string
	if storeRefAware {
		currentBeadClaimRefs = assignedWorkClaimRefs(cityPath, cfg, store)
	}
	currentBeads := makeCurrentBeadReporters(cityPath, cfg, currentBeadClaimRefs, openSessionInfos, storeRefAware)
	currentBeadKeepCount := 0

	var released []releasedPoolAssignment
	claimGate := newForeignClaimGate(cfg, sessionStore)
	defer claimGate.log()
	var heldByGate heldByOrphanReleaseGate
	defer heldByGate.log()
	for i, wb := range assignedWorkBeads {
		if wb.Status != "open" && wb.Status != "in_progress" {
			continue
		}
		// A bead carrying bd's human label waits on a person. Route-scoped
		// dispatch serves it to no worker (config.PoolDemandServeRulesForQuery),
		// so no pool lane takes it back, and its holder may be a person, whom
		// no session answers to: a missing session is no evidence that the
		// claim is dead. Releasing it would only wipe the claim.
		if beadmeta.HasHumanLabel(wb.Labels) {
			continue
		}
		workStoreRef := ""
		if storeRefAware {
			workStoreRef = assignedWorkStoreRefs[i]
		}
		// Retain work the same tick's wake arm is about to act on: the release
		// pass runs first over a pre-tick snapshot in which a replacement
		// session bead may not exist yet, and releasing here both drops a live
		// claim and starves the wake demand that would have protected the slot.
		// Uncertainty about session materialization is not permission to reopen
		// work (retain rather than reap, gc-ft31x).
		if _, ok := protectedWakeWork[storeScopedBeadKey{StoreRef: workStoreRef, ID: wb.ID}]; ok {
			continue
		}
		assignee := strings.TrimSpace(wb.Assignee)
		if assignee == "" && wb.Status == "in_progress" && isCanonicalWorkflowRoot(wb) {
			continue
		}
		template := routedToOrLegacyWorkflowTarget(wb)
		if template == "" {
			continue
		}
		agentCfg := findAgentByTemplate(cfg, template)
		if agentCfg == nil || !agentCfg.SupportsGenericEphemeralSessions() {
			continue
		}
		// OPERATOR STOP LEVER (ga-h5435p), deliberately ahead of every liveness
		// check and of the detached probe, which spawns a subprocess: when the
		// switch is thrown for this rig the sweeper must do NOTHING for its
		// work, not merely decline the final write.
		//
		// Placed AFTER the candidacy filters above so the held count means
		// "claims this lever actually held" rather than "beads the loop walked
		// past" — the summary line is read as cutover evidence that the lever
		// took effect, so it has to be the honest number.
		//
		// With no usable store refs this tick the owning rig is resolved from
		// the bead itself, failing closed if it cannot be resolved while any rig
		// has the switch thrown.
		gateRig, gateAllowed := poolOrphanReleaseGate(cfg, workStoreRef, storeRefAware, wb)
		if !gateAllowed {
			heldByGate.add(gateRig, wb.ID)
			continue
		}
		// Resolved before the liveness gates because the graph-resident-session
		// probe below reads the same store; the missing-store report stays where
		// it was, so a bead skipped by a liveness gate never reaches it.
		ownerStore := assignedWorkOwnerStore(cfg, store, rigStores, assignedWorkStores, i, wb)
		if assignee == "" {
			// OUTSIDE the foreign-claim gate by construction: an empty assignee
			// carries no identity to test, so this arm shares the stated
			// residual with bare session names (see the package comment in
			// pool_orphan_foreign_identity.go). The damage class the gate
			// exists for — writing away another city's CLAIM — cannot occur
			// here, since there is no claim identity to strip; what this arm
			// touches is unassigned in_progress routing state only.
			if wb.Status != "in_progress" {
				continue
			}
		} else {
			if openSessionOwnsWork(legacyOpenIdentifiers, openIdentifiers, assignee, workStoreRef, storeRefAware) {
				continue
			}
			if assigneePreservesNamedSessionRoute(cfg, cityPath, template, assignee, workStoreRef, storeRefAware) {
				continue
			}
			// Ordered ahead of the store-listing probe below deliberately: both
			// are pure skip-gates with no mutation, so the released set is
			// identical either way, but this one answers from the in-memory
			// openSessionInfos snapshot while that probe issues a live
			// per-assignee store listing.
			if liveEphemeralSessionForTemplate(openSessionInfos, cfg, cityPath, agentCfg, assignee, template, workStoreRef, storeRefAware) {
				continue
			}
			// A replacement pool session can run work whose claim still names
			// its drained predecessor: it continued the work without
			// re-claiming, so no assignee spelling maps to it (#6362). Its own
			// currently_processing_bead_id is then the only evidence that the
			// work is alive, and holders accepts that evidence only from rows
			// that can be running the work (see currentBeadReporters). The
			// gate only retains: it rewrites neither the claim nor the session
			// row.
			if holders := currentBeads.holders(wb, agentCfg, workStoreRef, storeRefAware); len(holders) > 0 {
				currentBeadKeepCount++
				keepLog.log(wb.ID, assignee, currentBeadKeepReason(holders))
				continue
			}
			// The liveness question, behind the foreign-claim gate:
			// liveOpenSessionAssignmentExists answers from THIS city's stores
			// only, so for an identity this city neither configures nor has a
			// session record of, a missing session bead is unobservable rather
			// than absent and the claim is protected instead of probed. The
			// positive-evidence checks above can only ever SKIP a release, so
			// running them first costs nothing and keeps the protected count
			// reporting exactly the claims the gate saved.
			if claimGate.claimMayStillBeHeld(assignee, wb.ID, sessionStoreLiveAssignee) {
				continue
			}
			// The sessions binding is not the only ledger that can hold a session
			// bead. Graph-resident run sessions (gcg-session-*) are written into
			// the same store as the work they drive, so on a city whose graph
			// binding is separate from the sessions binding the probe above is
			// structurally blind to every graph-run assignee and releases live
			// claims. A session bead of that shape lives in the work bead's own
			// owner store, so probing that one store after the sessions store
			// misses closes the gap without enumerating every attached store.
			// ownerStore varies per bead, so the memo key must name the store.
			// assignedWorkStoreRefs is the index-aligned ref the caller already
			// uses to scope readiness (storeScopedBeadKey), but it only IDENTIFIES
			// the store when assignedWorkStores is what ownerStore came from: both
			// slices are index-aligned to the same leg, so equal refs mean the same
			// leg. Without that slice assignedWorkOwnerStore falls back to routing
			// each bead through storeForPoolAssignment(wb), and two beads sharing a
			// ref can then resolve to DIFFERENT stores — collapsing them onto one
			// cached answer could release a live holder's claim. Require both, and
			// leave the fallback unmemoized rather than risk that.
			if ownerStore != nil {
				live := false
				probeCallStart := time.Now()
				if storeAware && storeRefAware {
					memoizedProbeCount++
					live = memoizedLiveOpenSessionAssignmentExists(ownerStoreLiveAssignee, workStoreRef+"\x00"+assignee, ownerStore, assignee)
				} else {
					fallbackProbeCount++
					live = liveOpenSessionAssignmentExists(ownerStore, assignee)
				}
				probeElapsed += time.Since(probeCallStart)
				if live {
					continue
				}
			}
		}

		if ownerStore == nil {
			if storeAware {
				log.Printf("releaseOrphanedPoolAssignments: missing owner store for assigned work %q at index %d", wb.ID, i)
			}
			continue
		}
		// Named-agent work is proposed, never released (ga-9n8hjv fence #1): a
		// bare handle the session store resolves to a named session counts as
		// named. releaseListed applies the guard (releaseSeat.guard).
		guard, decided := orphanSweepGuard(cfg, sessionStore.Store, wb, namedGuard, handleGuards)
		if !decided {
			continue
		}
		// The verb's route guard is the one this sweep's pre-filter lacks:
		// an expanded workflow root's run_target is no lane (NEW-5).
		if out := releaseListed([]seatWorkHit{{store: ownerStore, bead: wb}}, releaseOrphan, releaseSeat{guard: guard}, cfg, ReleaseOpts{}); len(out.Released) == 0 {
			keepLog.log(wb.ID, assignee, out.Why[wb.ID])
			continue
		}
		released = append(released, releasedPoolAssignment{ID: wb.ID, Index: i})
	}
	if recordPhase != nil {
		recordPhase(TraceSiteControllerTickPhase, "bead_reconcile.release_orphaned_pool_assignments.release_sweep", sweepStart, map[string]any{
			"memoized_count":          memoizedProbeCount,
			"fallback_count":          fallbackProbeCount,
			"probe_ms":                probeElapsed.Milliseconds(),
			"current_bead_keep_count": currentBeadKeepCount,
		})
	}
	return released
}

// deadAssigneeKeepLog is the last logged keep reason by bead, so a claim the
// sweep keeps every tick (one its detached probe holds, an unserved route)
// logs once per reason, not per tick. Its owner (the controller, the v2 lane)
// keeps it across ticks; a nil log logs every keep.
type deadAssigneeKeepLog struct {
	mu   sync.Mutex
	last map[string]string
}

// log logs why the dead-assignee sweep kept id, when the reason changed
// since the last log, and reports whether it logged.
func (l *deadAssigneeKeepLog) log(id, assignee, why string) bool {
	if why == "" {
		return false
	}
	if l != nil {
		l.mu.Lock()
		repeat := l.last[id] == why
		if l.last == nil {
			l.last = make(map[string]string)
		}
		l.last[id] = why
		l.mu.Unlock()
		if repeat {
			return false
		}
	}
	log.Printf("releaseOrphanedPoolAssignments: kept %q of dead assignee %q: %s", id, assignee, why)
	return true
}

// releaseConfirmedOrphanSessionWork releases the pool-routed work still held by
// a session the reconciler has confirmed orphaned, so the close guard that
// refuses to close a seat holding work stops being a permanent block.
//
// This is the tie-break for the deadlock in ga-jrnou. An orphaned seat holding
// work is unreachable by every other lane: the close guard refuses while the
// work is assigned, the wake path is blocked because an orphaned base state
// raises BlockerMissingConfig, and releaseOrphanedPoolAssignments skips the work
// because the seat's session bead is still open — liveOpenSessionAssignmentExists
// tests bead status, not runtime liveness. Each lane defers to the others and
// the seat wedges indefinitely.
//
// The caller MUST have confirmed the runtime is observably dead. This function
// deliberately takes no liveness argument and performs no liveness probe: the
// orphan-close site is the only caller precisely because it has already failed
// closed on an unreadable liveness observation. Releasing work from a seat that
// is actually alive is data loss, not recovery (ga-g3pf0).
//
// Every per-bead gate from releaseOrphanedPoolAssignments applies, the roster
// gate taking the seat's own record as provenance (orphanCloseHold, shared
// with the v2 close effect), and the live re-read in
// liveWorkRowStillReleasable included — the tick snapshot names candidates
// but never by itself justifies a release.
//
// assignedWorkStores is the index-aligned snapshot of the legs the census read
// assignedWorkBeads through, and it is how a binding-resident row is released at
// all: gc.routed_to names a WORK ledger, and on a split city a graph-class step
// no longer lives there, so the routed fallback asks a store that answers "no
// such bead" and the release is silently skipped (ga-b0o6a). An absent slice
// (nil or empty) keeps the routed fallback, so callers that supply nothing are
// unchanged. A non-empty slice of any other length is a DIFFERENT snapshot, not
// a smaller one: in-range beads are still resolved through it, and out-of-range
// beads are skipped entirely rather than routed-fallback resolved. Callers must
// reject a misaligned slice before calling — see reconcileSessionBeads, which
// nils it and logs the mismatch.
//
// assignedWorkStoreRefs is the index-aligned store ref of each row (empty for
// the city store). The orphan_release stop lever reads the owning rig off it
// exactly as the sweep does; a slice of any other length is unusable, and the
// rig is then resolved from the bead.
func releaseConfirmedOrphanSessionWork(
	cfg *config.City,
	store beads.Store,
	rigStores map[string]beads.Store,
	assignedWorkBeads []beads.Bead,
	assignedWorkStores []beads.Store,
	assignedWorkStoreRefs []string,
	info session.Info,
) []releasedPoolAssignment {
	if cfg == nil || store == nil || len(assignedWorkBeads) == 0 {
		return nil
	}
	storeRefAware := len(assignedWorkStoreRefs) == len(assignedWorkBeads)
	identifiers := make(map[string]struct{}, 5)
	for _, id := range sessionAssignmentIdentifiersForConfigInfo(info, cfg) {
		if id = strings.TrimSpace(id); id != "" {
			identifiers[id] = struct{}{}
		}
	}
	if len(identifiers) == 0 {
		return nil
	}
	// The dead session may be a named one (a non-canonical or mislabeled bead
	// carrying the identity); its work is proposed, never released (ga-9n8hjv).
	var released []releasedPoolAssignment
	seat := releaseSeatOfInfo(info)
	seat.guard = namedReleaseGuardForSessionInfo(cfg, info)
	for i, wb := range assignedWorkBeads {
		assignee := strings.TrimSpace(wb.Assignee)
		if _, ok := identifiers[assignee]; !ok {
			continue
		}
		// The orphan close's own gates (the roster gate with the seat's record
		// as provenance, and the orphan_release stop lever), shared with the v2
		// close effect's orphan release (orphanCloseHold).
		workStoreRef := ""
		if storeRefAware {
			workStoreRef = assignedWorkStoreRefs[i]
		}
		if orphanCloseHold(cfg, seat, wb, workStoreRef, storeRefAware) != "" {
			continue
		}
		ownerStore := assignedWorkOwnerStore(cfg, store, rigStores, assignedWorkStores, i, wb)
		if ownerStore == nil {
			if len(assignedWorkStores) > 0 {
				log.Printf("releaseConfirmedOrphanSessionWork: missing owner store for assigned work %q at index %d", wb.ID, i)
			}
			continue
		}
		if out := releaseListed([]seatWorkHit{{store: ownerStore, bead: wb}}, releaseOrphan, seat, cfg, ReleaseOpts{}); len(out.Released) > 0 {
			released = append(released, releasedPoolAssignment{ID: wb.ID, Index: i})
		}
	}
	return released
}

// Why the orphan close holds a claim back (orphanCloseHold).
const (
	orphanCloseHeldForeign = "orphan-close-foreign" // the roster gate: an identity this city cannot observe
	orphanCloseHeldSwitch  = "orphan-close-off"     // the rig's orphan_release = false (ga-h5435p)
)

// orphanCloseHold is the orphan close's own two gates on one claim of the
// orphaned seat, for both engines: the legacy tie-break
// (releaseConfirmedOrphanSessionWork) and the v2 close effect's orphan release
// (ReleaseClaims under releaseOrphan). It returns "" when the claim may be
// released; otherwise it logs the hold, never silently, and returns why.
//
// THE ROSTER GATE, WITH THE SEAT'S OWN RECORD AS PROVENANCE (the #5952 carry,
// composed with #7763). The seat's identifiers include RAW metadata strings
// read off the store (the bead ID, session_name: see
// sessionAssignmentIdentifierRawInfo), and a stored value that collides with
// another city's <rig>/<name> identity would otherwise carry that identity
// straight into a release here. So an assignee the roster cannot observe is
// protected, as in the sweep, unless the orphaned seat's own record answers to
// it under a key that holds a qualified identity: its alias, its configured
// named identity or its alias history (session.HasRecordAnsweringTo's keys,
// the provenance the sweep's foreignClaimGate accepts). That keeps upstream's
// point about this site: a namepool seat's stable alias leaves the roster when
// its name leaves the namepool, an orphaned seat is exactly one whose config
// is gone, and refusing its own alias claim would re-wedge it (ga-jrnou). A
// bead ID or a session_name never legitimately holds "<rig>/<name>", so a
// qualified assignee matched only through one of those is the collision, and
// it is held.
//
// THE STOP LEVER (ga-h5435p). A thrown orphan_release = false stops every
// autonomous write to the rig's work, and the orphan close writes the same
// fields the sweep does. The rig is read off the claim's store ref when the
// caller has one (storeRefAware), so city-owned work is never held by a
// disabled rig (a held release leaves the orphaned seat holding the work, and
// the close guard then refuses to close it); only without a ref is the rig
// resolved from the bead, failing closed while any rig has the switch thrown.
//
// The shared-pack residual applies here as everywhere: a pool instance
// byte-identical across cities passes any roster test (see the package comment
// in pool_orphan_foreign_identity.go).
func orphanCloseHold(cfg *config.City, seat releaseSeat, wb beads.Bead, storeRef string, storeRefAware bool) string {
	assignee := strings.TrimSpace(wb.Assignee)
	if !poolAssigneeIsLocallyObservable(cfg, config.EffectiveCityName(cfg, ""), assignee) && !slices.Contains(seat.records, assignee) {
		log.Printf("releaseConfirmedOrphanSessionWork: protected %q (%s): assignee is not locally observable — refusing orphan-close release", assignee, wb.ID)
		return orphanCloseHeldForeign
	}
	if rigName, allowed := poolOrphanReleaseGate(cfg, storeRef, storeRefAware, wb); !allowed {
		if rigName == "" {
			rigName = "<unresolved>"
		}
		log.Printf("releaseConfirmedOrphanSessionWork: orphan_release=false held %s in rig %q: refusing orphan-close release of %q", wb.ID, rigName, assignee)
		return orphanCloseHeldSwitch
	}
	return ""
}

// orphanCloseClaims splits the claims an orphan close read through legs into
// those it may release and those orphanCloseHold holds back; each claim's
// store ref is the leg it was read on (orphanReleaseStoreRefOf).
func orphanCloseClaims(legs WorkLegs, seat releaseSeat, claims []seatWorkHit) (releasable, held []seatWorkHit) {
	for _, c := range claims {
		ref, aware := orphanReleaseStoreRefOf(legs, c.store)
		if orphanCloseHold(legs.cfg, seat, c.bead, ref, aware) != "" {
			held = append(held, c)
			continue
		}
		releasable = append(releasable, c)
	}
	return releasable, held
}

// assignedWorkOwnerStore resolves the store that owns the assigned work bead at
// index i: the index-aligned snapshot store when the caller supplied one (the
// store-aware form), otherwise the routed/prefix fallback. A nil result means
// the snapshot is misaligned or no store resolves, and the caller must skip the
// bead rather than guess at a store.
func assignedWorkOwnerStore(cfg *config.City, cityStore beads.Store, rigStores map[string]beads.Store, assignedWorkStores []beads.Store, i int, wb beads.Bead) beads.Store {
	if len(assignedWorkStores) > 0 {
		if i >= len(assignedWorkStores) {
			return nil
		}
		return assignedWorkStores[i]
	}
	return storeForPoolAssignment(cfg, cityStore, rigStores, wb)
}

// detachedProbeAllowsOrphanRelease reports whether the orphaned work bead may
// be released and whether its gc.detached probe must then be cleared. Work
// with a probe is released only when the probe attests its runtime dead; a
// probe that observed nothing (error or timeout) holds the work, tick after
// tick, until an observation decides it. The orphan releases, the stranded
// repair and the stranded diagnostic all decide by it, so work held here is
// neither released nor listed stranded. The hold log is rate-throttled per
// bead so a namespace that stays unobservable cannot flood the controller log.
func detachedProbeAllowsOrphanRelease(wb beads.Bead) (bool, bool) {
	spec := strings.TrimSpace(wb.Metadata[detachedProbeMetadataKey])
	if spec == "" {
		// An operator clearing gc.detached ends any hold, so a later hold
		// on this bead logs at once.
		forgetDetachedProbeHold(wb.ID)
		return true, false
	}

	result := probeDetachedWork(context.Background(), spec)
	switch result.Status {
	case detachedProbeAlive:
		forgetDetachedProbeHold(wb.ID)
		log.Printf("detached work %s: holding its claim: detached probe alive: %s", wb.ID, spec)
		return false, false
	case detachedProbeDead:
		forgetDetachedProbeHold(wb.ID)
		log.Printf("detached work %s: detached probe dead: %s", wb.ID, spec)
		return true, true
	default:
		logDetachedProbeHold(wb.ID, "detached work %s: holding its claim: detached probe %s: %s: %v", wb.ID, result.Status, spec, result.Err)
		return false, false
	}
}

func clearDetachedProbeMetadata(store beads.Store, id string) {
	if store == nil || id == "" {
		return
	}
	// The detached-probe metadata contract lives on a WORK bead, so route the
	// clear through the work-assignment front door rather than reaching the WORK
	// store directly. The façade emits the same SetMetadata(id, gc.detached, "")
	// empty-string clear (proven byte-identical by the recording-fake write test).
	wa := workAssignmentForStore(beads.WorkStore{Store: store})
	if err := wa.ClearDetachedProbe(id); err != nil {
		log.Printf("clearing detached probe metadata for %s: %v", id, err)
	}
}

const unresolvedOpenSessionStoreRef = "\x00unresolved"

// crossStoreOpenSessionStoreRef marks an open session whose backing agent is
// cross-store eligible (city-scoped). Such a session federates across every
// store (vp-kvp), so openSessionOwnsWork matches it against any work store-ref.
// The \x00 prefix cannot collide with a real rig name.
const crossStoreOpenSessionStoreRef = "\x00crossstore"

func makeOpenSessionStoreRefIndex(cityPath string, cfg *config.City, leading beads.Store, openSessionInfos []session.Info, storeRefAware bool) map[string]map[string]struct{} {
	index := make(map[string]map[string]struct{}, len(openSessionInfos)*5)
	if !storeRefAware {
		return index
	}
	// A property of the CITY, so it is resolved once rather than per session.
	claimRefs := assignedWorkClaimRefs(cityPath, cfg, leading)
	for _, info := range openSessionInfos {
		if info.Closed {
			continue
		}
		// The caller feeds the typed snapshot (OpenInfos()); read the session
		// through Info for both the store-ref resolution and the assignee
		// identities (WI-5 W4 — the boundary projection this loop used to carry
		// moved to the snapshot's load edge).
		storeRefs := openSessionReachableStoreRefInfo(cityPath, cfg, claimRefs, info)
		for _, id := range sessionBeadAssigneeIdentitiesForConfigInfo(info, cfg) {
			for _, storeRef := range storeRefs {
				addOpenSessionStoreRef(index, id, storeRef)
			}
		}
	}
	return index
}

// currentBeadReporters indexes the open rows whose
// currently_processing_bead_id can be evidence that the bead is running:
// awake ephemeral pool sessions of an agent that resolves, keyed by the bead
// each one reports. The dead-assignee sweep consults it (holders) only after
// every assignee-identity gate has missed.
//
// The pointer is weak evidence. Every writer stamps work whose assignee
// matched the row on that tick, and nothing clears it: it changes only when
// the row is anchored to other assigned work. So a row whose bead was handed
// to another session keeps naming it, and once that session dies the claim
// looks exactly like #6362: an awake row names a bead claimed by a closed row.
// The filters admit the pointer only where #6362 can happen:
//
//   - awake rows only: a row in any other state (asleep, drained, draining,
//     creating, suspended, quarantined) keeps its last pointer without
//     running it;
//   - ephemeral pool sessions only: a named session claims under its alias
//     or configured named identity, which its replacement answers to, so the
//     identity gates already keep the work a replacement continues, and a
//     manual session has no replacement. Both are long-lived, so their stale
//     pointers would hold a handed-off claim indefinitely.
//     isEphemeralSessionInfoForAgent alone does not exclude a legacy manual
//     row (session_origin=ephemeral with no pool marker), so the manual test
//     is isManualSessionInfoForAgent, the pairing poolSlotRetireOwnsSeat uses;
//   - a row whose agent does not resolve counts for nothing, although the
//     identity index lets such a row match every store;
//   - holders adds the per-claim filters: in_progress work, the work's own
//     routed agent, and a store the row reaches.
//
// One case remains, because it cannot be told apart from #6362: an awake pool
// session hands its bead to another session of the same agent, which dies
// holding it. The first session still reports the bead, so while it has no
// assigned work of its own the sweep keeps the dead claim. The keep lasts
// until that session leaves the awake state or is anchored to other work,
// which restamps its pointer
// (TestReleaseOrphanedPoolAssignments_HandedOffPointerKeepsUntilTheRowMovesOn).
// Every keep is logged, once per reason when the caller passes a keep log.
// Only a caller that passes a phase recorder, the legacy controller tick,
// also counts keeps (current_bead_keep_count); under the v2 reconciler and
// gc start the log is the only record.
type currentBeadReporters map[string][]currentBeadReporter

// currentBeadReporter is one row of currentBeadReporters.
type currentBeadReporter struct {
	rowID string
	// agent is the qualified name of the agent the row resolves to.
	agent string
	// storeRefs are the store refs the row reaches
	// (openSessionReachableStoreRefInfo), nil when the sweep is not store-ref
	// aware.
	storeRefs []string
}

// makeCurrentBeadReporters builds currentBeadReporters from the sweep's open
// session snapshot. claimRefs is the city-level assignedWorkClaimRefs answer,
// read only when storeRefAware.
func makeCurrentBeadReporters(cityPath string, cfg *config.City, claimRefs []string, openSessionInfos []session.Info, storeRefAware bool) currentBeadReporters {
	reporters := make(currentBeadReporters)
	for _, info := range openSessionInfos {
		bead := strings.TrimSpace(info.CurrentlyProcessingBeadID)
		if bead == "" || !openSessionInfoIsAwake(info) {
			continue
		}
		agentCfg := sessionAgentConfigInfo(cfg, info)
		if agentCfg == nil || !isEphemeralSessionInfoForAgent(info, agentCfg) || isManualSessionInfoForAgent(info, agentCfg) {
			continue
		}
		reporter := currentBeadReporter{rowID: info.ID, agent: agentCfg.QualifiedName()}
		if storeRefAware {
			reporter.storeRefs = openSessionReachableStoreRefInfo(cityPath, cfg, claimRefs, info)
		}
		reporters[bead] = append(reporters[bead], reporter)
	}
	return reporters
}

// holders returns, sorted, the rows that can be running wb: the rows
// reporting it that belong to agentCfg, the agent wb is routed to, and reach
// workStoreRef, the store the sweep read wb from. A pointer is a bare bead
// ID, so the store test keeps it from vouching for a same-ID bead in a store
// the row cannot reach, and a cross-store row reaches every store, as its
// assignee identities do. Only in_progress work has a holder: a session runs
// work it claimed, and an open bead left on a dead assignee (the #2793
// graph.v2 step shape) is no session's current work.
func (r currentBeadReporters) holders(wb beads.Bead, agentCfg *config.Agent, workStoreRef string, storeRefAware bool) []string {
	if agentCfg == nil || wb.Status != "in_progress" {
		return nil
	}
	agent := agentCfg.QualifiedName()
	var rows []string
	for _, reporter := range r[wb.ID] {
		if reporter.agent != agent {
			continue
		}
		if storeRefAware && !slices.Contains(reporter.storeRefs, crossStoreOpenSessionStoreRef) && !slices.Contains(reporter.storeRefs, workStoreRef) {
			continue
		}
		rows = append(rows, reporter.rowID)
	}
	slices.Sort(rows)
	return rows
}

// currentBeadKeepReason is the keep-log reason for a claim holders kept. The
// rows arrive sorted, so the reason stays stable across ticks and the
// deduplicating keep log records a long keep once.
func currentBeadKeepReason(holders []string) string {
	return fmt.Sprintf("awake pool session %s reports it as %s", strings.Join(holders, ", "), session.CurrentBeadIDKey)
}

// openSessionInfoIsAwake reports whether a row's lifecycle projects to awake:
// a stored "active" or "awake" state on a row that is not closed.
func openSessionInfoIsAwake(info session.Info) bool {
	return session.ProjectLifecycle(session.LifecycleInputFromInfo(info)).BaseState == session.BaseStateActive
}

func addOpenSessionStoreRef(index map[string]map[string]struct{}, identifier, storeRef string) {
	identifier = strings.TrimSpace(identifier)
	if identifier == "" {
		return
	}
	refs := index[identifier]
	if refs == nil {
		refs = make(map[string]struct{}, 1)
		index[identifier] = refs
	}
	refs[storeRef] = struct{}{}
}

func openSessionOwnsWork(legacyIdentifiers map[string]struct{}, scopedIdentifiers map[string]map[string]struct{}, assignee, workStoreRef string, storeRefAware bool) bool {
	if !storeRefAware {
		_, ok := legacyIdentifiers[assignee]
		return ok
	}
	refs := scopedIdentifiers[assignee]
	if refs == nil {
		return false
	}
	if _, ok := refs[unresolvedOpenSessionStoreRef]; ok {
		return true
	}
	if _, ok := refs[crossStoreOpenSessionStoreRef]; ok {
		return true
	}
	_, ok := refs[workStoreRef]
	return ok
}

func storeForPoolAssignment(cfg *config.City, cityStore beads.Store, rigStores map[string]beads.Store, wb beads.Bead) beads.Store {
	if cfg == nil || len(rigStores) == 0 {
		return cityStore
	}
	routed := routedToOrLegacyWorkflowTarget(wb)
	if routed != "" {
		if slash := strings.IndexByte(routed, '/'); slash > 0 {
			if store := rigStores[routed[:slash]]; store != nil {
				return store
			}
		}
	}
	idPrefix := sling.BeadPrefixForCity(cfg, wb.ID)
	for _, rig := range cfg.Rigs {
		if strings.EqualFold(idPrefix, rig.EffectivePrefix()) {
			if store := rigStores[rig.Name]; store != nil {
				return store
			}
		}
	}
	return cityStore
}

func isRecoverableUnassignedInProgressPoolWork(cfg *config.City, wb beads.Bead) bool {
	if wb.Status != "in_progress" || strings.TrimSpace(wb.Assignee) != "" {
		return false
	}
	template := routedToOrLegacyWorkflowTarget(wb)
	if template == "" {
		return false
	}
	if isCanonicalWorkflowRoot(wb) {
		return false
	}
	agentCfg := findAgentByTemplate(cfg, template)
	return agentCfg != nil && agentCfg.SupportsGenericEphemeralSessions()
}

func isCanonicalWorkflowRoot(wb beads.Bead) bool {
	return sourceworkflow.IsWorkflowRoot(wb) && legacyWorkflowRunTarget(wb) == ""
}

// releaseOrphanedPoolAssignment clears wb's assignment (assignee -> "",
// status -> open) plus the session-affinity metadata, preferring the store's
// atomic conditional release so a legitimate re-claim landing between the
// orphan staleness check and the release write is never clobbered.
//
// Release order:
//
// First, when conditional_writes resolves a writer and wb carries a revision,
// release assignment and metadata in one UpdateIfMatch guarded by that
// revision. Conflicts are left for a later tick's fresh snapshot.
// Required-but-unavailable capability refuses the release. Otherwise,
// including for snapshots at revision 0 whose live row is not (a store whose
// lists carry no revision, such as BdStore), the legacy paths below apply:
//
//  1. beads.ConditionalAssignmentReleaser.ReleaseIfCurrent when the store
//     offers it for this snapshot shape (in_progress with a non-empty assignee
//     — the verb's contract), the bead carries no active continuation-group
//     routing vector (see beadHasActiveContinuationGroup), AND the release
//     clears no dead gc.detached probe. On BdStore this runs bd's
//     conditional-release verb (`bd update --if-assignee --if-status`); a bd
//     without it answers ErrConditionalReleaseUnsupported and the release
//     falls through to 2.
//  2. Otherwise releasePoolAssignmentWithRecheck: status, assignee and the
//     metadata as one write fenced on the snapshot's (status, assignee), so a
//     claim landing after the snapshot is never clobbered. Because the one
//     write also clears the metadata, it is the correct path for
//     continuation-group beads, whose group is never exposed on an open,
//     unassigned bead, and for a dead gc.detached, which a failed second
//     write would leave on the reopened bead: its next claim would inherit
//     the dead probe, and once that probe's socket is gone, hold for good. A
//     store that cannot fence the write is refused and logged rather than
//     written blind.
//
// guard is REQUIRED (ga-9n8hjv, fence #1): when it names the work as a named
// agent's, nothing is released and the release is PROPOSED on the bead instead
// (see named_release_guard.go). It returns false then, as for any skipped release.
func releaseOrphanedPoolAssignment(store beads.Store, wb beads.Bead, clearDetached bool, guard namedReleaseGuard) bool {
	if store == nil || strings.TrimSpace(wb.ID) == "" {
		return false
	}
	if reason := guard.withholdReasonForBead(wb); reason != "" {
		if _, err := proposeNamedRelease(store, wb, reason, orphanReleaseAuditPath, log.Writer()); err != nil {
			log.Printf("releaseOrphanedPoolAssignments: %v", err)
		}
		return false
	}
	update := beads.UpdateOpts{
		Assignee: stringPtr(""),
		Status:   stringPtr("open"),
		Metadata: clearedSessionAffinityMetadata(),
	}
	if clearDetached {
		update.Metadata[detachedProbeMetadataKey] = ""
	}
	if released, handled, err := releaseWorkAssignmentIfRevisionMatches(store, wb, update); handled {
		if err != nil {
			log.Printf("releaseOrphanedPoolAssignments: %v", err)
		}
		return released
	}
	// On the legacy path, ReleaseIfCurrent swaps only status/assignee, so the
	// metadata clear rides a second write. A continuation-group bead and a
	// dead gc.detached bypass it: a group left in that gap is exposed on a
	// claimable bead, and a probe left by a failed second write rides into the
	// next claim. The fenced fallback clears status, assignee, and metadata in
	// one write.
	if !beadHasActiveContinuationGroup(wb) && !clearDetached {
		if released, handled := releasePoolAssignmentIfCurrent(store, wb); handled {
			if !released {
				return false
			}
			clearReleasedPoolAssignmentMetadata(store, wb.ID)
			return true
		}
	}
	return releasePoolAssignmentWithRecheck(store, wb, clearDetached)
}

// beadHasActiveContinuationGroup reports whether wb still advertises the active
// continuation-group routing vector (gc.continuation_group). Such beads must
// skip the two-write CAS release path: ReleaseIfCurrent swaps only
// status/assignee, so the follow-up metadata clear rides a separate write, and
// in that gap the bead is open and unassigned while gc.continuation_group is
// still set. A concurrent `gc hook --claim` can then vacuum the bead (or its
// {root, group} siblings) onto a new session via the stale group —
// preassignHookContinuationGroup / hookListContinuationWithBdStore route on
// gc.continuation_group + gc.root_bead_id. Routing these beads through
// releasePoolAssignmentWithRecheck clears status, assignee, and the affinity
// metadata in a single write, so the group is never visible on a claimable
// bead. gc.session_affinity is an advisory marker no routing path reads (see the
// beadmeta.SessionAffinityMetadataKeys doc), so it needs no such guard and the
// CAS path still clears it. Lift this once bd's native conditional-release verb
// can clear the metadata in the same guarded write (BdStore.ReleaseIfCurrent
// SEAM).
func beadHasActiveContinuationGroup(wb beads.Bead) bool {
	return strings.TrimSpace(wb.Metadata[beadmeta.ContinuationGroupMetadataKey]) != ""
}

// releasePoolAssignmentIfCurrent attempts the store's atomic conditional
// release. handled=false means the store cannot conditionally release this
// snapshot (no ConditionalAssignmentReleaser, ErrConditionalReleaseUnsupported,
// or a snapshot shape outside the verb's contract) and the caller must take
// the fenced fallback. handled=true with released=false means the store
// answered authoritatively and the release must NOT be retried unconditionally.
func releasePoolAssignmentIfCurrent(store beads.Store, wb beads.Bead) (released, handled bool) {
	expectedAssignee := strings.TrimSpace(wb.Assignee)
	// ReleaseIfCurrent's contract covers in_progress assignments only, and bd
	// backends may persist an unassigned bead as SQL NULL rather than '', so
	// open-status strands (issue #2793) and assignee-less in_progress recovery
	// take the fenced fallback.
	if wb.Status != "in_progress" || expectedAssignee == "" {
		return false, false
	}
	releaser, ok := store.(beads.ConditionalAssignmentReleaser)
	if !ok {
		return false, false
	}
	released, err := releaser.ReleaseIfCurrent(wb.ID, expectedAssignee)
	if err != nil {
		if errors.Is(err, beads.ErrConditionalReleaseUnsupported) {
			return false, false
		}
		// The store supports conditional release but this attempt failed
		// (transient backend error). Skip the tick rather than downgrade to an
		// unconditional write that could clobber a concurrent re-claim; the
		// reconciler retries next tick.
		log.Printf("releaseOrphanedPoolAssignments: conditional release failed for %s: %v", wb.ID, err)
		return false, true
	}
	if !released {
		log.Printf("releaseOrphanedPoolAssignments: skipping release for %s: assignment changed since snapshot (re-claimed or transitioned)", wb.ID)
	}
	return released, true
}

// clearReleasedPoolAssignmentMetadata clears session-affinity metadata after a
// successful conditional release. The clear rides a separate metadata-only
// write because ReleaseIfCurrent only swaps status/assignee. A failure here
// does not undo the release: stale affinity keys are overwritten on the next
// assignment. Metadata a failed clear must not leave behind (a continuation
// group, a dead gc.detached) never reaches this write: such releases take
// releasePoolAssignmentWithRecheck.
func clearReleasedPoolAssignmentMetadata(store beads.Store, id string) {
	metadata := clearedSessionAffinityMetadata()
	if err := store.Update(id, beads.UpdateOpts{Metadata: metadata}); err != nil {
		log.Printf("releaseOrphanedPoolAssignments: clearing metadata after releasing %s: %v", id, err)
	}
}

// releasePoolAssignmentWithRecheck is the release for snapshots
// ReleaseIfCurrent cannot take: open-status strands (#2793), assignee-less
// in_progress recovery, continuation-group beads (beadHasActiveContinuationGroup),
// releases that clear a dead gc.detached, and stores without the verb. It
// writes status, assignee and the metadata as ONE write fenced on the
// snapshot's (status, assignee) (releaseAssignmentFenced): bd's guarded update
// on BdStore, otherwise an UpdateIfMatch on a live re-read's revision. A claim
// that lands after the snapshot fails the fence and is kept; the next sweep
// decides again.
//
// A store that can fence neither way (a bd without --if-status/--if-assignee,
// a legacy SQLite layout, the exec store) is refused and logged, never released
// by an unconditional write: a clobbered claim reads back empty and leaves no
// trace. Such a bead stays assigned until the store can fence or, for a release
// that need not be one write, its snapshot fits ReleaseIfCurrent.
func releasePoolAssignmentWithRecheck(store beads.Store, wb beads.Bead, clearDetached bool) bool {
	opts := beads.UpdateOpts{
		Assignee: stringPtr(""),
		Status:   stringPtr("open"),
		Metadata: clearedSessionAffinityMetadata(),
	}
	if clearDetached {
		opts.Metadata[detachedProbeMetadataKey] = ""
	}
	outcome, err := releaseAssignmentFenced(store, wb, opts)
	switch {
	case err != nil:
		log.Printf("releaseOrphanedPoolAssignments: releasing orphaned pool assignment %s: %v", wb.ID, err)
	case outcome == fencedReleaseApplied:
		return true
	case outcome == fencedReleaseChanged:
		log.Printf("releaseOrphanedPoolAssignments: skipping release for %s: assignment changed between staleness check and release write", wb.ID)
	case outcome == fencedReleaseLost:
		log.Printf("releaseOrphanedPoolAssignments: skipping release for %s: the bead changed after the re-read", wb.ID)
	default:
		log.Printf("releaseOrphanedPoolAssignments: refusing to release %s: the store cannot release it conditionally", wb.ID)
	}
	return false
}

func liveOpenSessionAssignmentExists(store beads.Store, assignee string) bool {
	assignee = strings.TrimSpace(assignee)
	if store == nil || assignee == "" {
		return false
	}
	if liveSessionBeadExistsByIdentity(store, assignee) {
		return true
	}
	// NOTE: this call site intentionally keeps a label-only query — not
	// the Type+Label union from session.ListAllSessionBeads. The
	// orphan-release tests (TestReleaseOrphanedPoolAssignments_*) set up
	// city session beads with Type=session but no gc:session label and
	// assert that rig work pointing at a session_name only reachable via
	// the typed bead IS released. Switching this query to the union
	// would surface those typed beads as "live" and cause the work to
	// be skipped instead of released, regressing
	// ReopensRigStoreMissingPoolAssignee and
	// ReleasesRigWorkAssignedToUnreachableOpenSession. The label-loss
	// bug this PR is fixing manifests in the snapshot/list/reconciler
	// paths; orphan release continues to treat the label as the
	// authoritative liveness signal.
	sessions, err := store.List(beads.ListQuery{
		Label: sessionBeadLabel,
		Live:  true,
	})
	if err != nil {
		log.Printf("releaseOrphanedPoolAssignments: live session validation failed for assignee %q: %v", assignee, err)
		return true
	}
	for _, sb := range sessions {
		if sb.Status == "closed" || !isSessionBead(sb) {
			continue
		}
		for _, id := range sessionBeadAssigneeIdentities(sb) {
			if assignee == id {
				return true
			}
		}
	}
	return false
}

// memoizedLiveOpenSessionAssignmentExists caches liveOpenSessionAssignmentExists
// under a caller-supplied key for the duration of one orphan-release sweep.
//
// The underlying probe's expensive arm is an assignee-independent live listing of
// every session bead in the store, so repeating it for each work bead is pure
// redundant I/O against the store the reconciler is already blocked on. The key
// must identify the store as well as the assignee wherever more than one store is
// probed; a caller with no stable store identifier must call the unmemoized form.
func memoizedLiveOpenSessionAssignmentExists(memo map[string]bool, key string, store beads.Store, assignee string) bool {
	if memo == nil {
		return liveOpenSessionAssignmentExists(store, assignee)
	}
	if cached, ok := memo[key]; ok {
		return cached
	}
	live := liveOpenSessionAssignmentExists(store, assignee)
	memo[key] = live
	return live
}

func liveSessionBeadExistsByIdentity(store beads.Store, assignee string) bool {
	for _, id := range directSessionBeadIDCandidates(assignee) {
		sb, err := store.Get(id)
		if err != nil {
			continue
		}
		if sb.Status == "closed" || !isSessionBead(sb) {
			continue
		}
		for _, candidate := range sessionBeadAssigneeIdentities(sb) {
			if assignee == candidate {
				return true
			}
		}
	}
	return false
}

// directSessionBeadIDCandidates returns the bead IDs a work-bead assignee could
// name, so liveSessionBeadExistsByIdentity can resolve the owning session bead
// with a direct Get instead of depending on the open-session snapshot or the
// live gc:session label list.
//
// A pool assignee is PoolSessionName(template, beadID) —
// "<sanitized-template-base>-<beadID>" — and bead IDs contain a "-" themselves
// ("th-vb20q"), so the ID is not simply the final "-"-delimited segment.
// Enumerating every suffix that begins just after a "-" covers both the modern
// form and the legacy "-mc-" form without special-casing either.
//
// Extra candidates cannot produce a false "session is live" answer: the caller
// still requires the resolved bead to be a non-closed session bead whose own
// assignee identities contain this exact assignee.
func directSessionBeadIDCandidates(assignee string) []string {
	assignee = strings.TrimSpace(assignee)
	if assignee == "" {
		return nil
	}
	candidates := []string{assignee}
	for i := 0; i < len(assignee); i++ {
		if assignee[i] != '-' {
			continue
		}
		// A qualified agent name encodes "/" as "--" (agent.SessionNameFor),
		// so the byte after a "-" can be another "-". Such a suffix is never a
		// bead ID, and stores that shell out would read it as a flag.
		suffix := assignee[i+1:]
		if suffix == "" || suffix[0] == '-' {
			continue
		}
		candidates = append(candidates, suffix)
	}
	return candidates
}

// liveWorkRowStillReleasable is the pre-release staleness check for the two
// sweep decision sites (ga-91tu1o): the live row must still hold the
// snapshot's status and assignee, and a read failure counts as "not
// releasable". Both sites choose their guards from the cached
// assigned-work snapshot: the routed template picks the named- and
// ephemeral-session guards and the rig gate, the canonical-root shape exempts
// workflow roots, the gc.detached spec decides whether a probe runs, and
// gc.continuation_group picks the single-write recheck release over the
// two-write CAS path. A live status+assignee match does not cover those inputs.
// The cache heals a missed event on its periodic full rescan (every 30-120s,
// CachingStore reconcile), but a sweep inside that window decides on the stale
// snapshot. The live row must therefore carry the same inputs; any divergence
// skips the release for this pass, logged, and a later pass decides once the
// snapshot agrees with the row. This can only withhold a release.
func liveWorkRowStillReleasable(store beads.Store, snapshot beads.Bead, assignee string) bool {
	live, found, err := liveWorkAssignmentRow(store, snapshot.ID, snapshot.Status)
	if err != nil {
		log.Printf("releaseOrphanedPoolAssignments: live work validation failed for %q: %v", snapshot.ID, err)
		return false
	}
	if !found || strings.TrimSpace(live.Assignee) != strings.TrimSpace(assignee) {
		return false
	}
	if diff := orphanReleaseInputsDiff(snapshot, live); diff != "" {
		log.Printf("releaseOrphanedPoolAssignments: skipping release for %s: cached snapshot diverges from the live row (%s)", snapshot.ID, diff)
		return false
	}
	return true
}

// orphanReleaseInputsDiff names the release-decision inputs that differ between
// the cached snapshot and the live row, or "" when they agree.
func orphanReleaseInputsDiff(snapshot, live beads.Bead) string {
	var diffs []string
	if a, b := routedToOrLegacyWorkflowTarget(snapshot), routedToOrLegacyWorkflowTarget(live); a != b {
		diffs = append(diffs, fmt.Sprintf("routed target %q -> %q", a, b))
	}
	if a, b := isCanonicalWorkflowRoot(snapshot), isCanonicalWorkflowRoot(live); a != b {
		diffs = append(diffs, fmt.Sprintf("canonical workflow root %t -> %t", a, b))
	}
	for _, key := range []string{detachedProbeMetadataKey, beadmeta.ContinuationGroupMetadataKey} {
		if a, b := strings.TrimSpace(snapshot.Metadata[key]), strings.TrimSpace(live.Metadata[key]); a != b {
			diffs = append(diffs, fmt.Sprintf("%s %q -> %q", key, a, b))
		}
	}
	return strings.Join(diffs, "; ")
}

func assigneePreservesNamedSessionRoute(cfg *config.City, cityPath, template, assignee, workStoreRef string, storeRefAware bool) bool {
	if cfg == nil {
		return false
	}
	// Resolve through the assignee-aware lookup: a named session claims work
	// under its runtime name ("seth.seth" claims as "seth__seth"), and the
	// identity-only lookup left this guard inert for exactly that form
	// (ga-e70d2). With the session bead closed, openSessionOwnsWork and
	// liveOpenSessionAssignmentExists both answer false, so this is the only
	// thing keeping a configured named session's claim from being released to a
	// backup worker.
	spec, ok := findNamedSessionSpecForAssignee(cfg, cfg.EffectiveCityName(), assignee)
	if !ok {
		return false
	}
	if namedSessionBackingTemplate(spec) != template {
		return false
	}
	if !storeRefAware {
		return true
	}
	// City-scoped named sessions federate across every store (vp-kvp), exactly
	// as filterAssignedWorkBeadsForSessionWake already treats them. Without this
	// a live city-scoped named holder's rig-routed claim is released and a backup
	// worker is minted on the same bead — the named-route analog of the
	// pool-worker openSessionOwnsWork cross-store fix (#3453).
	if agentIsCrossStoreEligible(spec.Agent) {
		return true
	}
	return assignedWorkStoreRefForAgent(cityPath, cfg, spec.Agent) == workStoreRef
}

// liveEphemeralSessionForTemplate reports whether the bead's own assignee IS
// the bare template name — some routing paths write the template, not a
// concrete session identity, into Assignee (e.g. an initial claim before a
// session materializes) — AND a live ephemeral session for that template
// exists to back it.
//
// Scoping on assignee == template is load-bearing, not incidental: a
// genuinely dead NAMED-session assignee (e.g. "sess-dead-999") can share a
// template with an unrelated LIVE sibling session, and that sibling must
// never shield the dead assignee's claim from reclamation. An earlier version
// of this check asked only "does any live session for this template exist",
// which let a live sibling mask an unrelated dead assignee indefinitely
// (ga-r22k2y round-1 defect). Requiring the assignee itself to equal the
// template confines this gate to the one shape it exists for.
func liveEphemeralSessionForTemplate(openSessionInfos []session.Info, cfg *config.City, cityPath string, agentCfg *config.Agent, assignee, template, workStoreRef string, storeRefAware bool) bool {
	template = strings.TrimSpace(template)
	if template == "" || strings.TrimSpace(assignee) != template {
		return false
	}
	for _, info := range openSessionInfos {
		if info.Closed {
			continue
		}
		if strings.TrimSpace(info.Template) != template {
			continue
		}
		// The gate is named for ephemeral pool sessions and must hold to that:
		// a configured named or manual session sharing this template does not
		// serve the bare-template claim, and being long-lived it would shield
		// the bead from reclamation indefinitely.
		if !isEphemeralSessionInfoForAgent(info, agentCfg) {
			continue
		}
		if !storeRefAware {
			return true
		}
		if agentIsCrossStoreEligible(agentCfg) {
			return true
		}
		if assignedWorkStoreRefForAgent(cityPath, cfg, agentCfg) == workStoreRef {
			return true
		}
	}
	return false
}

func stringPtr(s string) *string { return &s }
