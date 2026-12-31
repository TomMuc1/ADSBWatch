package alarm

import "sync"

// Protocol keeps the newest entries of the alarm log in memory: the pages show them while the `alarms` table cannot be
// read.
type Protocol struct {
	mu  sync.Mutex
	max int
	buf []Entry // oldest first, at most max
}

// NewProtocol keeps the last max entries.
func NewProtocol(max int) *Protocol { return &Protocol{max: max} }

// Add records an entry; safe for concurrent use.
func (p *Protocol) Add(e Entry) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.buf = append(p.buf, e)
	if len(p.buf) > p.max {
		p.buf = p.buf[len(p.buf)-p.max:]
	}
}

// List returns the entries, newest first.
func (p *Protocol) List() []Entry {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]Entry, len(p.buf))
	for i, e := range p.buf {
		out[len(p.buf)-1-i] = e
	}
	return out
}
