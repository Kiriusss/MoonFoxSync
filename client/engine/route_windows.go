package engine

import (
	"context"
	"net"
	"unsafe"

	"golang.org/x/sys/windows"
)

var bestIPv4Route = windows.NewLazySystemDLL("iphlpapi.dll").NewProc("GetBestRoute2")

// Query the unconstrained best interface first. GetBestRoute2 takes that
// interface index to return the actual next hop. Dial also binds to the NIC.
func directRoute(ctx context.Context, iface *net.Interface, ip net.IP) bool {
	if ctx.Err() != nil || bestIPv4Route.Find() != nil {
		return false
	}
	var address [4]byte
	copy(address[:], ip.To4())
	var index uint32
	if windows.GetBestInterfaceEx(&windows.SockaddrInet4{Addr: address}, &index) != nil || index != uint32(iface.Index) {
		return false
	}
	var destination, source windows.RawSockaddrInet
	ipv4 := (*windows.RawSockaddrInet4)(unsafe.Pointer(&destination))
	ipv4.Family = windows.AF_INET
	ipv4.Addr = address
	var best windows.MibIpForwardRow2
	rc, _, _ := bestIPv4Route.Call(0, uintptr(index), 0, uintptr(unsafe.Pointer(&destination)), 0, uintptr(unsafe.Pointer(&best)), uintptr(unsafe.Pointer(&source)))
	if rc != 0 || best.InterfaceIndex != uint32(iface.Index) || best.NextHop.Family != windows.AF_INET {
		return false
	}
	hop := (*windows.RawSockaddrInet4)(unsafe.Pointer(&best.NextHop))
	if hop.Addr != ([4]byte{}) {
		return false
	}
	adapter := windows.MibIfRow2{InterfaceIndex: best.InterfaceIndex}
	const hardwareInterface = 1 // MIB_IF_ROW2.InterfaceAndOperStatusFlags.HardwareInterface
	return windows.GetIfEntry2Ex(windows.MibIfEntryNormalWithoutStatistics, &adapter) == nil && adapter.InterfaceAndOperStatusFlags&hardwareInterface != 0
}
