package main

import (
	"net"
	"net/netip"
	"unsafe"

	"golang.org/x/sys/windows"
)

// defaultGateway returns the router this PC reaches the internet through and
// the PC's own address towards it. Not ok behind most VPNs: they have none.
func defaultGateway() (gw, local netip.Addr, ok bool) {
	c, err := net.Dial("udp4", "192.0.2.1:9") // sends nothing; Windows picks the way
	if err != nil {
		return gw, local, false
	}
	local = c.LocalAddr().(*net.UDPAddr).AddrPort().Addr().Unmap()
	c.Close()
	size := uint32(32 << 10)
	for range 3 {
		buf := make([]uint64, size/8+1)
		a := (*windows.IpAdapterAddresses)(unsafe.Pointer(&buf[0]))
		err = windows.GetAdaptersAddresses(windows.AF_INET, windows.GAA_FLAG_INCLUDE_GATEWAYS|windows.GAA_FLAG_SKIP_ANYCAST|
			windows.GAA_FLAG_SKIP_MULTICAST|windows.GAA_FLAG_SKIP_DNS_SERVER, 0, a, &size)
		if err == windows.ERROR_BUFFER_OVERFLOW {
			continue
		}
		if err != nil {
			return gw, local, false
		}
		for ; a != nil; a = a.Next {
			for u := a.FirstUnicastAddress; u != nil; u = u.Next {
				if ip, _ := netip.AddrFromSlice(u.Address.IP()); ip.Unmap() != local {
					continue
				}
				for g := a.FirstGatewayAddress; g != nil; g = g.Next {
					if ip, valid := netip.AddrFromSlice(g.Address.IP()); valid && ip.Unmap().Is4() && ip.Unmap().IsPrivate() {
						return ip.Unmap(), local, true
					}
				}
			}
		}
		return gw, local, false
	}
	return gw, local, false
}
