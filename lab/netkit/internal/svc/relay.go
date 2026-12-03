package svc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"regexp"
	"strings"

	"github.com/sramireddy2/NetTwin/lab/netkit/internal/dhcpmsg"
)

var ifaceName = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,15}$`)

var limitedBroadcast = netip.AddrFrom4([4]byte{255, 255, 255, 255})

// Relays says which interfaces relay DHCP, and to which server: what a router's
// "ip helper-address" lines say. It can change while the relay agent runs.
type Relays struct{ set *settings[netip.Addr] }

// ParseRelay reads one relay written as INTERFACE=SERVER, the form the command line takes.
func ParseRelay(s string) (string, netip.Addr, error) {
	iface, value, ok := strings.Cut(s, "=")
	server, err := netip.ParseAddr(value)
	if !ok || err != nil {
		return "", netip.Addr{}, fmt.Errorf("bad relay %q: want INTERFACE=SERVER ADDRESS", s)
	}
	return iface, server, checkRelay(iface, server)
}

func checkRelay(iface string, server netip.Addr) error {
	if !ifaceName.MatchString(iface) {
		return fmt.Errorf("%q is not an interface name", iface)
	}
	if !usableAddr(server) {
		return fmt.Errorf("%s is not a server address", server)
	}
	return nil
}

// NewRelays starts from the given interface-to-server map.
func NewRelays(base map[string]netip.Addr) (*Relays, error) {
	for iface, server := range base {
		if err := checkRelay(iface, server); err != nil {
			return nil, err
		}
	}
	return &Relays{set: newSettings(base, func(a, b netip.Addr) bool { return a == b })}, nil
}

// Set makes the interface relay to server. The interface does not have to exist yet: a
// relay for one that is missing simply hears nothing.
func (r *Relays) Set(iface string, server netip.Addr) error {
	if err := checkRelay(iface, server); err != nil {
		return err
	}
	r.set.set(iface, server)
	return nil
}

// Delete stops relaying on the interface.
func (r *Relays) Delete(iface string) error {
	if !ifaceName.MatchString(iface) {
		return fmt.Errorf("%q is not an interface name", iface)
	}
	r.set.del(iface)
	return nil
}

// Reset puts the interface back to what the agent was started with.
func (r *Relays) Reset(iface string) error {
	if !ifaceName.MatchString(iface) {
		return fmt.Errorf("%q is not an interface name", iface)
	}
	r.set.reset(iface)
	return nil
}

// ResetAll puts every interface back to what the agent was started with.
func (r *Relays) ResetAll() { r.set.resetAll() }

// Server is where requests heard on the interface are forwarded.
func (r *Relays) Server(iface string) (netip.Addr, bool) { return r.set.get(iface) }

// View lists the server of every relaying interface.
func (r *Relays) View() map[string]string {
	out := map[string]string{}
	for iface, server := range r.set.all() {
		out[iface] = server.String()
	}
	return out
}

// Changed lists the interfaces whose relay differs from what the agent was started with.
// An interface that no longer relays maps to nil.
func (r *Relays) Changed() map[string]*string {
	out := map[string]*string{}
	for iface, server := range r.set.changed() {
		if server == nil {
			out[iface] = nil
			continue
		}
		text := server.String()
		out[iface] = &text
	}
	return out
}

// links is what the relay agent has to know about the machine's interfaces. It is asked
// for every packet, so an interface that was deleted and created again, or given another
// address, is seen as it is now.
type links interface {
	// name is the interface with that index.
	name(index int) (string, bool)
	// address is the first IPv4 address of the interface.
	address(name string) (netip.Addr, bool)
	// holder is the interface that has addr.
	holder(addr netip.Addr) (name string, index int, ok bool)
}

type systemLinks struct{}

func ipv4Addrs(ifc *net.Interface) []netip.Addr {
	addrs, _ := ifc.Addrs()
	var out []netip.Addr
	for _, a := range addrs {
		if ipnet, ok := a.(*net.IPNet); ok {
			if v4 := ipnet.IP.To4(); v4 != nil {
				out = append(out, netip.AddrFrom4([4]byte(v4)))
			}
		}
	}
	return out
}

func (systemLinks) name(index int) (string, bool) {
	ifc, err := net.InterfaceByIndex(index)
	if err != nil {
		return "", false
	}
	return ifc.Name, true
}

func (systemLinks) address(name string) (netip.Addr, bool) {
	ifc, err := net.InterfaceByName(name)
	if err != nil {
		return netip.Addr{}, false
	}
	if addrs := ipv4Addrs(ifc); len(addrs) > 0 {
		return addrs[0], true
	}
	return netip.Addr{}, false
}

func (systemLinks) holder(addr netip.Addr) (string, int, bool) {
	ifcs, _ := net.Interfaces()
	for i := range ifcs {
		for _, a := range ipv4Addrs(&ifcs[i]) {
			if a == addr {
				return ifcs[i].Name, ifcs[i].Index, true
			}
		}
	}
	return "", 0, false
}

// Relay is a DHCP relay agent (RFC 1542): it hears the broadcasts of clients that have no
// address yet on the interfaces it is configured for, forwards them to a server on
// another network with its own address on the client's network stamped in, and hands the
// server's answers back to the client's segment.
type Relay struct {
	relays *Relays
	log    *slog.Logger
	links  links

	// ServerPort is where requests are forwarded to; ClientPort is where clients listen.
	ServerPort, ClientPort int
}

// NewRelay relays for the given interfaces.
func NewRelay(relays *Relays, log *slog.Logger) *Relay {
	return &Relay{relays: relays, log: log, links: systemLinks{}, ServerPort: dhcpServerPort, ClientPort: dhcpClientPort}
}

// hop is where one datagram goes next.
type hop struct {
	data []byte
	to   netip.AddrPort
	// outIndex is set for a broadcast: the interface it leaves by. A broadcast has no
	// route, so the agent has to say.
	outIndex int
	from     netip.Addr
}

// route decides what to do with one datagram that arrived on the interface with index
// inIndex from the host at from. It returns why when the datagram is to be dropped.
func (r *Relay) route(datagram []byte, inIndex int, from netip.Addr) (hop, error) {
	env, err := dhcpmsg.ReadEnvelope(datagram)
	if err != nil {
		return hop{}, errors.New("not a DHCP message")
	}
	if env.Op == dhcpmsg.OpRequest {
		iface, ok := r.links.name(inIndex)
		if !ok {
			return hop{}, fmt.Errorf("request on unknown interface %d", inIndex)
		}
		server, ok := r.relays.Server(iface)
		if !ok {
			return hop{}, fmt.Errorf("no relay on %s", iface)
		}
		agent, ok := r.links.address(iface)
		if !ok {
			return hop{}, fmt.Errorf("%s has no address to relay from", iface)
		}
		out, err := dhcpmsg.Relayed(datagram, agent)
		if err != nil {
			return hop{}, errors.New("request is at the hop limit")
		}
		return hop{data: out, to: netip.AddrPortFrom(server, uint16(r.ServerPort))}, nil
	}

	// A reply names the agent it is for in giaddr. That address tells which interface the
	// client is behind.
	if !env.RelayAddr.IsValid() {
		return hop{}, errors.New("reply names no relay agent")
	}
	iface, index, ok := r.links.holder(env.RelayAddr)
	if !ok {
		return hop{}, fmt.Errorf("reply is for agent %s, which is not an address of this router", env.RelayAddr)
	}
	server, ok := r.relays.Server(iface)
	if !ok {
		return hop{}, fmt.Errorf("no relay on %s", iface)
	}
	if from != server {
		// Only the configured server may answer the clients of this interface.
		return hop{}, fmt.Errorf("reply for %s comes from %s, not from its server %s", iface, from, server)
	}
	if env.ClientAddr.IsValid() && !env.Broadcast {
		// The client already has an address and can be reached at it.
		return hop{data: datagram, to: netip.AddrPortFrom(env.ClientAddr, uint16(r.ClientPort))}, nil
	}
	// The client has no address yet. A full relay agent may unicast to the address being
	// offered when the client did not ask for a broadcast; this one works on a UDP
	// socket, which cannot send to an address the kernel has no neighbour for, so it
	// always broadcasts on the client's segment.
	return hop{
		data: datagram, to: netip.AddrPortFrom(limitedBroadcast, uint16(r.ClientPort)),
		outIndex: index, from: env.RelayAddr,
	}, nil
}

// Serve relays the datagrams arriving on conn, which listenRelay opened, until ctx ends.
func (r *Relay) Serve(ctx context.Context, conn *net.UDPConn) error {
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	buf, oob := make([]byte, 4096), make([]byte, 256)
	for {
		n, index, from, err := readWithInterface(conn, buf, oob)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		next, err := r.route(buf[:n], index, from.Addr().Unmap())
		if err != nil {
			r.log.Debug("relay: dropped datagram", "from", from.String(), "why", err.Error())
			continue
		}
		if next.outIndex > 0 {
			err = writeVia(conn, next.data, next.to, next.outIndex, next.from)
		} else {
			_, err = conn.WriteToUDPAddrPort(next.data, next.to)
		}
		if err != nil {
			// The server or the client's segment cannot be reached right now. The client
			// will ask again.
			r.log.Info("relay: cannot forward", "to", next.to.String(), "err", err)
		}
	}
}

// RelayService is the DHCP relay agent on a UDP address.
func RelayService(addr string, relay *Relay) Service {
	return Service{Name: "relay", Open: func() (func(context.Context) error, error) {
		conn, err := listenRelay(addr)
		if err != nil {
			return nil, err
		}
		return func(ctx context.Context) error {
			defer conn.Close()
			return relay.Serve(ctx, conn)
		}, nil
	}}
}
