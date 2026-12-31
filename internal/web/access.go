package web

// Who may use the service, and under which name (SPEC 1).

import (
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"

	"adsbwatch/internal/i18n"
)

// Only tests change these.
var (
	hostname   = os.Hostname
	interfaces = net.InterfaceAddrs
)

var privateNets = func() []*net.IPNet {
	var out []*net.IPNet
	for _, c := range []string{"127.0.0.0/8", "::1/128", "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "fe80::/10", "fc00::/7"} {
		_, n, _ := net.ParseCIDR(c)
		out = append(out, n)
	}
	return out
}()

// IsPrivate reports whether ip belongs to a loopback or private range.
func IsPrivate(ip net.IP) bool {
	if ip == nil {
		return false
	}
	for _, n := range privateNets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// network64 returns the /64 of an IPv6 address, which is one home network; nil for IPv4.
func network64(ip net.IP) net.IP {
	if ip.To4() != nil {
		return nil
	}
	return ip.Mask(net.CIDRMask(64, 128))
}

// inOwnNetwork reports whether ip is a public IPv6 address of the home network: in the /64 of an address of
// this computer.
func inOwnNetwork(ip net.IP) bool {
	n := network64(ip)
	if n == nil {
		return false
	}
	addrs, err := interfaces()
	if err != nil {
		return false
	}
	for _, a := range addrs {
		if own, ok := a.(*net.IPNet); ok && own.IP.IsGlobalUnicast() && n.Equal(network64(own.IP)) {
			return true
		}
	}
	return false
}

// remoteIP is the address of the device a request comes from, nil if it is unreadable.
func remoteIP(r *http.Request) net.IP {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	host, _, _ = strings.Cut(host, "%") // IPv6 zone (fe80::1%en0)
	return net.ParseIP(host)
}

// localSuffixes end names that exist only in a home network.
var localSuffixes = []string{".local", ".lan", ".home", ".internal", ".home.arpa", ".localdomain", ".fritz.box"}

// hostAllowed reports whether the service answers under this name. A foreign web page can point its own name at
// this computer (DNS rebinding) and would then be allowed everything; an address or a local name it cannot use.
func hostAllowed(host string, own []string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	addr, _, _ := strings.Cut(strings.Trim(host, "[]"), "%")
	if net.ParseIP(addr) != nil {
		return true
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if !strings.Contains(host, ".") { // also localhost
		return true
	}
	for _, s := range localSuffixes {
		if strings.HasSuffix(host, s) {
			return true
		}
	}
	if h, err := hostname(); err == nil {
		own = append([]string{h}, own...)
	}
	for _, n := range own {
		if strings.EqualFold(host, strings.TrimSuffix(n, ".")) {
			return true
		}
	}
	return false
}

// foreignPage reports whether a page of another site has made the request. Browsers say so in Sec-Fetch-Site, but not
// if ours was opened under http://<address>; then the page is known from Origin or Referer. Pages of the home network
// are not foreign, also behind a proxy that changes the name. A foreign page can keep its name back when it only
// reads: that cannot be noticed, but it gets no answer to see.
func foreignPage(r *http.Request, own []string) bool {
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" {
		return site == "cross-site"
	}
	from := r.Header.Get("Origin")
	if from == "" {
		if from = r.Header.Get("Referer"); from == "" {
			return false
		}
	}
	u, err := url.Parse(from)
	if err != nil || u.Host == "" { // also "null"
		return true
	}
	if strings.EqualFold(u.Host, r.Host) {
		return false
	}
	addr, _, _ := strings.Cut(u.Hostname(), "%")
	if ip := net.ParseIP(addr); ip != nil {
		return !IsPrivate(ip)
	}
	return !hostAllowed(u.Host, own)
}

// access answers 403 to devices outside the home network, under foreign names, and to requests of other web
// pages for data. No other page may embed ours.
func (s *Server) access(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Security-Policy", "frame-ancestors 'none'")
		if ip := remoteIP(r); !IsPrivate(ip) && !inOwnNetwork(ip) {
			s.httpError(w, r, http.StatusForbidden, "err.access.network")
			return
		}
		var own []string
		if s.Config != nil {
			own = s.Config.Get().Web.Names
		}
		if !hostAllowed(r.Host, own) {
			s.httpError(w, r, http.StatusForbidden, "err.access.host", "host", r.Host,
				"menu", i18n.E("nav.settings"), "box", i18n.E("settings.web"), "field", i18n.E("settings.web.names"))
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/") && foreignPage(r, own) {
			s.httpError(w, r, http.StatusForbidden, "err.access.cross_site")
			return
		}
		next.ServeHTTP(w, r)
	})
}
