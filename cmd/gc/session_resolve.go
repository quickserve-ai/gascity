// session_resolve.go provides CLI-level session resolution.
// The core resolution logic lives in internal/session.ResolveSessionID.
package main

import (
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/session"
)

// resolveSessionID delegates to session.ResolveSessionID.
func resolveSessionID(store beads.Store, identifier string) (string, error) {
	return session.ResolveSessionID(beads.SessionStore{Store: store}, identifier)
}

type namedSessionResolveOptions struct {
	allowClosed         bool
	materialize         bool
	materializeMetadata map[string]string
	// skipExactID skips the bead-id lookup for a caller that has just made it
	// (resolveExactSessionInfo), so a miss is not asked twice.
	skipExactID bool
	// beforeReopen, when materializing, is called with the id of a closed
	// configured named row before it is reopened; an error leaves the row
	// closed and is the resolution's.
	beforeReopen func(id string) error
	// stderr, when materializing, receives the materializer's report of a
	// session start it left to the reconciler (noteDeferredSessionStart); nil
	// discards it, for a caller that reports the start itself.
	stderr io.Writer
	// observeOnly: the resolution writes nothing, not even the empty-type
	// heal of scanned rows (resolveOpenQualifiedAliasBasename).
	observeOnly bool
}

const templateTargetPrefix = "template:"

var errNamedSessionConflict = errors.New("configured named session conflict")

func resolveConfiguredNamedSessionID(
	cityPath string,
	cfg *config.City,
	store beads.Store,
	identifier string,
	opts namedSessionResolveOptions,
) (string, bool, error) {
	if cfg == nil || store == nil {
		return "", false, fmt.Errorf("%w: %q", session.ErrSessionNotFound, identifier)
	}
	cityName := config.EffectiveCityName(cfg, filepath.Base(cityPath))
	spec, ok, err := findNamedSessionSpecForTarget(cfg, cityName, identifier)
	if err != nil {
		return "", false, err
	}
	if !ok {
		return "", false, fmt.Errorf("%w: %q", session.ErrSessionNotFound, identifier)
	}
	lookup, err := session.LookupConfiguredNamedSession(beads.SessionStore{Store: store}, spec)
	if err != nil {
		return "", true, fmt.Errorf("looking up configured named session: %w", err)
	}
	if lookup.HasCanonical {
		return lookup.Canonical.ID, true, nil
	}
	// When materializing, check for a closed bead with this identity and
	// reopen it (preserves bead ID for reference continuity).
	if opts.materialize {
		if err := beforeConfiguredNamedSessionReopen(store, cfg, cityName, spec, opts.beforeReopen); err != nil {
			return "", true, err
		}
		if bead, _, ok := reopenClosedConfiguredNamedSessionBead(
			cityPath, store, cfg, cityName, spec.Identity, spec.SessionName, "stopped", time.Now().UTC(), opts.materializeMetadata, io.Discard,
		); ok {
			return bead.ID, true, nil
		}
	}
	if lookup.HasConflict {
		return "", true, namedSessionConflictError(cfg, identifier, spec, lookup.Conflict)
	}
	if !opts.materialize {
		return "", false, fmt.Errorf("%w: %q", session.ErrSessionNotFound, identifier)
	}
	// The materialize step re-resolves its target in the caller's rig
	// context, where a city seat's bare identity also matches the rig's seat
	// of the same leaf. The rooted form names this seat from any cwd
	// (ga-elylrw).
	id, err := ensureSessionIDForTemplateWithOptions(cityPath, cfg, store, session.RootedNamedSessionIdentity(spec.Identity), opts.stderr, ensureSessionForTemplateOptions{
		materializeMetadata: opts.materializeMetadata,
	})
	return id, true, err
}

// namedSessionConflictError explains a named-session conflict well enough to
// act on. Every by-name verb refuses on a conflict, kill included, and kill
// could not clear one anyway: it stops a runtime, and an asleep bead is still
// live. The verb that frees the name is close, addressed by bead ID. But close
// stops the runtime, ends the bead for good and releases its work, and two of
// the three conflict kinds can be the seat's own live session. So the error
// prints what it takes to tell the kinds apart and recommends close only for
// a squat: a bead that records a template or agent other than this seat's
// (ga-lm5coj).
func namedSessionConflictError(cfg *config.City, identifier string, spec namedSessionSpec, b beads.Bead) error {
	d := session.DescribeNamedSessionConflict(b, spec)
	squat := d.Squat && !namedSessionConflictMayBeSelf(cfg, spec, d)
	head := fmt.Sprintf("%q conflicts with configured named session %q via live bead %s (state=%q template=%q pool_managed=%q)",
		identifier, spec.Identity, b.ID, d.State, d.Template, d.PoolManaged)
	var advice string
	switch {
	case d.Kind == session.NamedSessionConflictAdoptablePool:
		advice = fmt.Sprintf("it is a pool-managed session of this seat's template that the reconciler adopts as %s; do not close it: retry after the next reconcile, or check 'gc session show %s'",
			spec.Identity, b.ID)
	case squat:
		advice = fmt.Sprintf("it holds this seat's name for a different template (a name squat); if it is stale, close it with 'gc session close %s' to free the name for %s",
			b.ID, spec.Identity)
	default:
		// Still name the remedy: a genuine squat that records no template
		// would otherwise leave every by-name verb refusing with no way out.
		advice = fmt.Sprintf("it may be this seat's own running session (it records no template, or this seat's under another spelling); check 'gc session show %s' first, and only if it is NOT this seat's session, 'gc session close %s' frees the name for %s",
			b.ID, b.ID, spec.Identity)
	}
	return fmt.Errorf("%w: %s; %s", errNamedSessionConflict, head, advice)
}

// namedSessionConflictMayBeSelf reports config-aware evidence that a bead the
// session package called a squat is the seat's own session under an older
// spelling: its template or agent_name is the seat's identity, or resolves
// (findAgentByTemplate's legacy and binding forms) to the seat's backing
// template (#127 review round 2).
func namedSessionConflictMayBeSelf(cfg *config.City, spec namedSessionSpec, d session.NamedSessionConflictDetail) bool {
	backing := session.NamedSessionBackingTemplate(spec)
	for _, name := range []string{d.Template, d.AgentName} {
		if name == "" {
			continue
		}
		if name == spec.Identity || (backing != "" && agentTemplateIdentitiesEquivalent(cfg, name, backing)) {
			return true
		}
	}
	return false
}

func resolveSessionIDWithConfig(cityPath string, cfg *config.City, store beads.Store, identifier string) (string, error) {
	return resolveSessionIDWithOptions(cityPath, cfg, store, identifier, namedSessionResolveOptions{})
}

func resolveSessionIDAllowClosedWithConfig(cityPath string, cfg *config.City, store beads.Store, identifier string) (string, error) {
	return resolveSessionIDWithOptions(cityPath, cfg, store, identifier, namedSessionResolveOptions{allowClosed: true})
}

// resolveSessionIDMaterializingNamed resolves identifier, materializing a
// configured named session that has no row yet. stderr receives the
// materializer's report of a start it left to the reconciler; nil discards it.
func resolveSessionIDMaterializingNamed(cityPath string, cfg *config.City, store beads.Store, identifier string, stderr io.Writer) (string, error) {
	return resolveSessionIDWithOptions(cityPath, cfg, store, identifier, namedSessionResolveOptions{materialize: true, stderr: stderr})
}

// resolveSessionIDMaterializingNamedBeforeReopen is
// resolveSessionIDMaterializingNamed calling beforeReopen with a closed
// configured named row's id before it reopens it; an error from beforeReopen
// leaves the row closed and is returned.
func resolveSessionIDMaterializingNamedBeforeReopen(cityPath string, cfg *config.City, store beads.Store, identifier string, beforeReopen func(id string) error) (string, error) {
	return resolveSessionIDWithOptions(cityPath, cfg, store, identifier, namedSessionResolveOptions{materialize: true, beforeReopen: beforeReopen})
}

func resolveSessionIDMaterializingNamedWithMetadata(cityPath string, cfg *config.City, store beads.Store, identifier string, metadata map[string]string) (string, error) {
	return resolveSessionIDWithOptions(cityPath, cfg, store, identifier, namedSessionResolveOptions{
		materialize:         true,
		materializeMetadata: metadata,
	})
}

// isTemplateTarget reports whether identifier is a "template:<name>" target,
// which names a template to start fresh rather than a session to resolve.
func isTemplateTarget(identifier string) bool {
	identifier = strings.TrimSpace(identifier)
	if !strings.HasPrefix(identifier, templateTargetPrefix) {
		return false
	}
	return normalizeNamedSessionTarget(strings.TrimSpace(strings.TrimPrefix(identifier, templateTargetPrefix))) != ""
}

func resolveSessionIDWithOptions(
	cityPath string,
	cfg *config.City,
	store beads.Store,
	identifier string,
	opts namedSessionResolveOptions,
) (string, error) {
	if store == nil {
		return "", fmt.Errorf("session store unavailable")
	}
	sessions := beads.SessionStore{Store: store}
	if isTemplateTarget(identifier) {
		return "", fmt.Errorf("%w: %q", session.ErrSessionNotFound, identifier)
	}
	if !opts.skipExactID {
		if id, err := session.ResolveSessionIDByExactID(sessions, identifier); err == nil {
			return id, nil
		} else if !errors.Is(err, session.ErrSessionNotFound) {
			return "", err
		}
	}
	if id, matched, err := resolveConfiguredNamedSessionID(cityPath, cfg, store, identifier, opts); err == nil {
		return id, nil
	} else if matched || !errors.Is(err, session.ErrSessionNotFound) {
		return "", fmt.Errorf("resolving configured named session %q: %w", identifier, err)
	}
	if id, err := session.ResolveSessionID(sessions, identifier); err == nil {
		if cfg != nil {
			if info, getErr := sessionFrontDoor(store).Get(id); getErr == nil {
				if isNamedSessionInfo(info) {
					identity := namedSessionIdentityInfo(info)
					if identity != "" && config.FindNamedSession(cfg, identity) == nil {
						return "", fmt.Errorf("%w: %q", session.ErrSessionNotFound, identifier)
					}
				}
			}
		}
		return id, nil
	} else if !errors.Is(err, session.ErrSessionNotFound) {
		return "", err
	}
	if id, err := resolveOpenQualifiedAliasBasename(store, identifier, !opts.observeOnly); err == nil {
		return id, nil
	} else if !errors.Is(err, session.ErrSessionNotFound) {
		return "", err
	}
	if opts.allowClosed {
		if cfg != nil {
			cityName := config.EffectiveCityName(cfg, filepath.Base(cityPath))
			if _, ok, err := findNamedSessionSpecForTarget(cfg, cityName, identifier); err != nil {
				return "", err
			} else if ok {
				return "", fmt.Errorf("%w: %q", session.ErrSessionNotFound, identifier)
			}
		}
		if id, err := session.ResolveSessionIDAllowClosed(sessions, identifier); err == nil {
			return id, nil
		} else if !errors.Is(err, session.ErrSessionNotFound) {
			return "", err
		}
	}
	if identity := namedSessionIdentityForConfigName(cityPath, cfg, identifier); identity != "" {
		// Sessions are addressed by named-session identity, never by agent
		// config name (#666 keeps template names unresolved on this surface).
		// Say which name is wanted instead of a bare not-found (ga-lm5coj).
		return "", fmt.Errorf("%w: %q is an agent config name; its configured named session is %q", session.ErrSessionNotFound, identifier, identity)
	}
	return "", fmt.Errorf("%w: %q", session.ErrSessionNotFound, identifier)
}

// namedSessionIdentityForConfigName returns the identity of the one configured
// named session backed by the agent config name target (e.g.
// "qcore/cherub-law.archer" -> "qcore/archer"), or "" when none or several
// are, or when target is itself a configured named-session identity (then it
// is the right name, merely not materialized, and pointing elsewhere is wrong).
func namedSessionIdentityForConfigName(cityPath string, cfg *config.City, target string) string {
	if cfg == nil {
		return ""
	}
	if _, ok, err := findNamedSessionSpecForTarget(cfg, config.EffectiveCityName(cfg, filepath.Base(cityPath)), target); ok || err != nil {
		return ""
	}
	target = normalizeNamedSessionTarget(target)
	identity := ""
	for i := range cfg.NamedSessions {
		ns := &cfg.NamedSessions[i]
		if ns.TemplateQualifiedName() != target || ns.QualifiedName() == target {
			continue
		}
		if identity != "" && identity != ns.QualifiedName() {
			return ""
		}
		identity = ns.QualifiedName()
	}
	return identity
}

// resolveOpenQualifiedAliasBasename resolves identifier as the basename of an
// open session's qualified alias. With heal, a scanned row with an empty type
// has its type repaired; an observe-only caller passes false.
func resolveOpenQualifiedAliasBasename(store beads.Store, identifier string, heal bool) (string, error) {
	identifier = strings.TrimSpace(identifier)
	if store == nil || identifier == "" || strings.Contains(identifier, "/") {
		return "", fmt.Errorf("%w: %q", session.ErrSessionNotFound, identifier)
	}
	sessFront := sessionFrontDoor(store)
	all, err := sessFront.ListAll(session.ListAllOptions{})
	if err != nil {
		return "", fmt.Errorf("listing sessions: %w", err)
	}
	matches := make([]session.Info, 0, 1)
	for _, info := range all {
		// ListAll already filters via IsSessionBeadOrRepairable and excludes
		// closed beads; the info.Closed guard is kept defensively.
		if info.Closed {
			continue
		}
		if heal && info.Type == "" {
			sessFront.RepairTypeBestEffort(info.ID)
		}
		alias := strings.TrimSpace(info.Alias)
		if alias == "" || !strings.Contains(alias, "/") || session.TargetBasename(alias) != identifier {
			continue
		}
		matches = append(matches, info)
	}
	switch len(matches) {
	case 0:
		return "", fmt.Errorf("%w: %q", session.ErrSessionNotFound, identifier)
	case 1:
		return matches[0].ID, nil
	default:
		labels := make([]string, 0, len(matches))
		for _, match := range matches {
			labels = append(labels, fmt.Sprintf("%s (%s)", match.ID, strings.TrimSpace(match.Alias)))
		}
		return "", fmt.Errorf("%w: %q matches %d sessions: %s", session.ErrAmbiguous, identifier, len(matches), strings.Join(labels, ", "))
	}
}
