package registryoverrides

import (
	"sync/atomic"
)

// Store holds an immutable snapshot of OpenShift image registry overrides.
// It publishes snapshots atomically so readers are lock-free and never block
// behind in-flight registry I/O. Lookup holds its own mutex across ~15s of
// mirror verification, so Set must not use that same lock.
type Store struct {
	overrides atomic.Pointer[map[string][]string]
}

// Set publishes a defensive copy of the overrides map. It deep-copies the
// map and every mirror slice, then publishes with a single Store.
func (s *Store) Set(overrides map[string][]string) {
	snapshot := Copy(overrides)
	s.overrides.Store(&snapshot)
}

// Get returns a defensive copy of the current snapshot.
func (s *Store) Get() map[string][]string {
	return Copy(s.Load())
}

// Load returns the immutable snapshot without copying. Callers must not
// modify the returned map or slices.
func (s *Store) Load() map[string][]string {
	if snapshot := s.overrides.Load(); snapshot != nil {
		return *snapshot
	}
	return nil
}

// Copy deep-copies the map and its mirror slices, preserving nil values.
func Copy(overrides map[string][]string) map[string][]string {
	if overrides == nil {
		return nil
	}

	copyOfOverrides := make(map[string][]string, len(overrides))
	for source, mirrors := range overrides {
		if mirrors == nil {
			copyOfOverrides[source] = nil
			continue
		}
		copyOfOverrides[source] = make([]string, len(mirrors))
		copy(copyOfOverrides[source], mirrors)
	}

	return copyOfOverrides
}

// CopyOpenShiftImageRegistryOverrides is an alias for Copy for backward
// compatibility with callers that previously imported it from releaseinfo.
func CopyOpenShiftImageRegistryOverrides(overrides map[string][]string) map[string][]string {
	return Copy(overrides)
}
