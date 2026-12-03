package svc

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sramireddy2/NetTwin/lab/netkit/internal/dhcpmsg"
)

const (
	defaultLease = 3600
	minLease     = 60
	maxLease     = 7 * 24 * 3600
	// maxPoolSize bounds the lease table and the search for a free address.
	maxPoolSize = 1024
	maxPoolDNS  = 3
	// offerHold is how long an offered address is kept for the client it was offered to.
	offerHold = 30 * time.Second

	dhcpServerPort = 67
	dhcpClientPort = 68
)

// PoolSpec is an address pool as it is written: on the command line, in a control
// request and in the server's state.
type PoolSpec struct {
	Range  string   `json:"range"` // first-last, both inside the subnet
	Router string   `json:"router"`
	DNS    []string `json:"dns"`
	LeaseS uint32   `json:"lease_s"`
}

// Pool is what the server hands to the clients of one subnet.
type Pool struct {
	Subnet       netip.Prefix
	First, Last  netip.Addr
	Router       netip.Addr
	DNS          []netip.Addr
	LeaseSeconds uint32
}

func u32(a netip.Addr) uint32 {
	v := a.As4()
	return binary.BigEndian.Uint32(v[:])
}

func fromU32(v uint32) netip.Addr {
	return netip.AddrFrom4([4]byte(binary.BigEndian.AppendUint32(nil, v)))
}

// subnetKey is the canonical spelling of an IPv4 network, the key a pool is known by.
func subnetKey(subnet string) (netip.Prefix, error) {
	prefix, err := netip.ParsePrefix(subnet)
	if err != nil || !prefix.Addr().Is4() {
		return netip.Prefix{}, fmt.Errorf("%q is not an IPv4 subnet", subnet)
	}
	if prefix != prefix.Masked() {
		return netip.Prefix{}, fmt.Errorf("%s has host bits set: the subnet is %s", subnet, prefix.Masked())
	}
	if prefix.Bits() < 8 || prefix.Bits() > 30 {
		return netip.Prefix{}, fmt.Errorf("%s: a pool's subnet is between /8 and /30", subnet)
	}
	return prefix, nil
}

// ParsePoolWords reads a pool written as words: range=FIRST-LAST router=ADDRESS and,
// optionally, dns=ADDRESS[,ADDRESS] and lease=SECONDS.
func ParsePoolWords(words []string) (PoolSpec, error) {
	spec := PoolSpec{DNS: []string{}}
	seen := map[string]bool{}
	for _, word := range words {
		key, value, ok := strings.Cut(word, "=")
		if !ok || value == "" || seen[key] {
			return spec, fmt.Errorf("bad pool setting %q: want range=, router=, dns= or lease=, each once", word)
		}
		seen[key] = true
		switch key {
		case "range":
			spec.Range = value
		case "router":
			spec.Router = value
		case "dns":
			spec.DNS = strings.Split(value, ",")
		case "lease":
			seconds, err := strconv.ParseUint(value, 10, 32)
			if err != nil {
				return spec, fmt.Errorf("lease=%s is not a number of seconds", value)
			}
			spec.LeaseS = uint32(seconds)
		default:
			return spec, fmt.Errorf("bad pool setting %q: want range=, router=, dns= or lease=", word)
		}
	}
	return spec, nil
}

// NewPool checks a pool and gives it its defaults. The range has to lie inside the
// subnet. The router and the name servers do not: a server hands out what it is told to,
// and a pool that names the wrong gateway is exactly the kind of mistake the twin plants.
func NewPool(subnet string, spec PoolSpec) (Pool, error) {
	prefix, err := subnetKey(subnet)
	if err != nil {
		return Pool{}, err
	}
	pool := Pool{Subnet: prefix, LeaseSeconds: spec.LeaseS}
	first, last, ok := strings.Cut(spec.Range, "-")
	pool.First, err = netip.ParseAddr(first)
	if ok && err == nil {
		pool.Last, err = netip.ParseAddr(last)
	}
	if !ok || err != nil || !pool.First.Is4() || !pool.Last.Is4() {
		return Pool{}, fmt.Errorf("pool %s: range %q is not FIRST-LAST", prefix, spec.Range)
	}
	network, broadcast := u32(prefix.Addr()), u32(prefix.Addr())|^u32(dhcpmsg.Mask(prefix.Bits()))
	lo, hi := u32(pool.First), u32(pool.Last)
	switch {
	case lo > hi:
		return Pool{}, fmt.Errorf("pool %s: range %s ends before it starts", prefix, spec.Range)
	case lo <= network || hi >= broadcast:
		return Pool{}, fmt.Errorf("pool %s: range %s is not inside the subnet's host addresses", prefix, spec.Range)
	case hi-lo >= maxPoolSize:
		return Pool{}, fmt.Errorf("pool %s: a range holds at most %d addresses", prefix, maxPoolSize)
	}
	if pool.Router, err = netip.ParseAddr(spec.Router); err != nil || !usableAddr(pool.Router) {
		return Pool{}, fmt.Errorf("pool %s: router %q is not a host address", prefix, spec.Router)
	}
	if len(spec.DNS) > maxPoolDNS {
		return Pool{}, fmt.Errorf("pool %s: at most %d name servers", prefix, maxPoolDNS)
	}
	for _, s := range spec.DNS {
		server, err := netip.ParseAddr(s)
		if err != nil || !usableAddr(server) {
			return Pool{}, fmt.Errorf("pool %s: name server %q is not a host address", prefix, s)
		}
		if slices.Contains(pool.DNS, server) {
			return Pool{}, fmt.Errorf("pool %s: name server %s is given twice", prefix, server)
		}
		pool.DNS = append(pool.DNS, server)
	}
	switch {
	case pool.LeaseSeconds == 0:
		pool.LeaseSeconds = defaultLease
	case pool.LeaseSeconds < minLease || pool.LeaseSeconds > maxLease:
		return Pool{}, fmt.Errorf("pool %s: a lease lasts between %d and %d seconds", prefix, minLease, maxLease)
	}
	return pool, nil
}

// usableAddr reports whether a is an IPv4 address a host could have.
func usableAddr(a netip.Addr) bool {
	return a.Is4() && !a.IsUnspecified() && !a.IsMulticast() && a != netip.AddrFrom4([4]byte{255, 255, 255, 255})
}

// Spec writes the pool the way it is read.
func (p Pool) Spec() PoolSpec {
	spec := PoolSpec{
		Range:  p.First.String() + "-" + p.Last.String(),
		Router: p.Router.String(),
		DNS:    make([]string, len(p.DNS)),
		LeaseS: p.LeaseSeconds,
	}
	for i, server := range p.DNS {
		spec.DNS[i] = server.String()
	}
	return spec
}

func (p Pool) holds(a netip.Addr) bool {
	return a.Is4() && u32(a) >= u32(p.First) && u32(a) <= u32(p.Last)
}

func samePool(a, b Pool) bool {
	// The order of the name servers counts: a client asks them in that order.
	return a.Subnet == b.Subnet && a.First == b.First && a.Last == b.Last &&
		a.Router == b.Router && a.LeaseSeconds == b.LeaseSeconds && slices.Equal(a.DNS, b.DNS)
}

// Pools is the set of address pools, one per subnet, which can change while the server
// runs.
type Pools struct{ set *settings[Pool] }

// NewPools starts from the given pools.
func NewPools(pools ...Pool) *Pools {
	base := map[string]Pool{}
	for _, pool := range pools {
		base[pool.Subnet.String()] = pool
	}
	return &Pools{set: newSettings(base, samePool)}
}

// Set adds the pool, or replaces the one for the same subnet.
func (p *Pools) Set(pool Pool) { p.set.set(pool.Subnet.String(), pool) }

// Delete removes the pool of a subnet, so its clients get no answer.
func (p *Pools) Delete(subnet string) error {
	prefix, err := subnetKey(subnet)
	if err == nil {
		p.set.del(prefix.String())
	}
	return err
}

// Reset puts the pool of a subnet back to what the server was started with.
func (p *Pools) Reset(subnet string) error {
	prefix, err := subnetKey(subnet)
	if err == nil {
		p.set.reset(prefix.String())
	}
	return err
}

// ResetAll puts every pool back to what the server was started with.
func (p *Pools) ResetAll() { p.set.resetAll() }

// For finds the pool whose subnet holds addr, the most specific one if several do.
func (p *Pools) For(addr netip.Addr) (Pool, bool) {
	var best Pool
	found := false
	for _, pool := range p.set.all() {
		if pool.Subnet.Contains(addr) && (!found || pool.Subnet.Bits() > best.Subnet.Bits()) {
			best, found = pool, true
		}
	}
	return best, found
}

// View lists every pool by subnet.
func (p *Pools) View() map[string]PoolSpec {
	out := map[string]PoolSpec{}
	for key, pool := range p.set.all() {
		out[key] = pool.Spec()
	}
	return out
}

// Changed lists the pools that differ from what the server was started with. A subnet
// whose pool was deleted maps to nil.
func (p *Pools) Changed() map[string]*PoolSpec {
	out := map[string]*PoolSpec{}
	for key, pool := range p.set.changed() {
		if pool == nil {
			out[key] = nil
			continue
		}
		spec := pool.Spec()
		out[key] = &spec
	}
	return out
}

// Lease is one address a client holds or has been offered.
type Lease struct {
	Address  string `json:"address"`
	MAC      string `json:"mac"`
	State    string `json:"state"` // offered or bound
	ExpiresS int    `json:"expires_s"`
}

type lease struct {
	addr    netip.Addr
	expires time.Time
	offered bool
}

// DHCPServer leases addresses from its pools. It answers requests that reached it through
// a relay agent, choosing the pool by the agent's address, and requests sent straight to
// it by a client that already has an address (a renewal). It has no pool for its own
// segment: a broadcast from a neighbour that no relay has stamped is ignored.
//
// One client holds one lease, keyed by its hardware address, and gets the same address
// again for as long as that lease lives. Leases are kept in memory only.
type DHCPServer struct {
	pools *Pools
	log   *slog.Logger

	// RelayPort and ClientPort are where answers go: to a relay agent and to a client.
	RelayPort, ClientPort int
	// Source finds the local address packets to a peer leave from, which is how the
	// server names itself to that peer.
	Source func(peer netip.Addr) (netip.Addr, error)
	now    func() time.Time

	mu     sync.Mutex
	leases map[dhcpmsg.HWAddr]lease
}

// NewDHCPServer serves the given pools.
func NewDHCPServer(pools *Pools, log *slog.Logger) *DHCPServer {
	return &DHCPServer{
		pools: pools, log: log,
		RelayPort: dhcpServerPort, ClientPort: dhcpClientPort,
		Source: sourceToward, now: time.Now,
		leases: map[dhcpmsg.HWAddr]lease{},
	}
}

// sourceToward asks the routing table which local address reaches peer. Connecting a UDP
// socket sends nothing; it only makes the kernel choose a route and a source address.
func sourceToward(peer netip.Addr) (netip.Addr, error) {
	conn, err := net.DialUDP("udp4", nil, net.UDPAddrFromAddrPort(netip.AddrPortFrom(peer, 9)))
	if err != nil {
		return netip.Addr{}, err
	}
	defer conn.Close()
	return conn.LocalAddr().(*net.UDPAddr).AddrPort().Addr().Unmap(), nil
}

// Pools is the server's pools, for the control channel.
func (s *DHCPServer) Pools() *Pools { return s.pools }

// Reset puts the pools back to what the server was started with and forgets every lease,
// which is the state of a server that has just started.
func (s *DHCPServer) Reset() {
	s.pools.ResetAll()
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.leases)
}

// prune drops leases that have run out and leases whose address no pool hands out any
// more. The caller holds mu.
func (s *DHCPServer) prune() {
	now := s.now()
	for hw, l := range s.leases {
		pool, ok := s.pools.For(l.addr)
		if !now.Before(l.expires) || !ok || !pool.holds(l.addr) {
			delete(s.leases, hw)
		}
	}
}

// Leases lists the addresses that are offered or bound right now, in address order.
func (s *DHCPServer) Leases() []Lease {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prune()
	out := make([]Lease, 0, len(s.leases))
	for hw, l := range s.leases {
		state := "bound"
		if l.offered {
			state = "offered"
		}
		out = append(out, Lease{
			Address: l.addr.String(), MAC: hw.String(), State: state,
			ExpiresS: int(l.expires.Sub(s.now()).Round(time.Second) / time.Second),
		})
	}
	slices.SortFunc(out, func(a, b Lease) int {
		return netip.MustParseAddr(a.Address).Compare(netip.MustParseAddr(b.Address))
	})
	return out
}

// taken reports whether a client other than hw holds addr. The caller holds mu.
func (s *DHCPServer) taken(addr netip.Addr, hw dhcpmsg.HWAddr) bool {
	for other, l := range s.leases {
		if other != hw && l.addr == addr {
			return true
		}
	}
	return false
}

// offer picks the address to offer a client and holds it for a moment: the one it
// already has, else the one it asks for if that is free, else the lowest free one.
func (s *DHCPServer) offer(pool Pool, hw dhcpmsg.HWAddr, hint netip.Addr) (netip.Addr, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prune()
	if l, ok := s.leases[hw]; ok && pool.holds(l.addr) {
		if l.offered {
			l.expires = s.now().Add(offerHold)
			s.leases[hw] = l
		}
		return l.addr, true
	}
	delete(s.leases, hw) // a lease from another subnet: the client has moved
	addr, found := hint, pool.holds(hint) && !s.taken(hint, hw)
	for v := u32(pool.First); !found && v <= u32(pool.Last); v++ {
		addr, found = fromU32(v), !s.taken(fromU32(v), hw)
	}
	if !found {
		return netip.Addr{}, false
	}
	s.leases[hw] = lease{addr: addr, expires: s.now().Add(offerHold), offered: true}
	return addr, true
}

// bind gives a client the address it asks for, if the pool hands it out and nobody else
// has it.
func (s *DHCPServer) bind(pool Pool, hw dhcpmsg.HWAddr, addr netip.Addr) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prune()
	if !pool.holds(addr) || s.taken(addr, hw) {
		return false
	}
	s.leases[hw] = lease{addr: addr, expires: s.now().Add(time.Duration(pool.LeaseSeconds) * time.Second)}
	return true
}

// release ends a client's lease on addr, or its pending offer when addr is not set.
func (s *DHCPServer) release(hw dhcpmsg.HWAddr, addr netip.Addr, offersOnly bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, ok := s.leases[hw]
	if ok && (!addr.IsValid() || l.addr == addr) && (l.offered || !offersOnly) {
		delete(s.leases, hw)
	}
}

// Handle answers one request, or returns nil when the server has nothing to say. self is
// the address the server is known by to whoever the answer goes to.
func (s *DHCPServer) Handle(req *dhcpmsg.Message, self netip.Addr) *dhcpmsg.Message {
	if req.Op != dhcpmsg.OpRequest {
		return nil
	}
	// The client's network is where the relay agent heard it, or where the client says it
	// already lives.
	where := req.RelayAddr
	if !where.IsValid() {
		where = req.ClientAddr
	}
	if !where.IsValid() {
		return nil
	}
	pool, known := s.pools.For(where)
	switch req.Type {
	case dhcpmsg.Discover:
		if !known {
			s.log.Info("dhcp: no pool for this network", "network", where.String(), "client", req.ClientHW.String())
			return nil
		}
		addr, ok := s.offer(pool, req.ClientHW, req.RequestedAddr)
		if !ok {
			s.log.Info("dhcp: pool is full", "pool", pool.Subnet.String(), "client", req.ClientHW.String())
			return nil
		}
		return s.reply(req, dhcpmsg.Offer, addr, pool, self)
	case dhcpmsg.Request:
		if req.ServerID.IsValid() && req.ServerID != self {
			// The client took another server's offer; ours is free again.
			s.release(req.ClientHW, netip.Addr{}, true)
			return nil
		}
		if !known {
			return nil
		}
		addr := req.RequestedAddr
		if !addr.IsValid() {
			addr = req.ClientAddr
		}
		if !s.bind(pool, req.ClientHW, addr) {
			s.log.Info("dhcp: refused", "address", addr.String(), "client", req.ClientHW.String())
			return s.reply(req, dhcpmsg.Nak, netip.Addr{}, pool, self)
		}
		s.log.Info("dhcp: leased", "address", addr.String(), "client", req.ClientHW.String())
		return s.reply(req, dhcpmsg.Ack, addr, pool, self)
	case dhcpmsg.Release:
		s.release(req.ClientHW, req.ClientAddr, false)
	case dhcpmsg.Decline:
		s.release(req.ClientHW, req.RequestedAddr, false)
	}
	return nil
}

func (s *DHCPServer) reply(req *dhcpmsg.Message, kind dhcpmsg.Type, addr netip.Addr, pool Pool, self netip.Addr) *dhcpmsg.Message {
	out := &dhcpmsg.Message{
		Op: dhcpmsg.OpReply, XID: req.XID, Broadcast: req.Broadcast,
		RelayAddr: req.RelayAddr, ClientHW: req.ClientHW,
		Type: kind, ServerID: self,
	}
	if kind == dhcpmsg.Nak {
		// A refused client may hold an address that is wrong for this network, so the
		// refusal is always broadcast to it.
		out.Broadcast = true
		return out
	}
	out.YourAddr = addr
	if kind == dhcpmsg.Ack {
		out.ClientAddr = req.ClientAddr
	}
	out.SubnetMask = dhcpmsg.Mask(pool.Subnet.Bits())
	out.Routers = []netip.Addr{pool.Router}
	out.DNS = pool.DNS
	out.LeaseSeconds = pool.LeaseSeconds
	return out
}

// Serve answers the requests arriving on pc until ctx ends.
func (s *DHCPServer) Serve(ctx context.Context, pc net.PacketConn) error {
	stop := context.AfterFunc(ctx, func() { pc.Close() })
	defer stop()
	buf := make([]byte, 4096)
	for {
		n, from, err := pc.ReadFrom(buf)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		req, err := dhcpmsg.Parse(buf[:n])
		if err != nil {
			s.log.Debug("dhcp: dropped datagram", "from", from.String(), "bytes", n)
			continue
		}
		// An answer goes back through the relay agent that forwarded the request, or
		// straight to a client that already has an address.
		var to netip.AddrPort
		switch {
		case req.RelayAddr.IsValid():
			to = netip.AddrPortFrom(req.RelayAddr, uint16(s.RelayPort))
		case req.ClientAddr.IsValid():
			to = netip.AddrPortFrom(req.ClientAddr, uint16(s.ClientPort))
		default:
			continue
		}
		self, err := s.Source(to.Addr())
		if err != nil {
			s.log.Info("dhcp: no route back", "to", to.Addr().String(), "err", err)
			continue
		}
		reply := s.Handle(req, self)
		if reply == nil {
			continue
		}
		out, err := reply.Marshal()
		if err != nil {
			s.log.Error("dhcp: cannot encode reply", "err", err)
			continue
		}
		// A reply that cannot be sent says something about one client, not the service.
		_, _ = pc.WriteTo(out, net.UDPAddrFromAddrPort(to))
	}
}

// DHCPService is the DHCP server on a UDP address.
func DHCPService(addr string, server *DHCPServer) Service {
	return Service{Name: "dhcp", Open: func() (func(context.Context) error, error) {
		pc, err := net.ListenPacket("udp4", addr)
		if err != nil {
			return nil, err
		}
		return func(ctx context.Context) error {
			defer pc.Close()
			return server.Serve(ctx, pc)
		}, nil
	}}
}
