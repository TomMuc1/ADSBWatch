package update

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net/http"
	"net/url"
	"sync"
	"time"

	"adsbwatch/internal/i18n"
)

// Memory is what is remembered about looking for new versions. File is the last update.json, which is only ever used
// after its signature was checked again.
type Memory struct {
	Asked int64  `json:"asked,omitempty"` // Unix ms, whether there was an answer or not
	Found int64  `json:"found,omitempty"` // when File was loaded
	File  string `json:"file,omitempty"`
}

// Checker looks for new versions: once a day while that is enabled, and when it is asked to. It loads update.json
// and sends nothing about this computer.
type Checker struct {
	Version string         // the running one; one that was built by hand never looks by itself
	Schemas map[string]int // of its databases, see Info
	Enabled func() bool
	URL     string              // of update.json, "" = LatestURL()
	Keys    []ed25519.PublicKey // accepted, nil = Keys()
	Load    func() Memory
	Save    func(Memory)

	once    sync.Once
	first   time.Time     // not before this time after the start
	spread  time.Duration // each day a little later, so that not everybody asks at the same time
	asking  sync.Mutex    // one request at a time
	mu      sync.Mutex
	err     error  // of the last request
	read    string // what info was read from
	info    Info
	infoErr error
}

// Due reports whether it is time to look; it is called every minute.
func (c *Checker) Due(now time.Time) bool {
	c.once.Do(func() {
		c.first = now.Add(time.Duration(5+rand.IntN(55)) * time.Minute)
		c.spread = time.Duration(rand.IntN(120)) * time.Minute
	})
	if !Valid(c.Version) || !c.Enabled() || now.Before(c.first) {
		return false
	}
	age := now.Sub(time.UnixMilli(c.Load().Asked))
	return age < 0 || age >= 24*time.Hour+c.spread
}

// Tick looks for a new version if it is time to.
func (c *Checker) Tick(ctx context.Context, now time.Time) {
	if !c.Due(now) {
		return
	}
	if err := c.Look(ctx, now); err != nil && ctx.Err() == nil {
		log.Printf("update: %v", err)
	}
}

// Look asks for the newest version now.
func (c *Checker) Look(ctx context.Context, now time.Time) error {
	c.asking.Lock()
	defer c.asking.Unlock()
	address := c.URL
	if address == "" {
		address = LatestURL()
	}
	b, err := get(ctx, address)
	if ctx.Err() != nil { // the page was closed or the service ends: that says nothing
		return ctx.Err()
	}
	if err == nil {
		if _, rerr := c.parse(b); rerr != nil {
			log.Printf("update: %v", rerr)
			err = i18n.E("err.update.invalid")
		}
	}
	m := c.Load()
	m.Asked = now.UnixMilli()
	if err == nil {
		m.Found, m.File = m.Asked, string(b)
	}
	c.Save(m)
	c.mu.Lock()
	c.err = err
	c.mu.Unlock()
	return err
}

// State returns when a new version was last looked for successfully (Unix ms, 0 = never) and why the last time failed.
func (c *Checker) State() (found int64, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.Load().Found, c.err
}

// Newer returns the newest version if it is newer than the running one.
func (c *Checker) Newer() (Info, bool) {
	file := c.Load().File
	if file == "" {
		return Info{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.read != file {
		c.read = file
		c.info, c.infoErr = c.parse([]byte(file))
	}
	return c.info, c.infoErr == nil && Newer(c.info.Version, c.Version)
}

func (c *Checker) parse(b []byte) (Info, error) {
	if c.Keys != nil {
		return ReadWith(b, c.Keys...)
	}
	return Read(b)
}

// client never leaves https once it is there.
var client = &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(r *http.Request, via []*http.Request) error {
	r.Header.Del("Referer")
	if len(via) >= 10 {
		return errors.New("too many redirects")
	}
	if via[0].URL.Scheme == "https" && r.URL.Scheme != "https" {
		return errors.New("redirected to an address without https")
	}
	return nil
}}

// get loads a small file.
func get(ctx context.Context, address string) ([]byte, error) {
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	r.Header.Set("User-Agent", "ADSBWatch") // not the version, and nothing about the computer
	resp, err := client.Do(r)
	if err != nil {
		var u *url.Error
		if errors.As(err, &u) {
			err = u.Err // without the address
		}
		return nil, i18n.E("err.update.unreachable", "error", err.Error())
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, i18n.E("err.update.unreachable", "error", fmt.Sprintf("HTTP %d", resp.StatusCode))
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, MaxFile+1))
	if err != nil {
		return nil, i18n.E("err.update.unreachable", "error", err.Error())
	}
	if len(b) > MaxFile {
		return nil, i18n.E("err.update.invalid")
	}
	return b, nil
}
