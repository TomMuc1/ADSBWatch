package web

import (
	"io"
	"net/http"
	"time"
)

// stallAfter is how long a browser may take without any progress to send or receive a piece of a file. A
// connection that hangs would otherwise block backup, restore and clear until the service ends.
const stallAfter = 2 * time.Minute

// stallChunk is the largest piece written under one deadline.
const stallChunk = 64 << 10

// noStall ends requests whose sending or receiving makes no progress for the time after.
func noStall(after time.Duration, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rc := http.NewResponseController(w)
		if r.Body != nil && r.Body != http.NoBody {
			r.Body = &stallBody{r.Body, rc, after}
		}
		next.ServeHTTP(&stallWriter{w, rc, after}, r)
	})
}

// The errors of the deadlines are ignored: a connection without them (in tests) works all the same.

type stallWriter struct {
	http.ResponseWriter
	rc    *http.ResponseController
	after time.Duration
}

func (w *stallWriter) Write(p []byte) (n int, err error) {
	for {
		piece := p[n:]
		if len(piece) > stallChunk {
			piece = piece[:stallChunk]
		}
		w.rc.SetWriteDeadline(time.Now().Add(w.after))
		k, err := w.ResponseWriter.Write(piece)
		if n += k; err != nil || n >= len(p) {
			return n, err
		}
	}
}

func (w *stallWriter) Flush() {
	w.rc.SetWriteDeadline(time.Now().Add(w.after))
	w.rc.Flush()
}

type stallBody struct {
	io.ReadCloser
	rc    *http.ResponseController
	after time.Duration
}

func (b *stallBody) Read(p []byte) (int, error) {
	b.rc.SetReadDeadline(time.Now().Add(b.after))
	n, err := b.ReadCloser.Read(p)
	if err != nil { // also at the end: the server goes on reading, to notice when the browser leaves
		b.rc.SetReadDeadline(time.Time{})
	}
	return n, err
}
