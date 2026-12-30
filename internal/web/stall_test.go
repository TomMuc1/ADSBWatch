package web

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func stallServer(t *testing.T, h http.HandlerFunc) net.Conn {
	srv := httptest.NewServer(noStall(200*time.Millisecond, h))
	t.Cleanup(srv.Close)
	c, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func ended(t *testing.T, done chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("still waiting")
		return nil
	}
}

func TestUploadThatHangsEnds(t *testing.T) {
	done := make(chan error, 1)
	c := stallServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, err := io.Copy(io.Discard, r.Body)
		done <- err
	})
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 1000\r\n\r\nhalf of it")
	if err := ended(t, done); err == nil {
		t.Error("no error")
	}
}

func TestDownloadThatHangsEnds(t *testing.T) {
	done := make(chan error, 1)
	c := stallServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, err := w.Write(make([]byte, 100<<20)) // far more than the network holds
		done <- err
	})
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	if err := ended(t, done); err == nil {
		t.Error("no error")
	}
}

// Slow is not hanging, and what takes its time on this side (a backup being made, the live stream) is not ended.
func TestSlowConnectionsGoOn(t *testing.T) {
	done := make(chan error, 1)
	c := stallServer(t, func(w http.ResponseWriter, r *http.Request) {
		n, err := io.Copy(io.Discard, r.Body)
		if err == nil && n != 10 {
			err = fmt.Errorf("%d bytes", n)
		}
		time.Sleep(500 * time.Millisecond)
		if err == nil {
			err = r.Context().Err()
		}
		fmt.Fprint(w, "one")
		w.(http.Flusher).Flush()
		time.Sleep(500 * time.Millisecond)
		fmt.Fprint(w, "two")
		done <- err
	})
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 10\r\n\r\n")
	for i := 0; i < 10; i++ {
		time.Sleep(50 * time.Millisecond)
		c.Write([]byte("x"))
	}
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil || string(body) != "onetwo" {
		t.Errorf("%q, %v", body, err)
	}
	if err := ended(t, done); err != nil {
		t.Error(err)
	}
}
