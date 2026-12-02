package probe

import (
	"bufio"
	"context"
	"io"
	"net/netip"
	"strings"
	"time"

	"github.com/sramireddy2/NetTwin/lab/netkit/internal/dnsmsg"
)

// maxNameservers is how many nameserver lines a stub resolver uses (MAXNS in libc).
const maxNameservers = 3

// ServerFailure is one nameserver that gave no answer, and why.
type ServerFailure struct {
	Server string `json:"server"`
	Error  string `json:"error"`
}

// ResolveResult is what a host's own resolver configuration makes of one name.
type ResolveResult struct {
	Name        string   `json:"name"`
	Nameservers []string `json:"nameservers"`
	// Server is the nameserver whose answer is reported; empty when none answered.
	Server  string   `json:"server,omitempty"`
	Rcode   string   `json:"rcode,omitempty"`
	Answers []string `json:"answers,omitempty"`
	RTTMS   float64  `json:"rtt_ms,omitempty"`
	// Failed lists the nameservers that were asked before Server and stayed silent.
	Failed []ServerFailure `json:"failed,omitempty"`
	// Error is no_nameservers or no_answer when there is no answer to report.
	Error string `json:"error,omitempty"`
}

// Resolved reports whether the lookup produced at least one address.
func (r *ResolveResult) Resolved() bool {
	return r.Error == "" && r.Rcode == "NOERROR" && len(r.Answers) > 0
}

// ParseResolvConf reads the nameserver lines of a resolv.conf: the IPv4 addresses, in
// order, at most three. Everything else in the file (search lists, options, comments,
// IPv6 servers the twin could not reach) is skipped.
func ParseResolvConf(r io.Reader) []netip.Addr {
	var servers []netip.Addr
	scanner := bufio.NewScanner(r)
	for scanner.Scan() && len(servers) < maxNameservers {
		line, _, _ := strings.Cut(scanner.Text(), "#")
		line, _, _ = strings.Cut(line, ";")
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "nameserver" {
			continue
		}
		if addr, err := netip.ParseAddr(fields[1]); err == nil && addr.Is4() {
			servers = append(servers, addr)
		}
	}
	return servers
}

// Resolve looks name up the way a stub resolver does: it asks the servers in order and
// takes the first answer it gets, whatever that answer says. A server that stays silent
// or cannot be reached is passed over; one that answers "no such name" is believed.
func Resolve(ctx context.Context, servers []netip.AddrPort, name string, timeout time.Duration, tries int) *ResolveResult {
	res := &ResolveResult{Name: dnsmsg.Normalise(name), Nameservers: []string{}}
	for _, s := range servers {
		res.Nameservers = append(res.Nameservers, s.Addr().String())
	}
	if len(servers) == 0 {
		res.Error = "no_nameservers"
		return res
	}
	for _, server := range servers {
		if ctx.Err() != nil {
			break
		}
		one := DNSQuery(ctx, server, name, timeout, tries)
		if one.Error != "" {
			res.Failed = append(res.Failed, ServerFailure{Server: server.Addr().String(), Error: one.Error})
			continue
		}
		res.Server = server.Addr().String()
		res.Rcode, res.Answers, res.RTTMS = one.Rcode, one.Answers, one.RTTMS
		return res
	}
	res.Error = "no_answer"
	return res
}
