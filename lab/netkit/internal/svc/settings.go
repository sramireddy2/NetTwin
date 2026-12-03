package svc

import "sync"

// settings is a keyed set of values that can change while the server runs. Like the DNS
// Store, it remembers what it was started with, so it can say which keys differ now and
// put them back. Values are treated as immutable: set stores what it is given and get
// hands the same value out.
type settings[V any] struct {
	mu   sync.RWMutex
	base map[string]V
	cur  map[string]V
	same func(a, b V) bool
}

func newSettings[V any](base map[string]V, same func(a, b V) bool) *settings[V] {
	s := &settings[V]{base: map[string]V{}, cur: map[string]V{}, same: same}
	for key, value := range base {
		s.base[key], s.cur[key] = value, value
	}
	return s
}

func (s *settings[V]) all() map[string]V {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]V, len(s.cur))
	for key, value := range s.cur {
		out[key] = value
	}
	return out
}

func (s *settings[V]) get(key string) (V, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	value, ok := s.cur[key]
	return value, ok
}

func (s *settings[V]) set(key string, value V) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cur[key] = value
}

// del removes key. Removing a key that is not there is not an error.
func (s *settings[V]) del(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.cur, key)
}

// reset puts key back to what the set was started with: its original value, or nothing
// at all if it was added later.
func (s *settings[V]) reset(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if value, ok := s.base[key]; ok {
		s.cur[key] = value
	} else {
		delete(s.cur, key)
	}
}

func (s *settings[V]) resetAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cur = make(map[string]V, len(s.base))
	for key, value := range s.base {
		s.cur[key] = value
	}
}

// changed lists the keys whose value differs from the start. A key that was removed maps
// to nil.
func (s *settings[V]) changed() map[string]*V {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := map[string]*V{}
	for key, value := range s.cur {
		if was, ok := s.base[key]; !ok || !s.same(value, was) {
			now := value
			out[key] = &now
		}
	}
	for key := range s.base {
		if _, ok := s.cur[key]; !ok {
			out[key] = nil
		}
	}
	return out
}
