package fault

import (
	"fmt"
	"sort"
	"sync"
)

// Registry maps fault type names to Fault implementations.
type Registry struct {
	mu     sync.RWMutex
	faults map[string]Fault
}

// NewRegistry creates an empty fault Registry.
func NewRegistry() *Registry {
	return &Registry{faults: make(map[string]Fault)}
}

// Register adds a Fault to the registry, panicking on duplicate type registration.
func (r *Registry) Register(f Fault) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, dup := r.faults[f.Type()]; dup {
		panic(fmt.Sprintf("duplicate fault registration %q", f.Type()))
	}
	r.faults[f.Type()] = f
}

// Get retrieves the Fault registered for typeName.
func (r *Registry) Get(typeName string) (Fault, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	f, ok := r.faults[typeName]
	return f, ok
}

// KnownTypes returns the set of registered fault type names.
func (r *Registry) KnownTypes() map[string]struct{} {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make(map[string]struct{}, len(r.faults))
	for k := range r.faults {
		out[k] = struct{}{}
	}
	return out
}

// ScopeOf returns the declared fault scope ("infra" or "app_hook"), defaulting to ScopeInfra.
func (r *Registry) ScopeOf(typeName string) string {
	f, ok := r.Get(typeName)
	if !ok {
		return ScopeInfra
	}
	if sf, ok := f.(ScopedFault); ok {
		return sf.Scope()
	}
	return ScopeInfra
}

// Names returns sorted registered fault type names.
func (r *Registry) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.faults))
	for k := range r.faults {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
