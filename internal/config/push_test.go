package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPushTargets(t *testing.T) {
	c := Default()
	if c.Push != nil {
		t.Fatal("targets nobody has entered")
	}
	c.Push = []PushTarget{
		{Name: "A", Enabled: true, Host: "192.168.1.10", Port: 30004},
		{Enabled: true, Host: "2001:db8::1", Port: 1, Reduced: true},
		{Host: "not ready", Port: 0},
		{Enabled: true, Host: "my-host_1.example.com.", Port: 65535},
	}
	if p := c.Validate(); len(p) > 0 {
		t.Fatal(p)
	}
	if got, want := c.PushLine(), "192.168.1.10,30004,beast_out [2001:db8::1],1,beast_reduce_out my-host_1.example.com.,65535,beast_out"; got != want {
		t.Errorf("%q, want %q", got, want)
	}
	for _, h := range []string{"", ".", "-x", "x-", "a..b", "a b", "a;reboot", "a,b", "$(id)", "192.168.1", "192.168.1.256", "010.1.1.1", "[::1]", "::1%eth0", "a:1",
		"ä.example.com", "a\n", strings.Repeat("a", 64), strings.Repeat("a.", 127) + "a"} {
		c.Push = []PushTarget{{Enabled: true, Host: h, Port: 30004}}
		ve := &ValidationError{Problems: c.Validate()}
		if len(ve.Problems) != 1 || ve.Fields()[0] != "push.0.host" {
			t.Errorf("%q: %v %v", h, ve.Problems, ve.Fields())
		}
	}
	good := PushTarget{Enabled: true, Host: "a", Port: 1}
	upper := good
	upper.Host = "A"
	long := PushTarget{Name: strings.Repeat("x", 61)}
	for field, l := range map[string][]PushTarget{"push.1.host": {good, upper}, "push.0.port": {{Enabled: true, Host: "a", Port: 65536}},
		"push.0.name": {long}, "pushadd": {{}, {}, {}, {}, {}, {}}} {
		c.Push = l
		ve := &ValidationError{Problems: c.Validate()}
		if len(ve.Problems) != 1 || ve.Fields()[0] != field {
			t.Errorf("%s: %v %v", field, ve.Problems, ve.Fields())
		}
		c.check(true)
		if p := c.Validate(); len(p) > 0 {
			t.Errorf("%s: still wrong after the repair: %v", field, p)
		}
	}
}

// A backup brings the targets along, but switched off: a second device would send without anybody knowing.
func TestPushTargetsInABackup(t *testing.T) {
	open := func(body string) *Store {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, FileName), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		s, err := Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	const mine = `{"language":"en","push":[{"name":"mine","enabled":true,"host":"a","port":1}]}`
	for name, x := range map[string]struct{ here, backup, want string }{
		"targets":              {`{"language":"en"}`, `{"push":[{"name":"b","enabled":true,"host":"b","port":2,"reduced":true}]}`, "b false b"},
		"others here":          {mine, `{"push":[{"name":"b","enabled":true,"host":"b","port":2}]}`, "b false b"},
		"from before":          {mine, `{"language":"en"}`, "mine true a"},
		"never used there":     {mine, `{"push":null}`, "none"},
		"never used anywhere":  {`{"language":"en"}`, `{"push":null}`, "never"},
		"removed there only":   {`{"language":"en"}`, `{"push":[]}`, "never"},
		"all removed long ago": {mine, `{"push":[]}`, "none"},
	} {
		b, err := open(x.here).Import([]byte(x.backup))
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		got, p := "none", open(string(b)).Get().Push
		if p == nil {
			got = "never"
		} else if len(p) > 0 {
			got = p[0].Name + map[bool]string{true: " true ", false: " false "}[p[0].Enabled] + p[0].Host
		}
		if got != x.want {
			t.Errorf("%s: %s, want %s", name, got, x.want)
		}
	}
}
