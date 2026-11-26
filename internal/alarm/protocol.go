package alarm

import (
	"bufio"
	"encoding/json"
	"os"
	"sync"
)

// Protocol keeps the alarm log: appended to a file (one JSON object per line) and the
// newest entries in memory. In phase 4 it moves into the `alarms` table.
type Protocol struct {
	mu   sync.Mutex
	path string
	max  int
	buf  []Entry // oldest first, at most max
}

// OpenProtocol loads the last max entries of path (a missing file is fine) and shrinks an
// oversized file. path == "" keeps everything in memory only.
func OpenProtocol(path string, max int) (*Protocol, error) {
	p := &Protocol{path: path, max: max}
	if path == "" {
		return p, nil
	}
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return p, nil
		}
		return nil, err
	}
	defer f.Close()
	total := 0
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		var e Entry
		if json.Unmarshal(sc.Bytes(), &e) != nil {
			continue // skip damaged lines
		}
		total++
		p.buf = append(p.buf, e)
		if len(p.buf) > max {
			p.buf = p.buf[1:]
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if total > 2*max {
		p.rewrite()
	}
	return p, nil
}

// Add records an entry; safe for concurrent use. File errors are ignored (the memory copy stays).
func (p *Protocol) Add(e Entry) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.buf = append(p.buf, e)
	if len(p.buf) > p.max {
		p.buf = p.buf[len(p.buf)-p.max:]
	}
	if p.path == "" {
		return
	}
	f, err := os.OpenFile(p.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	b, _ := json.Marshal(e)
	f.Write(append(b, '\n'))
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

func (p *Protocol) rewrite() {
	tmp := p.path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	w := bufio.NewWriter(f)
	for _, e := range p.buf {
		b, _ := json.Marshal(e)
		w.Write(append(b, '\n'))
	}
	if w.Flush() != nil || f.Close() != nil {
		os.Remove(tmp)
		return
	}
	os.Rename(tmp, p.path)
}
