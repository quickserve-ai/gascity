package beadmeta

import "strings"

// HoldMayorLabel and HoldExternalLabel are the two canonical hold:<value>
// bd label values (engdocs/contributors/hold-label-conventions.md,
// ga-tug8ry.1): "the required next actor is the mayor" and "the required
// next actor or condition is outside this bd instance's control",
// respectively. They are bd label *values* (data a bead carries in its
// Labels []string), not role names — a role-neutral dispatcher checks for
// their presence without knowing or caring who "mayor" is (ga-5736js).
const (
	HoldMayorLabel    = "hold:mayor"
	HoldExternalLabel = "hold:external"
)

// DispatchHoldLabels is the complete set of hold label values naming a bead
// whose required next actor or condition is, by construction, not the worker
// looking at it. Two different questions consume this list, and they answer
// oppositely — conflating them is what produced both ga-5736js and gas-kg6:
//
//   - "Is this bead WORK for whoever is asking?" — always no. Route-scoped,
//     unassigned automatic dispatch (Tier 3 pool-demand queries and the
//     control dispatcher's routed/run-target tiers) must exclude these
//     (ga-5736js), and so must every path that serves a bead to an agent as
//     work — including the assignee-scoped crash-recovery tier, the
//     assigned-ready tier (assignedReadyTierCommand and its bd-1.0.4 wisp
//     probe ephemeralAssignedReadyProbeScript, #8010), the `gc hook --claim`
//     result (gas-kg6) and the continuation-group siblings a claim pre-assigns
//     (preassignHookContinuationGroup, #6026). A held bead handed back as work
//     cannot be advanced, is never released, and so is re-served forever.
//
//   - "Does a session still need to EXIST for this bead?" — hold is
//     irrelevant; the assignment is a real ownership fact either way. The
//     demand/liveness tier that answers this (filterReadyByAssignee) stays
//     hold-transparent by design and must never filter on this list
//     (ga-5736js), or a parked bead's owner would go invisible to the pool and
//     to crash recovery.
//
// The short rule: filter on holds when deciding what to DO, never when
// deciding who EXISTS.
//
// Waking a session for assigned OPEN work is a "what to DO" decision: the only
// thing the woken session can do with the row is ask its hook for it, and the
// hook refuses held rows. So the controller's assigned-work WAKE readiness, its
// keep-awake probe and the drain-ack claimability classifier exclude open held
// work (HasDispatchHold), while the assignment itself stays visible to orphan
// release, pool accounting and the in_progress ownership tiers above.
var DispatchHoldLabels = []string{HoldMayorLabel, HoldExternalLabel}

// HumanLabel is bd's native label for a bead waiting on a person's decision
// (`bd human list` enumerates the beads that carry it). It is deliberately NOT a
// dispatch hold and is absent from DispatchHoldLabels: that list is fixed at the
// two canonical holds, and the hook's held-candidate filter and the in_progress
// serve gate iterate it, so adding human there would also park beads already
// assigned to an agent. Route-scoped, unassigned dispatch excludes it all the
// same, for the reason it excludes a hold: a worker cannot advance a bead that
// is waiting on a person, and serving it back on every tick burns a turn each
// time (ga-7yfnyv). The assignee-scoped tiers stay transparent to it. The
// dead-assignee sweep (releaseOrphanedPoolAssignments) skips it too: released,
// it would be served to no one, and its holder may be a person, whom no session
// answers to.
const HumanLabel = "human"

// HasHumanLabel reports whether labels carry HumanLabel. It compares the way
// the route-scoped serve filter does (bd's --exclude-label, mirrored by the
// controller's demand predicate): trimmed and exact, so a "Human" bead is
// served as ordinary work and is not a person's bead here either.
func HasHumanLabel(labels []string) bool {
	for _, label := range labels {
		if strings.TrimSpace(label) == HumanLabel {
			return true
		}
	}
	return false
}

// HasDispatchHold reports whether labels carry one of DispatchHoldLabels. It is
// the label comparison the hold-aware WORK-SERVING decisions answer with: the
// hook's serve filter (isHeldHookCandidate), continuation-group pre-assignment
// (preassignHookContinuationGroup), and three controller gates over OPEN rows —
// wake readiness and the keep-awake probe (both through assignedOpenWorkHeld)
// and the drain-ack claimability classifier (classifyDemandRowClaimability).
// So held OPEN assigned work is never wake readiness, keep-awake work or a
// drain-ack strand, which ended the wake/drain loop where an on-demand named
// session was re-woken every tick for assigned hold:external work its hook
// drained past as no_work. The controller's route-restore lanes consult it too
// (isDetachedHandoffOrphanCandidate, carriedPoolRoute): a held bead's empty
// gc.routed_to is a parking decision, not a lost route, so it is not re-stamped.
//
// Pool accounting (filterAssignedWorkBeadsForPoolDemandAt) drops a held OPEN
// assigned row whose claimant is gone (ga-v28pab), but still counts one whose
// claimant is live or whose agent runs its own WorkQuery; and held in_progress
// work still keeps its owner's session in demand and awake, a claimed ownership
// fact (ga-5736js). The route-scoped filters that mirror `bd ready --exclude-label`
// (filterReadyByRoute, the work query's jq hold clause) compare the values
// exactly rather than through this function.
//
// The comparison is trimmed and case-insensitive because the hook's filter is
// the last word on what a session is served, and it compares that way: a
// "Hold:External" row is stripped by the hook, so it is not work either.
func HasDispatchHold(labels []string) bool {
	for _, label := range labels {
		label = strings.TrimSpace(label)
		for _, hold := range DispatchHoldLabels {
			if strings.EqualFold(label, hold) {
				return true
			}
		}
	}
	return false
}

// FreezeDeferredLabel marks work deferred by a fork freeze. A town parks
// unclaimed work under it or under any hold:* label ("hold:human",
// "hold:clock", "hold:human-decision", ...), and none of those values is a
// canonical dispatch hold, so before HasOpenWorkPark a named seat's
// `gc hook --claim` served the parked bead back as work and flipped it to
// in_progress (ga-v28pab).
const FreezeDeferredLabel = "freeze:deferred"

// HasOpenWorkPark reports whether labels park an UNCLAIMED bead: a canonical
// dispatch hold (HasDispatchHold, trimmed and case-insensitive), any hold:*
// label (HasHoldLabel, the single definition in hold.go, the same rule the
// route-scoped work query's jq clause applies), or "freeze:deferred" (trimmed,
// case-insensitive, as the controller's demand predicate compares it). It answers the same "is this WORK for whoever asks?" question as
// HasDispatchHold, for unclaimed rows only: the hook's serve filter (for
// candidates not yet in_progress or hooked), the controller's open-work wake
// gate (assignedOpenWorkHeld), the drain-ack claimability classifier and
// continuation-group pre-assignment. A claimed bead stays on HasDispatchHold
// alone, so a seat's own in_progress park (a hold:cert-wait park is
// in_progress by town doctrine) is still served to it.
func HasOpenWorkPark(labels []string) bool {
	if HasDispatchHold(labels) || HasHoldLabel(labels) {
		return true
	}
	for _, label := range labels {
		if strings.EqualFold(strings.TrimSpace(label), FreezeDeferredLabel) {
			return true
		}
	}
	return false
}

// OpenWorkParkExactLabels are the open-work park labels a bd reader can
// exclude by exact match (--exclude-label, or NOT label= in a bd query): the
// canonical dispatch holds plus FreezeDeferredLabel. The rest of the
// HasOpenWorkPark rule, any other "hold:*" label, is a prefix bd cannot match,
// so queries strip it with OpenWorkParkExcludeSelectJQ after the read.
func OpenWorkParkExactLabels() []string {
	return append(append([]string(nil), DispatchHoldLabels...), FreezeDeferredLabel)
}

// OpenWorkParkExcludeSelectJQ is HasOpenWorkPark for shell/jq consumers of bd
// --json rows: it keeps only rows with no "hold:*" label (the canonical dispatch
// holds start with it too) and no "freeze:deferred" label. Each label is
// trimmed of surrounding whitespace first, as strings.TrimSpace does in
// HasOpenWorkPark; freeze:deferred compares case-insensitively, as
// HasOpenWorkPark and the controller's demand predicate do; the hold: prefix is
// case-sensitive, like HasHoldLabel and HoldParkExcludeSelectJQ, and the hook's
// Go-side filter (isHeldHookCandidate) still catches a mixed-case canonical
// hold. Needs jq's regex support (sub), which every supported jq build has.
const OpenWorkParkExcludeSelectJQ = `select(([(.labels // [])[] | sub("^\\s+"; "") | sub("\\s+$"; "") | select(startswith("` + HoldLabelPrefix + `") or (ascii_downcase == "` + FreezeDeferredLabel + `"))] | length) == 0)`
