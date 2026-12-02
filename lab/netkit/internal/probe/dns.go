package probe

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"net"
	"net/netip"
	"time"

	"github.com/sramireddy2/NetTwin/lab/netkit/internal/dnsmsg"
)

// DNSResult is the outcome of one A-record lookup against one server.
type DNSResult struct {
	Server  string   `json:"server"`
	Name    string   `json:"name"`
	Rcode   string   `json:"rcode,omitempty"`
	Answers []string `json:"answers,omitempty"`
	RTTMS   float64  `json:"rtt_ms,omitempty"`
	Tries   int      `json:"tries"`
	Error   string   `json:"error,omitempty"`
}

// Resolved reports whether the lookup produced at least one address.
func (r *DNSResult) Resolved() bool {
	return r.Error == "" && r.Rcode == "NOERROR" && len(r.Answers) > 0
}

// DNSQuery asks server for the A records of name over UDP, without recursion and without
// the system resolver, so the answer says something about that server and the path to it.
// A query that gets no answer within timeout is sent again, up to tries times.
func DNSQuery(ctx context.Context, server netip.AddrPort, name string, timeout time.Duration, tries int) *DNSResult {
	res := &DNSResult{Server: server.String(), Name: dnsmsg.Normalise(name)}
	conn, err := net.DialUDP("udp4", nil, net.UDPAddrFromAddrPort(server))
	if err != nil {
		res.Error = dialErrorKind(err)
		return res
	}
	defer conn.Close()

	buf := make([]byte, 4096)
	for res.Tries < tries && ctx.Err() == nil {
		res.Tries++
		var idBytes [2]byte
		if _, err := rand.Read(idBytes[:]); err != nil {
			res.Error = err.Error()
			return res
		}
		id := binary.BigEndian.Uint16(idBytes[:])
		query, err := dnsmsg.BuildQuery(id, name, dnsmsg.TypeA)
		if err != nil {
			res.Error = "bad_name"
			return res
		}
		start := time.Now()
		conn.SetDeadline(start.Add(timeout))
		if _, err := conn.Write(query); err != nil {
			res.Error = dnsErrorKind(err)
			return res
		}
		for {
			n, err := conn.Read(buf)
			if err != nil {
				res.Error = dnsErrorKind(err)
				break
			}
			resp, err := dnsmsg.ParseResponse(buf[:n])
			if err != nil {
				res.Error = "bad_response"
				return res
			}
			if resp.Header.ID != id {
				continue // a late answer to an earlier try
			}
			res.Error = ""
			res.Rcode = dnsmsg.RcodeName(resp.Header.Rcode)
			res.RTTMS = ms(time.Since(start))
			for _, a := range resp.Addrs {
				res.Answers = append(res.Answers, a.String())
			}
			return res
		}
		if res.Error != "timeout" {
			return res
		}
	}
	return res
}

func dnsErrorKind(err error) string {
	if kind := dialErrorKind(err); kind != "refused" {
		return kind
	}
	return "port_unreachable" // the host is there and nothing listens on the DNS port
}
