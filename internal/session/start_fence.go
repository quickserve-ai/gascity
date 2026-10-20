package session

import (
	"reflect"
	"sync"

	"github.com/gastownhall/gascity/internal/runtime"
)

// StartFence is bracketed around every runtime start a Manager makes:
// BeginStart immediately before the provider call and EndStart after it
// returns (deferred, so a panic, an early error return or a canceled context
// cannot leave a start counted as in flight).
//
// The controller uses it to keep its background worktree reaper from removing
// a tree a session started in while the reaper was deciding (ga-yuiof4 item 3):
// it installs one fence per runtime provider with RegisterStartFence, and every
// Manager built on that provider — the controller's reconciler, its control
// dispatcher, and the in-process API server's session wakes alike — brackets
// its starts with it, with no per-call-site wiring.
type StartFence interface {
	BeginStart()
	EndStart()
}

// startFenceRegistry maps a runtime provider (by identity) to the fences
// registered for it. A provider is keyed only when its value is comparable;
// production providers are pointers.
var startFenceRegistry = struct {
	mu         sync.RWMutex
	byProvider map[any][]*registeredStartFence
}{byProvider: map[any][]*registeredStartFence{}}

type registeredStartFence struct{ fence StartFence }

// startFenceKey returns sp as a registry key, or false when sp cannot be one.
// The check is on the value, not the type: a provider struct whose fields are
// interfaces has a comparable type, yet hashing it panics when one of those
// fields holds an uncomparable value (a profile wrapper around a fake with a
// func field, say). reflect.Value.Comparable looks through interface and
// struct fields to the values they hold.
func startFenceKey(sp runtime.Provider) (any, bool) {
	if sp == nil {
		return nil, false
	}
	// The value, not its type: a struct wrapper whose interface field holds an
	// unhashable provider has a comparable type and still panics as a map key.
	if !reflect.ValueOf(sp).Comparable() {
		return nil, false
	}
	return sp, true
}

// RegisterStartFence brackets every runtime start any Manager makes through
// sp with fence, until the returned unregister func is called. Several fences
// may be registered for one provider; each is bracketed. It reports false
// (and registers nothing) when sp cannot be keyed by identity.
func RegisterStartFence(sp runtime.Provider, fence StartFence) (unregister func(), ok bool) {
	key, ok := startFenceKey(sp)
	if !ok || fence == nil {
		return func() {}, false
	}
	entry := &registeredStartFence{fence: fence}
	startFenceRegistry.mu.Lock()
	startFenceRegistry.byProvider[key] = append(startFenceRegistry.byProvider[key], entry)
	startFenceRegistry.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			startFenceRegistry.mu.Lock()
			defer startFenceRegistry.mu.Unlock()
			entries := startFenceRegistry.byProvider[key]
			for i, e := range entries {
				if e == entry {
					entries = append(entries[:i:i], entries[i+1:]...)
					break
				}
			}
			if len(entries) == 0 {
				delete(startFenceRegistry.byProvider, key)
			} else {
				startFenceRegistry.byProvider[key] = entries
			}
		})
	}, true
}

// WithStartFence installs fence on this Manager directly, in addition to any
// fence registered for its provider.
func WithStartFence(fence StartFence) ManagerOption {
	return func(m *Manager) {
		m.startFence = fence
	}
}

// BracketProviderStart begins every fence registered for sp and returns the
// func that ends them. It is for runtime-creating provider calls made outside
// a Manager; callers defer the returned func.
func BracketProviderStart(sp runtime.Provider) func() {
	return bracketStart(nil, sp)
}

// bracketStart begins every fence that applies to a start through sp (direct,
// then each RegisterStartFence fence for sp) and returns the func that ends
// them. Each place a Manager asks its provider to start a runtime opens it
// right before the call, deferred in a closure around the call alone (chat.go,
// manager.go): the provider Start stays lexically in the function upstream's
// runtime-lease lint (runtimelease) allowlists with the lease it runs under.
func bracketStart(direct StartFence, sp runtime.Provider) func() {
	var fences []StartFence
	if direct != nil {
		fences = append(fences, direct)
	}
	if key, ok := startFenceKey(sp); ok {
		startFenceRegistry.mu.RLock()
		for _, e := range startFenceRegistry.byProvider[key] {
			fences = append(fences, e.fence)
		}
		startFenceRegistry.mu.RUnlock()
	}
	for _, f := range fences {
		f.BeginStart()
	}
	return func() {
		for _, f := range fences {
			f.EndStart()
		}
	}
}
