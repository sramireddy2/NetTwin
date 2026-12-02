// Package dnsmsg reads and writes the small part of the DNS wire format (RFC 1035) that an
// A-record lookup needs: one question in, address records out.
package dnsmsg

import (
	"encoding/binary"
	"errors"
	"net/netip"
	"strings"
)

// Record types, classes and response codes used here.
const (
	TypeA   uint16 = 1
	ClassIN uint16 = 1

	RcodeNoError  uint8 = 0
	RcodeFormErr  uint8 = 1
	RcodeServFail uint8 = 2
	RcodeNXDomain uint8 = 3
	RcodeNotImp   uint8 = 4
	RcodeRefused  uint8 = 5
)

const (
	headerLen   = 12
	maxLabel    = 63
	maxName     = 255
	maxPointers = 16 // a name that follows more compression pointers than this is a loop

	flagResponse      = 1 << 15
	flagAuthoritative = 1 << 10
	flagTruncated     = 1 << 9
	flagRecursionWant = 1 << 8
)

// ErrMalformed is returned for any message that does not parse.
var ErrMalformed = errors.New("dnsmsg: malformed message")

// Header is the fixed part of a message.
type Header struct {
	ID               uint16
	Response         bool
	Opcode           uint8
	Authoritative    bool
	Truncated        bool
	RecursionDesired bool
	Rcode            uint8
	Questions        uint16
	Answers          uint16
}

// Question is what a query asks.
type Question struct {
	Name  string // lower case, without the trailing dot
	Type  uint16
	Class uint16
}

// Response is a parsed answer: the header, the question it repeats and its A records.
type Response struct {
	Header   Header
	Question Question
	Addrs    []netip.Addr
}

// Normalise lower-cases a name and strips its trailing dot, the form used as a zone key.
func Normalise(name string) string {
	return strings.ToLower(strings.TrimSuffix(name, "."))
}

// RcodeName is the conventional name of a response code.
func RcodeName(rcode uint8) string {
	switch rcode {
	case RcodeNoError:
		return "NOERROR"
	case RcodeFormErr:
		return "FORMERR"
	case RcodeServFail:
		return "SERVFAIL"
	case RcodeNXDomain:
		return "NXDOMAIN"
	case RcodeNotImp:
		return "NOTIMP"
	case RcodeRefused:
		return "REFUSED"
	}
	return "RCODE" + string(rune('0'+rcode/10)) + string(rune('0'+rcode%10))
}

func appendHeader(b []byte, h Header) []byte {
	var flags uint16
	if h.Response {
		flags |= flagResponse
	}
	flags |= uint16(h.Opcode&0x0f) << 11
	if h.Authoritative {
		flags |= flagAuthoritative
	}
	if h.Truncated {
		flags |= flagTruncated
	}
	if h.RecursionDesired {
		flags |= flagRecursionWant
	}
	flags |= uint16(h.Rcode & 0x0f)
	b = binary.BigEndian.AppendUint16(b, h.ID)
	b = binary.BigEndian.AppendUint16(b, flags)
	b = binary.BigEndian.AppendUint16(b, h.Questions)
	b = binary.BigEndian.AppendUint16(b, h.Answers)
	return append(b, 0, 0, 0, 0) // no authority or additional records
}

func parseHeader(msg []byte) (Header, error) {
	if len(msg) < headerLen {
		return Header{}, ErrMalformed
	}
	flags := binary.BigEndian.Uint16(msg[2:])
	return Header{
		ID:               binary.BigEndian.Uint16(msg),
		Response:         flags&flagResponse != 0,
		Opcode:           uint8(flags>>11) & 0x0f,
		Authoritative:    flags&flagAuthoritative != 0,
		Truncated:        flags&flagTruncated != 0,
		RecursionDesired: flags&flagRecursionWant != 0,
		Rcode:            uint8(flags & 0x0f),
		Questions:        binary.BigEndian.Uint16(msg[4:]),
		Answers:          binary.BigEndian.Uint16(msg[6:]),
	}, nil
}

// appendName writes a name as length-prefixed labels ending in the root label.
func appendName(b []byte, name string) ([]byte, error) {
	name = strings.TrimSuffix(name, ".")
	if len(name)+2 > maxName {
		return nil, ErrMalformed
	}
	if name != "" {
		for _, label := range strings.Split(name, ".") {
			if label == "" || len(label) > maxLabel {
				return nil, ErrMalformed
			}
			b = append(b, byte(len(label)))
			b = append(b, label...)
		}
	}
	return append(b, 0), nil
}

// readName reads the name at off, following compression pointers, and returns it with the
// offset of whatever comes after the name in the message.
func readName(msg []byte, off int) (name string, next int, err error) {
	var labels []string
	next = -1
	total := 0
	for hops := 0; ; {
		if off >= len(msg) {
			return "", 0, ErrMalformed
		}
		n := int(msg[off])
		switch {
		case n == 0:
			if next < 0 {
				next = off + 1
			}
			return strings.ToLower(strings.Join(labels, ".")), next, nil
		case n&0xc0 == 0xc0:
			if off+1 >= len(msg) {
				return "", 0, ErrMalformed
			}
			if next < 0 {
				next = off + 2
			}
			if hops++; hops > maxPointers {
				return "", 0, ErrMalformed
			}
			off = int(binary.BigEndian.Uint16(msg[off:]) & 0x3fff)
		case n > maxLabel:
			return "", 0, ErrMalformed
		default:
			if off+1+n > len(msg) {
				return "", 0, ErrMalformed
			}
			if total += n + 1; total > maxName {
				return "", 0, ErrMalformed
			}
			labels = append(labels, string(msg[off+1:off+1+n]))
			off += 1 + n
		}
	}
}

func readQuestion(msg []byte, off int) (Question, int, error) {
	name, off, err := readName(msg, off)
	if err != nil {
		return Question{}, 0, err
	}
	if off+4 > len(msg) {
		return Question{}, 0, ErrMalformed
	}
	q := Question{
		Name:  name,
		Type:  binary.BigEndian.Uint16(msg[off:]),
		Class: binary.BigEndian.Uint16(msg[off+2:]),
	}
	return q, off + 4, nil
}

// BuildQuery encodes a standard query with one question.
func BuildQuery(id uint16, name string, qtype uint16) ([]byte, error) {
	b := appendHeader(make([]byte, 0, 64), Header{ID: id, RecursionDesired: true, Questions: 1})
	b, err := appendName(b, name)
	if err != nil {
		return nil, err
	}
	b = binary.BigEndian.AppendUint16(b, qtype)
	return binary.BigEndian.AppendUint16(b, ClassIN), nil
}

// ParseQuery decodes the header and the first question of a query. When the header parses
// and the question does not, it still returns the header so a server can answer FORMERR.
func ParseQuery(msg []byte) (Header, Question, error) {
	h, err := parseHeader(msg)
	if err != nil {
		return Header{}, Question{}, err
	}
	if h.Questions == 0 {
		return h, Question{}, ErrMalformed
	}
	q, _, err := readQuestion(msg, headerLen)
	return h, q, err
}

// BuildResponse encodes an authoritative answer to q carrying the given IPv4 addresses.
// Each answer names the question through a compression pointer, as real servers do.
func BuildResponse(id uint16, q Question, rcode uint8, addrs []netip.Addr, ttl uint32) []byte {
	var answers []netip.Addr
	for _, a := range addrs {
		if a.Is4() {
			answers = append(answers, a)
		}
	}
	h := Header{ID: id, Response: true, Authoritative: true, Rcode: rcode, Questions: 1}
	h.Answers = uint16(len(answers))
	b := appendHeader(make([]byte, 0, 96), h)
	withName, err := appendName(b, q.Name)
	if err != nil {
		// The name came off the wire but cannot go back on it: answer without a question.
		h.Questions, h.Answers, h.Rcode = 0, 0, RcodeFormErr
		return appendHeader(b[:0], h)
	}
	b = binary.BigEndian.AppendUint16(withName, q.Type)
	b = binary.BigEndian.AppendUint16(b, q.Class)
	for _, a := range answers {
		b = append(b, 0xc0, headerLen) // pointer to the question name
		b = binary.BigEndian.AppendUint16(b, TypeA)
		b = binary.BigEndian.AppendUint16(b, ClassIN)
		b = binary.BigEndian.AppendUint32(b, ttl)
		b = binary.BigEndian.AppendUint16(b, 4)
		b = append(b, a.AsSlice()...)
	}
	return b
}

// BuildError encodes a response with no question, for queries too broken to repeat.
func BuildError(id uint16, rcode uint8) []byte {
	return appendHeader(make([]byte, 0, headerLen), Header{ID: id, Response: true, Rcode: rcode})
}

// ParseResponse decodes a response and collects its A records.
func ParseResponse(msg []byte) (Response, error) {
	h, err := parseHeader(msg)
	if err != nil {
		return Response{}, err
	}
	if !h.Response {
		return Response{}, ErrMalformed
	}
	r := Response{Header: h}
	off := headerLen
	for i := 0; i < int(h.Questions); i++ {
		q, next, err := readQuestion(msg, off)
		if err != nil {
			return Response{}, err
		}
		if i == 0 {
			r.Question = q
		}
		off = next
	}
	for i := 0; i < int(h.Answers); i++ {
		_, next, err := readName(msg, off)
		if err != nil {
			return Response{}, err
		}
		off = next
		if off+10 > len(msg) {
			return Response{}, ErrMalformed
		}
		rtype := binary.BigEndian.Uint16(msg[off:])
		class := binary.BigEndian.Uint16(msg[off+2:])
		rdlen := int(binary.BigEndian.Uint16(msg[off+8:]))
		off += 10
		if off+rdlen > len(msg) {
			return Response{}, ErrMalformed
		}
		if rtype == TypeA && class == ClassIN {
			addr, ok := netip.AddrFromSlice(msg[off : off+rdlen])
			if !ok || !addr.Is4() {
				return Response{}, ErrMalformed
			}
			r.Addrs = append(r.Addrs, addr)
		}
		off += rdlen
	}
	return r, nil
}
