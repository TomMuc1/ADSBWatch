package sysinfo

import (
	"net"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// Info describes the computer: model, system, name, uptime and local IPv4
// addresses. Missing values are left out. Never MAC, serial number or IPv6.
type Info struct {
	Model    string   `json:"model,omitempty"`
	MemTotal *float64 `json:"mem_total_bytes,omitempty"`
	OS       string   `json:"os,omitempty"`
	Bits     int      `json:"bits,omitempty"` // of the running program
	Kernel   string   `json:"kernel,omitempty"`
	Hostname string   `json:"hostname,omitempty"`
	Uptime   *int64   `json:"uptime_s,omitempty"` // since the computer started
	IPs      []IP     `json:"ips,omitempty"`
}

// IP is a local IPv4 address of a connection, Kind "lan" or "wlan".
type IP struct {
	Kind string `json:"kind"`
	Addr string `json:"addr"`
}

// Iface is a network interface with its addresses.
type Iface struct {
	Name  string
	Addrs []net.IP
}

// static is the part of Info that is read only once.
type static struct {
	model, os, kernel, hostname string
}

const maxText = 100 // longest text taken over from a file

// systemIfaces lists the interfaces of this computer that are up.
func systemIfaces() []Iface {
	list, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []Iface
	for _, i := range list {
		if i.Flags&net.FlagUp == 0 {
			continue
		}
		addrs, err := i.Addrs()
		if err != nil {
			continue
		}
		f := Iface{Name: i.Name}
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok {
				f.Addrs = append(f.Addrs, n.IP)
			}
		}
		out = append(out, f)
	}
	return out
}

// bits returns 32 or 64 for the architecture the program was built for, 0 if unknown.
func bits(arch string) int {
	switch arch {
	case "arm64", "amd64", "riscv64", "ppc64", "ppc64le", "mips64", "mips64le", "loong64", "s390x":
		return 64
	case "arm", "386", "mips", "mipsle":
		return 32
	}
	return 0
}

// info builds the description of the computer. The fixed values are read at
// the first call.
func (r *Reader) info(memTotal *float64) *Info {
	if !r.staticRead {
		r.staticRead = true
		r.static = static{
			model:    r.text("proc/device-tree/model"),
			os:       r.osName(),
			kernel:   r.text("proc/sys/kernel/osrelease"),
			hostname: r.text("proc/sys/kernel/hostname"),
		}
	}
	in := &Info{Model: r.static.model, MemTotal: memTotal, OS: r.static.os, Kernel: r.static.kernel,
		Hostname: r.static.hostname, Uptime: r.uptime(), IPs: r.ips()}
	if in.Model == "" && in.OS == "" && in.Kernel == "" && in.Hostname == "" && in.Uptime == nil && in.IPs == nil {
		return nil // nothing about the computer itself; the memory is in the snapshot anyway
	}
	in.Bits = bits(runtime.GOARCH)
	return in
}

// text reads a file of one line and cleans it up: no null bytes (device tree),
// no control characters, at most maxText characters.
func (r *Reader) text(name string) string {
	s, ok := r.file(name)
	if !ok {
		return ""
	}
	return clean(s)
}

func clean(s string) string {
	s = strings.Map(func(c rune) rune {
		if unicode.IsControl(c) {
			return ' '
		}
		return c
	}, s)
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > maxText {
		s = strings.TrimSpace(string(r[:maxText]))
	}
	return s
}

// osName reads PRETTY_NAME from /etc/os-release, e.g. "Raspbian GNU/Linux 12 (bookworm)".
func (r *Reader) osName() string {
	s, ok := r.file("etc/os-release")
	if !ok {
		return ""
	}
	for _, line := range strings.Split(s, "\n") {
		v, found := strings.CutPrefix(strings.TrimSpace(line), "PRETTY_NAME=")
		if !found {
			continue
		}
		if u, err := strconv.Unquote(v); err == nil {
			v = u
		} else if len(v) >= 2 && v[0] == '\'' && v[len(v)-1] == '\'' {
			v = v[1 : len(v)-1]
		}
		return clean(v)
	}
	return ""
}

// uptime reads the seconds since the computer started from /proc/uptime.
func (r *Reader) uptime() *int64 {
	s, ok := r.file("proc/uptime")
	if !ok {
		return nil
	}
	f := strings.Fields(s)
	if len(f) == 0 {
		return nil
	}
	v, err := strconv.ParseFloat(f[0], 64)
	if err != nil || v < 0 || v > 1e10 {
		return nil
	}
	n := int64(v)
	return &n
}

// ips returns the local IPv4 addresses of the wired and wireless connections,
// wired first. Loopback, link-local and the virtual interfaces are left out.
func (r *Reader) ips() []IP {
	if r.ifaces == nil {
		return nil
	}
	var out []IP
	for _, f := range r.ifaces() {
		kind := ""
		switch {
		case strings.HasPrefix(f.Name, "eth") || strings.HasPrefix(f.Name, "en"):
			kind = "lan"
		case strings.HasPrefix(f.Name, "wlan"):
			kind = "wlan"
		default:
			continue // lo, docker*, veth*, br-*, tunnels …
		}
		for _, a := range f.Addrs {
			v4 := a.To4()
			if v4 == nil || v4.IsLoopback() || v4.IsLinkLocalUnicast() || v4.IsUnspecified() {
				continue
			}
			out = append(out, IP{Kind: kind, Addr: v4.String()})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Kind == "lan" && out[j].Kind != "lan" })
	return out
}
