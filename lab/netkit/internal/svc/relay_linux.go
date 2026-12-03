//go:build linux

package svc

import (
	"context"
	"encoding/binary"
	"net"
	"net/netip"
	"syscall"
)

// listenRelay opens the relay agent's socket. One socket hears every interface; the
// kernel is asked to say, with each datagram, which interface it came in on
// (IP_PKTINFO), because a broadcast carries nothing else that tells the client's network.
func listenRelay(addr string) (*net.UDPConn, error) {
	config := net.ListenConfig{Control: func(_, _ string, raw syscall.RawConn) error {
		var optErr error
		err := raw.Control(func(fd uintptr) {
			for _, opt := range [][2]int{
				{syscall.SOL_SOCKET, syscall.SO_BROADCAST},
				{syscall.IPPROTO_IP, syscall.IP_PKTINFO},
			} {
				if optErr = syscall.SetsockoptInt(int(fd), opt[0], opt[1], 1); optErr != nil {
					return
				}
			}
		})
		if err != nil {
			return err
		}
		return optErr
	}}
	pc, err := config.ListenPacket(context.Background(), "udp4", addr)
	if err != nil {
		return nil, err
	}
	return pc.(*net.UDPConn), nil
}

// readWithInterface reads one datagram and the index of the interface it arrived on.
func readWithInterface(conn *net.UDPConn, buf, oob []byte) (n, index int, from netip.AddrPort, err error) {
	n, oobn, _, from, err := conn.ReadMsgUDPAddrPort(buf, oob)
	if err != nil {
		return 0, 0, from, err
	}
	messages, err := syscall.ParseSocketControlMessage(oob[:oobn])
	if err != nil {
		return n, 0, from, nil // no interface: the datagram will be dropped as unroutable
	}
	for _, m := range messages {
		if m.Header.Level == syscall.IPPROTO_IP && m.Header.Type == syscall.IP_PKTINFO &&
			len(m.Data) >= syscall.SizeofInet4Pktinfo {
			index = int(binary.NativeEndian.Uint32(m.Data[:4])) // ipi_ifindex
		}
	}
	return n, index, from, nil
}

// writeVia sends a datagram out one interface, from one of that interface's addresses.
func writeVia(conn *net.UDPConn, data []byte, to netip.AddrPort, index int, from netip.Addr) error {
	_, _, err := conn.WriteMsgUDPAddrPort(data, packetInfo(index, from), to)
	return err
}

// packetInfo builds the control message that tells sendmsg which interface and source
// address to use: a cmsghdr (length as a native word, then level and type) followed by a
// struct in_pktinfo (ipi_ifindex, ipi_spec_dst, ipi_addr).
func packetInfo(index int, from netip.Addr) []byte {
	b := make([]byte, syscall.CmsgSpace(syscall.SizeofInet4Pktinfo))
	length := syscall.CmsgLen(syscall.SizeofInet4Pktinfo)
	if syscall.SizeofCmsghdr == 16 {
		binary.NativeEndian.PutUint64(b, uint64(length))
	} else {
		binary.NativeEndian.PutUint32(b, uint32(length))
	}
	binary.NativeEndian.PutUint32(b[syscall.SizeofCmsghdr-8:], uint32(syscall.IPPROTO_IP))
	binary.NativeEndian.PutUint32(b[syscall.SizeofCmsghdr-4:], uint32(syscall.IP_PKTINFO))
	info := b[syscall.CmsgLen(0):]
	binary.NativeEndian.PutUint32(info[0:4], uint32(index))
	if from.Is4() {
		source := from.As4()
		copy(info[4:8], source[:])
	}
	return b
}
