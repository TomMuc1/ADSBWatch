// Package ownreceiver is about our own receiver dump1090-aw on this computer (SPEC 12): whether
// it runs, where its data is read from, and the helper that installs and switches it.
package ownreceiver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	folder = "dump1090-fa" // in /run: our receiver writes where dump1090-fa does
	webURL = "http://localhost:8080/data/aircraft.json"
	prefix = "dump1090-aw " // of the version in receiver.json

	maxAge     = 15 * time.Second // of aircraft.json while the receiver runs
	goneAfter  = 10 * time.Second // shorter breaks are restarts, for example for another gain
	checkEvery = 5 * time.Second
	askEvery   = time.Minute // which web address has our files
	askTimeout = 2 * time.Second
)

// NewClient returns an HTTP client that also reads file: addresses. The receiver cannot send it to one.
func NewClient() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.RegisterProtocol("file", http.NewFileTransport(http.Dir("/")))
	return &http.Client{Transport: t, CheckRedirect: func(r *http.Request, via []*http.Request) error {
		if r.URL.Scheme != "http" && r.URL.Scheme != "https" {
			return fmt.Errorf("redirected to a %s: address", r.URL.Scheme)
		}
		if len(via) >= 10 {
			return errors.New("too many redirects")
		}
		return nil
	}}
}

// IsLocalHost reports whether host (name or address, from a URL) is this computer. The host
// of a file: address is empty.
func IsLocalHost(host string) bool {
	return localHost(host, net.InterfaceAddrs)
}

func localHost(host string, addrs func() ([]net.Addr, error)) bool {
	if host == "" || strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	if ip.IsLoopback() {
		return true
	}
	list, err := addrs()
	if err != nil {
		return false
	}
	for _, a := range list {
		if n, ok := a.(*net.IPNet); ok && n.IP.Equal(ip) {
			return true
		}
	}
	return false
}

// IsLocalURL reports whether an address belongs to this computer.
func IsLocalURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && IsLocalHost(u.Hostname())
}

// versionOf returns the version in a receiver.json, "" if there is none.
func versionOf(receiverJSON []byte) string {
	var r struct {
		Version string `json:"version"`
	}
	if json.Unmarshal(receiverJSON, &r) != nil {
		return ""
	}
	return r.Version
}

func isOurs(receiverJSON []byte) bool { return strings.HasPrefix(versionOf(receiverJSON), prefix) }

// Source decides which address aircraft.json is read from: the one of the settings, or our
// receiver directly while it runs on the computer that address belongs to.
type Source struct {
	configured func() string
	changed    func(url string, moved bool)
	dir        string
	web        string
	client     *http.Client
	wake       chan struct{}

	mu       sync.Mutex
	force    bool // ours is given up at once, without waiting for a restart
	url      string
	asked    string // the address of the settings that url was chosen for
	active   bool
	version  string // in receiver.json of the receiver of this computer
	answers  bool   // the address of the settings did answer when it was asked last
	activeAt time.Time
	askedAt  time.Time
}

// NewSource creates a Source and chooses the first address. runDir is /run except in tests,
// configured returns the address of the settings. changed is called by Run when the receiver of this computer has started, gone or become another one; moved says
// whether the address is another one now.
func NewSource(runDir string, configured func() string, changed func(url string, moved bool)) *Source {
	s := &Source{configured: configured, changed: changed, dir: filepath.Join(runDir, folder), web: webURL}
	s.start()
	return s
}

func (s *Source) start() {
	s.client, s.wake, s.force = NewClient(), make(chan struct{}, 1), true
	s.step(context.Background(), time.Now())
}

// URL is the address in use.
func (s *Source) URL() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.url
}

// Ours reports whether our receiver is read, also while it restarts.
func (s *Source) Ours() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active && IsLocalURL(s.url)
}

// WithoutWeb reports whether the file is read and the address of the settings does not answer:
// then nothing on this computer has data about the aircraft.
func (s *Source) WithoutWeb() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.HasPrefix(s.url, "file:") && !s.answers
}

// Refresh checks everything again at once.
func (s *Source) Refresh() {
	s.mu.Lock()
	s.force = true
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Run keeps the address up to date until ctx is cancelled.
func (s *Source) Run(ctx context.Context) {
	t := time.NewTicker(checkEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-s.wake:
		}
		s.step(ctx, time.Now())
	}
}

// step chooses the address again if there is a reason to. Only Run calls it, apart from the start.
func (s *Source) step(ctx context.Context, now time.Time) {
	configured := s.configured()
	active, version := s.running(now)
	s.mu.Lock()
	if active {
		s.activeAt = now
	}
	force := s.force || configured != s.asked
	// Another receiver in its place is no restart.
	resting := s.active && !active && !force && version == "" && now.Sub(s.activeAt) < goneAfter
	ask := force || active != s.active || active && version != s.version || active && now.Sub(s.askedAt) >= askEvery
	s.mu.Unlock()
	if resting || !ask {
		return
	}
	u, answers := configured, true
	if active {
		u, answers = s.choose(ctx, configured)
	}
	if ctx.Err() != nil {
		return
	}
	s.mu.Lock()
	moved, first := u != s.url, s.url == ""
	news := moved || active != s.active || active && version != s.version
	s.url, s.asked, s.active, s.answers, s.version, s.askedAt, s.force = u, configured, active, answers, version, now, false
	s.mu.Unlock()
	if news && !first {
		s.changed(u, moved)
	}
}

// running reports whether our receiver runs on this computer, and the version of the one that does ("" = none):
// its files are there and new.
func (s *Source) running(now time.Time) (ours bool, version string) {
	b, err := os.ReadFile(filepath.Join(s.dir, "receiver.json"))
	if err != nil {
		return false, ""
	}
	fi, err := os.Stat(filepath.Join(s.dir, "aircraft.json"))
	if err != nil {
		return false, ""
	}
	if age := now.Sub(fi.ModTime()); age > maxAge || age < -maxAge {
		return false, ""
	}
	return isOurs(b), versionOf(b)
}

// choose returns where to read our running receiver, and whether the address of the settings
// answers. The web server of dump1090-fa has data about the aircraft next to our files.
func (s *Source) choose(ctx context.Context, configured string) (string, bool) {
	if !IsLocalURL(configured) {
		return configured, true
	}
	ours, answers := s.ask(ctx, configured)
	if ours {
		return configured, true
	}
	if configured != s.web {
		if ours, _ := s.ask(ctx, s.web); ours {
			return s.web, answers
		}
	}
	return (&url.URL{Scheme: "file", Path: filepath.Join(s.dir, "aircraft.json")}).String(), answers
}

// ask fetches receiver.json from next to an aircraft.json.
func (s *Source) ask(ctx context.Context, aircraft string) (ours, answers bool) {
	u, err := url.Parse(aircraft)
	if err != nil {
		return false, false
	}
	u.Path, u.RawPath = path.Join("/", path.Dir(u.Path), "receiver.json"), ""
	ctx, cancel := context.WithTimeout(ctx, askTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return false, false
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return false, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, false
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return err == nil && isOurs(b), err == nil
}
