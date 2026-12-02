package dnsmsg

import (
	"bytes"
	"errors"
	"net/netip"
	"strings"
	"testing"
)

func TestQueryMatchesTheWireFormat(t *testing.T) {
	got, err := BuildQuery(0x1a2b, "srv.nettwin.test", TypeA)
	if err != nil {
		t.Fatal(err)
	}
	want := []byte{
		0x1a, 0x2b, // id
		0x01, 0x00, // flags: recursion desired
		0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, // one question, nothing else
		3, 's', 'r', 'v', 7, 'n', 'e', 't', 't', 'w', 'i', 'n', 4, 't', 'e', 's', 't', 0,
		0x00, 0x01, // type A
		0x00, 0x01, // class IN
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("query bytes\n got %x\nwant %x", got, want)
	}
}

func TestQueryAndResponseRoundTrip(t *testing.T) {
	query, err := BuildQuery(7, "Files.NetTwin.Test.", TypeA)
	if err != nil {
		t.Fatal(err)
	}
	h, q, err := ParseQuery(query)
	if err != nil {
		t.Fatal(err)
	}
	if h.ID != 7 || h.Response || !h.RecursionDesired || q.Name != "files.nettwin.test" {
		t.Fatalf("parsed query: %+v %+v", h, q)
	}
	addrs := []netip.Addr{netip.MustParseAddr("10.0.40.10"), netip.MustParseAddr("10.0.40.11")}
	resp, err := ParseResponse(BuildResponse(h.ID, q, RcodeNoError, addrs, 60))
	if err != nil {
		t.Fatal(err)
	}
	if !resp.Header.Response || !resp.Header.Authoritative || resp.Header.Rcode != RcodeNoError {
		t.Fatalf("response header: %+v", resp.Header)
	}
	if resp.Question != q || len(resp.Addrs) != 2 || resp.Addrs[0] != addrs[0] {
		t.Fatalf("response: %+v", resp)
	}
}

func TestResponseForAMissingNameCarriesTheQuestionAndNoAnswer(t *testing.T) {
	q := Question{Name: "nope.nettwin.test", Type: TypeA, Class: ClassIN}
	resp, err := ParseResponse(BuildResponse(9, q, RcodeNXDomain, nil, 60))
	if err != nil {
		t.Fatal(err)
	}
	if resp.Header.Rcode != RcodeNXDomain || resp.Question != q || resp.Addrs != nil {
		t.Fatalf("response: %+v", resp)
	}
	if RcodeName(resp.Header.Rcode) != "NXDOMAIN" || RcodeName(11) != "RCODE11" {
		t.Fatal("rcode names")
	}
}

func TestNamesRejectLabelsThatCannotBeEncoded(t *testing.T) {
	for _, name := range []string{
		"a..b",
		strings.Repeat("x", 64) + ".test",
		strings.Repeat("abcdefgh.", 32) + "test",
	} {
		if _, err := BuildQuery(1, name, TypeA); !errors.Is(err, ErrMalformed) {
			t.Errorf("BuildQuery(%q) = %v, want ErrMalformed", name, err)
		}
	}
}

func TestParseSurvivesHostileInput(t *testing.T) {
	valid, _ := BuildQuery(1, "srv.nettwin.test", TypeA)

	// A name that is a compression pointer to itself must not loop forever.
	loop := append(bytes.Clone(valid[:headerLen]), 0xc0, headerLen, 0, 1, 0, 1)
	// A label that claims more bytes than the message has.
	overrun := append(bytes.Clone(valid[:headerLen]), 40, 'a', 'b')
	// A pointer past the end of the message.
	wild := append(bytes.Clone(valid[:headerLen]), 0xff, 0xff, 0, 1, 0, 1)

	for name, msg := range map[string][]byte{
		"empty":            nil,
		"short header":     valid[:5],
		"no question":      valid[:headerLen+2],
		"pointer loop":     loop,
		"label overrun":    overrun,
		"pointer past end": wild,
		"cut before type":  valid[:len(valid)-3],
	} {
		if _, _, err := ParseQuery(msg); !errors.Is(err, ErrMalformed) {
			t.Errorf("%s: ParseQuery = %v, want ErrMalformed", name, err)
		}
	}

	// Every prefix of a valid response either parses or fails cleanly; none may panic.
	q := Question{Name: "srv.nettwin.test", Type: TypeA, Class: ClassIN}
	resp := BuildResponse(1, q, RcodeNoError, []netip.Addr{netip.MustParseAddr("10.0.40.10")}, 60)
	for n := 0; n < len(resp); n++ {
		if _, err := ParseResponse(resp[:n]); err == nil {
			t.Errorf("a response cut to %d of %d bytes parsed", n, len(resp))
		}
	}
	if _, err := ParseResponse(valid); !errors.Is(err, ErrMalformed) {
		t.Error("a query is not a response")
	}
}

func TestParseQueryKeepsTheHeaderWhenTheQuestionIsBroken(t *testing.T) {
	valid, _ := BuildQuery(0x4242, "srv.nettwin.test", TypeA)
	h, _, err := ParseQuery(valid[:len(valid)-3])
	if !errors.Is(err, ErrMalformed) || h.ID != 0x4242 {
		t.Fatalf("header %+v, err %v", h, err)
	}
}
