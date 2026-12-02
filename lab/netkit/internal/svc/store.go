package svc

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"sync"

	"github.com/sramireddy2/NetTwin/lab/netkit/internal/dnsmsg"
)

// maxAddrs bounds one name's record set, so every answer fits a 512-byte UDP response.
const maxAddrs = 8

// Store is a zone whose records can change while the responder runs. It remembers the
// records it was started with, so it can say which names differ now and put them back.
type Store struct {
	mu   sync.RWMutex
	base Zone
	cur  Zone
}

// NewStore starts from a copy of base.
func NewStore(base Zone) *Store {
	return &Store{base: cloneZone(base), cur: cloneZone(base)}
}

func cloneZone(z Zone) Zone {
	out := make(Zone, len(z))
	for name, addrs := range z {
		out[name] = slices.Clone(addrs)
	}
	return out
}

// Answer replies from the records as they are at this moment.
func (s *Store) Answer(query []byte) []byte {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cur.Answer(query)
}

// Set replaces the addresses of name, creating the name if it does not exist.
func (s *Store) Set(name string, addrs []netip.Addr) error {
	key, err := recordName(name)
	if err != nil {
		return err
	}
	if len(addrs) == 0 || len(addrs) > maxAddrs {
		return fmt.Errorf("a name takes between 1 and %d addresses", maxAddrs)
	}
	seen := map[netip.Addr]bool{}
	for _, a := range addrs {
		if !a.Is4() {
			return fmt.Errorf("%s is not an IPv4 address", a)
		}
		if seen[a] {
			return fmt.Errorf("%s is given twice", a)
		}
		seen[a] = true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cur[key] = slices.Clone(addrs)
	return nil
}

// Delete removes name, so the responder answers NXDOMAIN for it. Deleting a name that is
// not there is not an error.
func (s *Store) Delete(name string) error {
	key, err := recordName(name)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.cur, key)
	return nil
}

// Reset puts name back to what the store was started with: its original addresses, or no
// record at all if it was added later.
func (s *Store) Reset(name string) error {
	key, err := recordName(name)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if addrs, ok := s.base[key]; ok {
		s.cur[key] = slices.Clone(addrs)
	} else {
		delete(s.cur, key)
	}
	return nil
}

// ResetAll puts every name back to what the store was started with.
func (s *Store) ResetAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cur = cloneZone(s.base)
}

// Records lists every name with its addresses, sorted.
func (s *Store) Records() map[string][]string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string][]string, len(s.cur))
	for name, addrs := range s.cur {
		out[name] = addrStrings(addrs)
	}
	return out
}

// Changed lists the names whose addresses differ from what the store was started with.
// A name that was deleted maps to an empty list. The order of addresses is not a
// difference: the responder returns the whole set either way.
func (s *Store) Changed() map[string][]string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := map[string][]string{}
	for name, addrs := range s.cur {
		now := addrStrings(addrs)
		if was, ok := s.base[name]; !ok || !slices.Equal(now, addrStrings(was)) {
			out[name] = now
		}
	}
	for name := range s.base {
		if _, ok := s.cur[name]; !ok {
			out[name] = []string{}
		}
	}
	return out
}

func addrStrings(addrs []netip.Addr) []string {
	out := make([]string, len(addrs))
	for i, a := range addrs {
		out[i] = a.String()
	}
	slices.Sort(out)
	return out
}

// recordName normalises name and rejects one that could not be put in a DNS message.
func recordName(name string) (string, error) {
	key := dnsmsg.Normalise(name)
	if key == "" {
		return "", errors.New("empty name")
	}
	for _, c := range key {
		letter := c >= 'a' && c <= 'z' || c >= '0' && c <= '9'
		if !letter && c != '-' && c != '_' && c != '.' {
			return "", fmt.Errorf("%q is not a host name", name)
		}
	}
	// The codec knows the length limits of a name and its labels.
	if _, err := dnsmsg.BuildQuery(0, key, dnsmsg.TypeA); err != nil {
		return "", fmt.Errorf("%q is not a valid DNS name", name)
	}
	return key, nil
}
