package probe

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"net"
	"net/netip"
	"syscall"
	"time"

	"github.com/sramireddy2/NetTwin/lab/netkit/internal/dhcpmsg"
)

const (
	dhcpServerPort = 67
	dhcpClientPort = 68
)

// DHCPOptions says where and how patiently to ask for a lease.
type DHCPOptions struct {
	// Iface is the interface to ask on. Its hardware address identifies the client, so
	// asking twice from the same interface gets the same lease.
	Iface   string
	Timeout time.Duration // how long to wait for each answer
	Tries   int           // how often to send each message before giving up
}

// LeaseResult is what a DHCP client on this interface is given: the configuration a
// machine plugged in here would come up with. The probe goes through the whole exchange
// (DISCOVER, OFFER, REQUEST, ACK) and changes nothing on the host.
type LeaseResult struct {
	Iface string `json:"iface"`
	MAC   string `json:"mac"`
	// Acked is true when a server confirmed the lease. The fields below come from that
	// confirmation, or from the offer when it never came.
	Acked       bool     `json:"acked"`
	Address     string   `json:"address,omitempty"`
	Netmask     string   `json:"netmask,omitempty"`
	Subnet      string   `json:"subnet,omitempty"` // the network the address and mask make
	Router      string   `json:"router,omitempty"`
	Nameservers []string `json:"nameservers,omitempty"`
	LeaseS      uint32   `json:"lease_s,omitempty"`
	Server      string   `json:"server,omitempty"` // the server that answered
	Relay       string   `json:"relay,omitempty"`  // the relay agent the answer came through
	RTTMS       float64  `json:"rtt_ms,omitempty"` // from the first DISCOVER to the ACK
	// Error is no_offer (nobody answered the DISCOVER), no_ack (an offer came and its
	// confirmation did not), nak (the server refused the address it had offered), or the
	// reason a message could not be sent.
	Error string `json:"error,omitempty"`
}

func (r *LeaseResult) fill(m *dhcpmsg.Message) {
	r.Address, r.Netmask, r.Subnet, r.Router, r.Nameservers = "", "", "", "", nil
	if m.YourAddr.IsValid() {
		r.Address = m.YourAddr.String()
	}
	if m.SubnetMask.IsValid() {
		r.Netmask = m.SubnetMask.String()
		if bits, ok := dhcpmsg.PrefixLen(m.SubnetMask); ok && m.YourAddr.IsValid() {
			r.Subnet = netip.PrefixFrom(m.YourAddr, bits).Masked().String()
		}
	}
	if len(m.Routers) > 0 {
		r.Router = m.Routers[0].String()
	}
	for _, server := range m.DNS {
		r.Nameservers = append(r.Nameservers, server.String())
	}
	r.LeaseS = m.LeaseSeconds
	if m.ServerID.IsValid() {
		r.Server = m.ServerID.String()
	}
	if m.RelayAddr.IsValid() {
		r.Relay = m.RelayAddr.String()
	}
}

// Lease asks for an address the way a client that has none does: by broadcast on one
// interface, with the broadcast flag set so that the answer comes back as a broadcast
// too. It returns an error only when the probe could not run at all.
func Lease(ctx context.Context, opt DHCPOptions) (*LeaseResult, error) {
	if opt.Tries < 1 || opt.Tries > 5 || opt.Timeout <= 0 {
		return nil, errors.New("dhcp: tries 1-5, a positive wait")
	}
	ifc, err := net.InterfaceByName(opt.Iface)
	if err != nil {
		return nil, errors.New("dhcp: no interface " + opt.Iface)
	}
	if len(ifc.HardwareAddr) != 6 {
		return nil, errors.New("dhcp: " + opt.Iface + " has no Ethernet address")
	}
	conn, err := listenDHCP(ctx, opt.Iface, dhcpClientPort)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	everyone := netip.AddrPortFrom(netip.AddrFrom4([4]byte{255, 255, 255, 255}), dhcpServerPort)
	res, err := lease(ctx, conn, dhcpmsg.HWAddr(ifc.HardwareAddr), everyone, opt)
	if err != nil {
		return nil, err
	}
	res.Iface = opt.Iface
	return res, nil
}

// lease runs the exchange on an open socket, as the client with hardware address hw,
// sending to server.
func lease(ctx context.Context, conn *net.UDPConn, hw dhcpmsg.HWAddr, server netip.AddrPort, opt DHCPOptions) (*LeaseResult, error) {
	stop := context.AfterFunc(ctx, func() { conn.SetDeadline(time.Now()) })
	defer stop()

	var xid [4]byte
	if _, err := rand.Read(xid[:]); err != nil {
		return nil, err
	}
	res := &LeaseResult{MAC: hw.String()}
	c := &dhcpClient{
		ctx: ctx, conn: conn, server: server, opt: opt,
		hw: hw, xid: binary.BigEndian.Uint32(xid[:]),
	}
	start := time.Now()

	offer, failure := c.exchange(&dhcpmsg.Message{
		Type: dhcpmsg.Discover, ParamRequest: []uint8{1, 3, 6, 51, 54},
	}, dhcpmsg.Offer)
	if offer == nil {
		res.Error = failure
		if failure == "timeout" {
			res.Error = "no_offer"
		}
		return res, nil
	}
	res.fill(offer)

	// The REQUEST is broadcast as well and names the server whose offer is taken, so any
	// other server that made one knows to withdraw it.
	ack, failure := c.exchange(&dhcpmsg.Message{
		Type: dhcpmsg.Request, RequestedAddr: offer.YourAddr, ServerID: offer.ServerID,
		ParamRequest: []uint8{1, 3, 6, 51, 54},
	}, dhcpmsg.Ack, dhcpmsg.Nak)
	switch {
	case ack == nil && failure == "timeout":
		res.Error = "no_ack"
	case ack == nil:
		res.Error = failure
	case ack.Type == dhcpmsg.Nak:
		res.Error = "nak"
	default:
		res.fill(ack)
		res.Acked = true
		res.RTTMS = ms(time.Since(start))
	}
	return res, nil
}

type dhcpClient struct {
	ctx    context.Context
	conn   *net.UDPConn
	server netip.AddrPort
	opt    DHCPOptions
	hw     dhcpmsg.HWAddr
	xid    uint32
}

// exchange sends one message until an answer of one of the wanted types arrives, at most
// Tries times. Without an answer it says why: "timeout", or what stopped the sending.
func (c *dhcpClient) exchange(m *dhcpmsg.Message, want ...dhcpmsg.Type) (*dhcpmsg.Message, string) {
	m.Op, m.XID, m.ClientHW, m.Broadcast = dhcpmsg.OpRequest, c.xid, c.hw, true
	wire, err := m.Marshal()
	if err != nil {
		return nil, err.Error()
	}
	buf := make([]byte, 4096)
	for try := 0; try < c.opt.Tries && c.ctx.Err() == nil; try++ {
		deadline := time.Now().Add(c.opt.Timeout)
		if _, err := c.conn.WriteToUDPAddrPort(wire, c.server); err != nil {
			if errors.Is(err, syscall.ENETDOWN) {
				return nil, "interface_down"
			}
			return nil, dialErrorKind(err)
		}
		c.conn.SetReadDeadline(deadline)
		for {
			n, _, err := c.conn.ReadFromUDPAddrPort(buf)
			if err != nil {
				break // this try ran out of time
			}
			reply, err := dhcpmsg.Parse(buf[:n])
			if err != nil || reply.Op != dhcpmsg.OpReply || reply.XID != c.xid || reply.ClientHW != c.hw {
				continue // somebody else's exchange, or our own broadcast heard back
			}
			for _, kind := range want {
				if reply.Type == kind {
					return reply, ""
				}
			}
		}
	}
	return nil, "timeout"
}
