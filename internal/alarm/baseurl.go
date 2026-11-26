package alarm

import "net"

// LocalIPv4 returns the IPv4 address under which this device can be reached in the home
// network, or "" if there is none. It is looked up on every call because DHCP may change it.
func LocalIPv4() string {
	// Connecting a UDP socket sends no packet; it only selects the interface of the
	// default route. 192.0.2.1 is a documentation address (TEST-NET-1).
	if c, err := net.Dial("udp4", "192.0.2.1:9"); err == nil {
		a, ok := c.LocalAddr().(*net.UDPAddr)
		c.Close()
		if ok {
			if ip := pickIPv4([]net.IP{a.IP}); ip != "" {
				return ip
			}
		}
	}
	return pickIPv4(interfaceIPs())
}

// interfaceIPs lists the addresses of all active non-loopback interfaces.
func interfaceIPs() []net.IP {
	ifs, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []net.IP
	for _, i := range ifs {
		if i.Flags&net.FlagUp == 0 || i.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := i.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok {
				out = append(out, n.IP)
			}
		}
	}
	return out
}

// pickIPv4 chooses the first private (RFC 1918) IPv4 address, otherwise the first other
// usable one. Loopback, link-local (169.254.x.x) and unspecified addresses are never used.
func pickIPv4(addrs []net.IP) string {
	other := ""
	for _, a := range addrs {
		ip := a.To4()
		if ip == nil || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() {
			continue
		}
		if ip.IsPrivate() {
			return ip.String()
		}
		if other == "" {
			other = ip.String()
		}
	}
	return other
}
