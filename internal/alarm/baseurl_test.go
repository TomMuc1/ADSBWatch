package alarm

import (
	"net"
	"testing"
)

func TestPickIPv4(t *testing.T) {
	for _, c := range []struct {
		in   []string
		want string
	}{
		{[]string{"192.168.1.10"}, "192.168.1.10"},
		{[]string{"127.0.0.1", "169.254.1.1", "203.0.113.7", "10.0.0.5"}, "10.0.0.5"},
		{[]string{"203.0.113.7", "192.168.1.10"}, "192.168.1.10"},
		{[]string{"fe80::1", "169.254.1.1", "203.0.113.7"}, "203.0.113.7"},
		{[]string{"127.0.0.1", "169.254.1.1", "::1", "0.0.0.0"}, ""},
		{nil, ""},
	} {
		var ips []net.IP
		for _, s := range c.in {
			ips = append(ips, net.ParseIP(s))
		}
		if got := pickIPv4(ips); got != c.want {
			t.Errorf("pickIPv4(%v) = %q, want %q", c.in, got, c.want)
		}
	}
}
