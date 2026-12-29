package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gastownhall/gascity/internal/doltauth"
	"github.com/gastownhall/gascity/internal/liveness"
)

// This file binds the non-versioned session-liveness store (internal/liveness)
// to a bead-store scope. See internal/liveness/keys.go for why the fields moved.
//
// Resolution rule: the liveness table lives on the SAME managed Dolt database
// that holds the scope's `issues` table: canonicalScopeDoltTarget names the
// endpoint (as the native-store preflight does), doltauth.ResolveScopedFromEnv
// supplies its credentials (as the bd env projection does), and
// managedDoltOpenDatabaseAuthed dials. It therefore works identically whether the scope's
// beads.Store resolved to NativeDoltStore or fell back to the exec/bd BdStore —
// the fallback has no in-process SQL handle to borrow, which is why this opens
// its own.
//
// Every failure mode degrades to "no liveness store", and the splitter then
// passes writes through to versioned metadata exactly as before. A scope with no
// Dolt at all (file / doltlite provider, and every unit test working in a temp
// dir) resolves non-authoritative and gets a nil binding.

// livenessOpenRetryInterval bounds how often a REACHABILITY failure is retried.
// Without it a scope whose Dolt server is briefly down would re-dial on every
// single store operation.
const livenessOpenRetryInterval = 30 * time.Second

// livenessNoEndpointRetryInterval bounds how often a scope with NO Dolt endpoint
// re-resolves. Such a scope — a file/doltlite provider, an unconfigured scope, a
// test temp dir — cannot acquire one without a config change, so retrying it on
// the reachability cadence is pure waste: it re-reads the scope's config files
// every 30 seconds, forever, for every scope the process ever touched. A long
// interval still lets a genuine config change be picked up eventually without
// making a no-Dolt city pay for the check.
const livenessNoEndpointRetryInterval = 10 * time.Minute

// livenessOpenTimeout bounds the dial + schema-seed round trip.
const livenessOpenTimeout = 10 * time.Second

// livenessOpTimeout bounds one liveness read or write. Liveness is telemetry:
// it must never be the thing that wedges a lifecycle transition.
const livenessOpTimeout = 5 * time.Second

// livenessBinding is a lazily-opened, memoized liveness store for one bead-store
// scope. A nil *livenessBinding is a valid value meaning "liveness disabled";
// every method tolerates it.
type livenessBinding struct {
	cityPath  string
	scopeRoot string
	mode      liveness.Mode

	mu          sync.Mutex
	store       liveness.Store
	lastAttempt time.Time
	retryAfter  time.Duration
	dialing     bool
	warned      bool
	// noEndpoint is true when the last COMPLETED dial found no liveness
	// endpoint for this scope (errNoLivenessEndpoint). It is the one state in
	// which a read without a pool is exact: the scope's committed metadata is
	// the only copy. Every other pool-less read serves committed metadata that
	// can lack the moved keys, and is degraded: the first dial still out (no
	// result yet), a dial that could not reach or seed the endpoint, a retired
	// pool, and a retry in progress after either.
	noEndpoint bool
	// clockOffset is the last known (server - local) skew, retained across a
	// retired pool. Fallback stamps are minted exactly when the store is
	// UNAVAILABLE, so falling back to the raw local clock at that moment would
	// mint the fence in the wrong timebase and it would fence nothing (or
	// everything). The last measured offset is a far better estimate than zero.
	clockOffset     time.Duration
	haveClockOffset bool
}

// livenessBindings memoizes one binding per scope root so a process opens at
// most one liveness connection pool per scope no matter how many bead stores it
// builds over that scope.
var (
	livenessBindingsMu sync.Mutex
	livenessBindings   = map[string]*livenessBinding{}
)

// sessionLivenessFor returns the memoized liveness binding for a scope. It never
// dials here: the first store operation triggers the open.
func sessionLivenessFor(cityPath, scopeRoot string) *livenessBinding {
	scopeRoot = strings.TrimSpace(scopeRoot)
	if scopeRoot == "" {
		return nil
	}
	key := filepath.Clean(scopeRoot)
	livenessBindingsMu.Lock()
	defer livenessBindingsMu.Unlock()
	if b, ok := livenessBindings[key]; ok {
		return b
	}
	b := &livenessBinding{
		cityPath:  strings.TrimSpace(cityPath),
		scopeRoot: key,
		mode:      liveness.ModeFromEnv(),
	}
	livenessBindings[key] = b
	return b
}

// Mode reports the write discipline this binding applies. A nil binding reports
// ModeMetadata: with no liveness store there is nowhere to split TO, so the only
// correct behavior is the legacy pass-through.
func (b *livenessBinding) Mode() liveness.Mode {
	if b == nil {
		return liveness.ModeMetadata
	}
	return b.mode
}

// Store returns the live liveness store, opening it on first use and backing off
// after a failure (livenessOpenRetryInterval when the endpoint exists but could
// not be reached, livenessNoEndpointRetryInterval when there is no endpoint at
// all). It returns nil whenever liveness is unavailable — callers treat nil as
// "pass everything through to versioned metadata".
//
// Only the FIRST dial is synchronous, and the binding's lock is never held
// across it. Every retry after a failure runs in the background and Store()
// returns nil immediately: a dead Dolt server must degrade liveness to the
// legacy write path, never add a multi-second stall to each of the controller's
// bead operations. Because a store operation cannot wait for a retry, the write
// it was routing goes to versioned metadata — a commit, which is exactly the
// right trade while the endpoint is down.
func (b *livenessBinding) Store() liveness.Store {
	store, _ := b.acquireForRead()
	return store
}

// acquireForRead is Store for a reader: it also reports whether a read made
// without the returned handle is degraded, and it takes both answers from ONE
// critical section (fork PR #59 review, round 2). The flag describes the handle
// this call returned, not the binding a moment later. When the acquisition
// launches a background retry, that retry can install a pool before the caller
// looks again, and the caller's read has still served committed metadata; a
// separate status check would then call it healthy. A first dial performed by
// this call reports its own result.
//
// A nil binding, or a scope whose last completed dial found no endpoint, is
// not degraded. Everything else without a pool is, including a read that
// arrives while the first dial is still out: the endpoint's existence is not
// known yet, and the read falls back to committed metadata either way.
func (b *livenessBinding) acquireForRead() (liveness.Store, bool) {
	if b == nil {
		return nil, false
	}
	b.mu.Lock()
	if b.store != nil {
		store := b.store
		b.mu.Unlock()
		return store, false
	}
	degraded := !b.noEndpoint
	if b.dialing || (!b.lastAttempt.IsZero() && time.Since(b.lastAttempt) < b.retryAfter) {
		b.mu.Unlock()
		return nil, degraded
	}
	first := b.lastAttempt.IsZero()
	b.dialing = true
	b.lastAttempt = time.Now()
	b.mu.Unlock()

	if !first {
		startLivenessRetry(func() { b.dial() })
		return nil, degraded
	}
	return b.dial()
}

// startLivenessRetry launches a background re-dial. A package var so a test can
// run the retry inline and pin the interleaving in which a retry installs the
// pool before the caller that launched it has finished reading the binding.
var startLivenessRetry = func(dial func()) { go dial() }

// openScopeLivenessStoreFn is the dialer dial() calls. A package var so a test
// can drive the REAL dial-and-install path — the one that has to capture the
// clock offset — without standing up a whole authoritative scope config just to
// reach it.
var openScopeLivenessStoreFn = openScopeLivenessStore

// dial performs one open attempt and installs the result. It runs with the lock
// released; b.dialing keeps a second attempt from starting alongside it. It
// returns the installed store, or nil and whether a read without it is
// degraded, decided under the same lock that records the outcome.
func (b *livenessBinding) dial() (liveness.Store, bool) {
	store, err := openScopeLivenessStoreFn(b.cityPath, b.scopeRoot)
	b.mu.Lock()
	defer b.mu.Unlock()
	b.dialing = false
	if err != nil {
		// A scope with no endpoint cannot acquire one without a config change, so
		// it backs off far harder than a server that is merely unreachable.
		b.noEndpoint = errors.Is(err, errNoLivenessEndpoint)
		b.retryAfter = livenessOpenRetryInterval
		if b.noEndpoint {
			b.retryAfter = livenessNoEndpointRetryInterval
		}
		// A scope with no Dolt endpoint at all — a file/doltlite provider, or any
		// test working in a temp dir — is the expected steady state, not a
		// degradation: log nothing. Only a scope that HAS an endpoint and could
		// not be reached or seeded is worth an operator's attention, and then
		// only once per binding.
		if !b.warned && !errors.Is(err, errNoLivenessEndpoint) {
			b.warned = true
			log.Printf("session liveness: %s unavailable (session telemetry keeps committing to bead metadata): %v", b.scopeRoot, err)
		}
		return nil, !b.noEndpoint
	}
	if b.store != nil {
		// Another dial won the race; drop this handle rather than leaking it.
		// Its offset is not recorded either: the winner already recorded one
		// from the handle that is actually installed, and this one is about to
		// be closed.
		_ = store.Close()
		return b.store, false
	}
	b.store = store
	b.noEndpoint = false
	// Record the skew from the store we are INSTALLING, while it is alive. This
	// is the production path's only chance: after a pool retirement there is no
	// store left to ask, and an unrecorded offset silently sends Now() — and so
	// every fence stamp minted while the endpoint is down — back to the raw local
	// clock, in the wrong timebase for the server-minted written_at it fences.
	b.rememberClockOffset(store)
	b.warned = false
	return b.store, false
}

// Now reports the liveness endpoint's clock — the timebase fallback stamps must
// be minted in, because written_at is minted server-side. With no store open
// there is nothing to calibrate against and the local clock is the best
// available estimate.
func (b *livenessBinding) Now() time.Time {
	if b == nil {
		return time.Now().UTC()
	}
	b.mu.Lock()
	store, offset, have := b.store, b.clockOffset, b.haveClockOffset
	b.mu.Unlock()
	if store != nil {
		return store.Now()
	}
	if have {
		return time.Now().UTC().Add(offset)
	}
	return time.Now().UTC()
}

// rememberClockOffset records the skew a live store reports so Now() keeps
// returning server time after that store is retired. Callers hold b.mu (dial
// does; newLivenessBindingForTest has not published the binding yet).
func (b *livenessBinding) rememberClockOffset(store liveness.Store) {
	if b == nil || store == nil {
		return
	}
	b.clockOffset = store.Now().Sub(time.Now().UTC())
	b.haveClockOffset = true
}

// noteOpError retires the pooled handle when err says the transport is gone.
//
// database/sql reconnects on its own, but only to the SAME address — and the
// failure this exists for is a managed-Dolt hard-kill/rebind, which moves the
// PORT. Without this the pool dials the dead port forever and liveness silently
// reverts to committing for the life of the process (which is also what arms the
// stale-shadow the fence guards against). The bead store solves the identical
// problem with WithNativeReopen; this is the same idea, one layer up: drop the
// handle, let the backoff gate the next attempt, and re-RESOLVE the endpoint
// rather than re-dialing the cached one.
//
// A statement-level error (bad SQL, constraint) is left alone: retiring the pool
// for those would turn one bad query into an endpoint flap.
func (b *livenessBinding) noteOpError(err error) {
	if b == nil || !liveness.IsConnectionError(err) {
		return
	}
	b.mu.Lock()
	store := b.store
	b.store = nil
	// Arm the backoff from NOW so a storm of in-flight operations all failing at
	// once produces one re-dial, not one per operation.
	b.lastAttempt = time.Now()
	b.retryAfter = livenessOpenRetryInterval
	b.warned = false
	// A pool existed, so the scope has an endpoint: reads are degraded until a
	// dial installs a new pool.
	b.noEndpoint = false
	b.mu.Unlock()
	if store != nil {
		_ = store.Close()
	}
}

// closeSessionLivenessPools closes every scope's liveness pool and clears its
// back-off, so the next use of a scope dials its server again, in the
// foreground. It is doltpool.Shutdown for these private pools, with the same
// condition (nothing in this process still uses one): the maintenance window
// calls both before it judges or stops a Dolt server. A pool kept across the
// server's restart would fail its next read, and for the back-off after it
// every read would come back without its liveness values, marked degraded: a
// split would copy such rows, and a city restore would fail its proof on the
// marker.
func closeSessionLivenessPools() {
	livenessBindingsMu.Lock()
	defer livenessBindingsMu.Unlock()
	for _, b := range livenessBindings {
		b.mu.Lock()
		store := b.store
		b.store = nil
		b.lastAttempt = time.Time{}
		b.retryAfter = 0
		if store != nil {
			b.noEndpoint = false // it had one
		}
		b.mu.Unlock()
		if store != nil {
			_ = store.Close()
		}
	}
}

// newLivenessBindingForTest builds an unregistered binding over a supplied store.
func newLivenessBindingForTest(store liveness.Store, mode liveness.Mode) *livenessBinding {
	b := &livenessBinding{mode: mode}
	b.store = store
	b.rememberClockOffset(store)
	return b
}

// errNoLivenessEndpoint marks the benign "this scope has no Dolt at all" case:
// a file or doltlite provider, an unconfigured scope, or any test working in a
// temp dir. It is the expected steady state for those scopes, so it degrades
// silently rather than warning.
var errNoLivenessEndpoint = errors.New("scope has no Dolt endpoint to bind")

// openScopeLivenessStore dials the scope's managed Dolt database and seeds the
// liveness schema.
func openScopeLivenessStore(cityPath, scopeRoot string) (liveness.Store, error) {
	if strings.TrimSpace(cityPath) == "" {
		return nil, fmt.Errorf("%w: no city path for scope %s", errNoLivenessEndpoint, scopeRoot)
	}
	target, ok, err := canonicalScopeDoltTarget(cityPath, scopeRoot)
	if err != nil {
		return nil, fmt.Errorf("resolving Dolt target: %w", err)
	}
	if !ok {
		return nil, fmt.Errorf("%w: scope config is not authoritative", errNoLivenessEndpoint)
	}
	if strings.TrimSpace(target.Port) == "" || strings.TrimSpace(target.Database) == "" {
		return nil, fmt.Errorf("%w: incomplete target (port=%q database=%q)", errNoLivenessEndpoint, target.Port, target.Database)
	}
	// Resolve credentials the way the bd projection does for this scope
	// (dolt_auth.go), not just the managed-local ambient password. A scope whose
	// endpoint is an authed external server (the qcore scope's westeros hub)
	// refuses the bare target user with Error 1045, and the dial then silently
	// degrades to committing telemetry — the churn this store exists to remove,
	// continued on the one server shared with another town (ga-ca29dh).
	// AuthScopeRoot picks which scope's .beads/.env and credentials files own
	// this endpoint, and the env projection names the endpoint explicitly so
	// every piece of the connection comes from ONE resolution (the
	// endpoint-assembled-from-two-scopes incident class).
	//
	// The SCOPED variant matters: plain Resolve falls back to ambient
	// BEADS_DOLT_PASSWORD whenever GC_DOLT_HOST/PORT are unset, which would
	// present an external rig's password to the managed LOCAL server and
	// degrade every local scope's dial — the exact contamination
	// ResolveScopedFromEnv exists to prevent. The local managed server's own
	// password still arrives via managedDoltOpenDatabaseAuthed's endpoint-bound
	// empty-password fallback. The ambient BEADS_CREDENTIALS_FILE fallback is
	// read through the same native-open guard dolt_auth.go uses, so a concurrent
	// scope's native open cannot lend this dial its transient credentials file.
	authRoot := doltauth.AuthScopeRoot(cityPath, scopeRoot, target)
	auth := doltauth.ResolveScopedFromEnv(authRoot, target.User, map[string]string{
		"GC_DOLT_HOST": managedDoltConnectHost(target.Host),
		"GC_DOLT_PORT": strings.TrimSpace(target.Port),
	}, ambientNativeDoltOpenEnv)
	db, err := managedDoltOpenDatabaseAuthed(target.Host, target.Port, auth.User, auth.Password, target.Database)
	if err != nil {
		return nil, fmt.Errorf("opening %s: %w", target.Database, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), livenessOpenTimeout)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("pinging %s: %w", target.Database, err)
	}
	if err := liveness.EnsureSchema(ctx, db); err != nil {
		_ = db.Close()
		return nil, err
	}
	store := liveness.NewSQLStore(db)
	// Calibrate against the server clock so fallback stamps and the server-minted
	// written_at they fence share a timebase. Best-effort: an uncalibrated store
	// falls back to the local clock, which is exact for a same-host managed Dolt.
	if err := store.Calibrate(ctx); err != nil {
		log.Printf("session liveness: %s: server clock uncalibrated, fallback stamps use the local clock: %v", scopeRoot, err)
	}
	return store, nil
}

// livenessOpContext bounds one liveness read or write.
func livenessOpContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), livenessOpTimeout)
}
