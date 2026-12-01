package engine

import (
	"context"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

var routeSequence atomic.Int32

// RTM_GET queries the kernel for the route it would actually use. Checking
// each request also catches route changes on a still-open keep-alive socket.
func directRoute(ctx context.Context, iface *net.Interface, ip net.IP) bool {
	if !strings.HasPrefix(iface.Name, "en") || ctx.Err() != nil {
		return false
	}
	fd, err := unix.Socket(unix.AF_ROUTE, unix.SOCK_RAW, unix.AF_UNSPEC)
	if err != nil {
		return false
	}
	defer unix.Close(fd)
	unix.CloseOnExec(fd)
	timeout := unix.NsecToTimeval(time.Second.Nanoseconds())
	if unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &timeout) != nil {
		return false
	}
	var request struct {
		header      unix.RtMsghdr
		destination unix.RawSockaddrInet4
	}
	seq := routeSequence.Add(1)
	request.header = unix.RtMsghdr{Msglen: uint16(unsafe.Sizeof(request)), Version: unix.RTM_VERSION, Type: unix.RTM_GET, Addrs: unix.RTA_DST, Seq: seq}
	request.destination.Len = unix.SizeofSockaddrInet4
	request.destination.Family = unix.AF_INET
	copy(request.destination.Addr[:], ip.To4())
	if _, err = unix.Write(fd, unsafe.Slice((*byte)(unsafe.Pointer(&request)), int(unsafe.Sizeof(request)))); err != nil {
		return false
	}
	deadline := time.Now().Add(time.Second)
	var response [2048]byte
	for ctx.Err() == nil && time.Now().Before(deadline) {
		n, err := unix.Read(fd, response[:])
		if err != nil {
			return false
		}
		if n < unix.SizeofRtMsghdr {
			continue
		}
		h := (*unix.RtMsghdr)(unsafe.Pointer(&response[0]))
		if h.Version != unix.RTM_VERSION || h.Type != unix.RTM_GET || h.Pid != int32(os.Getpid()) || h.Seq != seq {
			continue
		}
		return int(h.Msglen) <= n && h.Errno == 0 && int(h.Index) == iface.Index && h.Flags&unix.RTF_UP != 0 && h.Flags&(unix.RTF_GATEWAY|unix.RTF_REJECT|unix.RTF_BLACKHOLE) == 0
	}
	return false
}
