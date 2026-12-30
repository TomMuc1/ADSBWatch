package mailer

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"errors"
	"io"
	"math/big"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"strings"
	"testing"
	"time"
)

func testCert(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "localhost"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		DNSNames: []string{"localhost"}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IsCA: true, BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, pool
}

type fakeServer struct {
	addr     string
	port     int
	authUser string
	authPass string
	starttls bool
	implicit bool
	cert     tls.Certificate
	reject   string // recipients containing this are rejected
	gotFrom  string
	gotRcpt  []string
	gotData  string
	gotAuth  bool
	done     chan struct{}
}

func startFake(t *testing.T, f *fakeServer) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if f.implicit {
		l = tls.NewListener(l, &tls.Config{Certificates: []tls.Certificate{f.cert}})
	}
	f.port = l.Addr().(*net.TCPAddr).Port
	f.done = make(chan struct{})
	go func() {
		defer close(f.done)
		defer l.Close()
		c, err := l.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		c.SetDeadline(time.Now().Add(10 * time.Second))
		f.serve(c)
	}()
}

func (f *fakeServer) serve(c net.Conn) {
	r := bufio.NewReader(c)
	w := func(s string) { io.WriteString(c, s+"\r\n") }
	w("220 fake ESMTP")
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		up := strings.ToUpper(line)
		switch {
		case strings.HasPrefix(up, "EHLO"):
			w("250-fake")
			if f.starttls {
				if _, ok := c.(*tls.Conn); !ok {
					w("250-STARTTLS")
				}
			}
			w("250 AUTH PLAIN")
		case up == "STARTTLS":
			w("220 go ahead")
			tc := tls.Server(c, &tls.Config{Certificates: []tls.Certificate{f.cert}})
			if tc.Handshake() != nil {
				return
			}
			c = tc
			r = bufio.NewReader(c)
			w = func(s string) { io.WriteString(c, s+"\r\n") }
		case strings.HasPrefix(up, "AUTH PLAIN"):
			raw, _ := base64.StdEncoding.DecodeString(strings.TrimSpace(line[len("AUTH PLAIN"):]))
			parts := strings.Split(string(raw), "\x00")
			if len(parts) == 3 && parts[1] == f.authUser && parts[2] == f.authPass {
				f.gotAuth = true
				w("235 ok")
			} else {
				w("535 5.7.8 Authentication credentials invalid")
			}
		case strings.HasPrefix(up, "MAIL FROM:"):
			f.gotFrom = line[len("MAIL FROM:"):]
			w("250 ok")
		case strings.HasPrefix(up, "RCPT TO:") && f.reject != "" && strings.Contains(line, f.reject):
			w("550 no such user")
		case strings.HasPrefix(up, "RCPT TO:"):
			f.gotRcpt = append(f.gotRcpt, line[len("RCPT TO:"):])
			w("250 ok")
		case up == "DATA":
			w("354 go")
			var sb strings.Builder
			for {
				l, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if l == ".\r\n" {
					break
				}
				sb.WriteString(l)
			}
			f.gotData = sb.String()
			w("250 queued")
		case up == "QUIT":
			w("221 bye")
			return
		default:
			w("502 unknown")
		}
	}
}

func baseSettings(f *fakeServer, sec string, pool *x509.CertPool) Settings {
	return Settings{Server: "127.0.0.1", Port: f.port, Security: sec, User: "u", Password: "pw",
		From: "ADSB <adsb@example.org>", RootCAs: pool, Timeout: 5 * time.Second}
}

func checkMail(t *testing.T, f *fakeServer) {
	t.Helper()
	<-f.done
	if !f.gotAuth {
		t.Error("no successful AUTH")
	}
	if !strings.Contains(f.gotFrom, "adsb@example.org") || len(f.gotRcpt) != 2 {
		t.Errorf("envelope: from=%q rcpt=%v", f.gotFrom, f.gotRcpt)
	}
	m, err := mail.ReadMessage(strings.NewReader(f.gotData))
	if err != nil {
		t.Fatal(err)
	}
	subj, _ := new(mime.WordDecoder).DecodeHeader(m.Header.Get("Subject"))
	if subj != "ADS-B Alarm: DLH123 – 850 m, 2,3 km" {
		t.Errorf("subject %q", subj)
	}
	body, _ := io.ReadAll(quotedprintable.NewReader(m.Body))
	if !strings.Contains(string(body), "Grüße, Zeile 2\r\n") {
		t.Errorf("body %q", body)
	}
	if m.Header.Get("Message-ID") == "" || m.Header.Get("Date") == "" {
		t.Error("missing headers")
	}
}

var rcpts = []string{"a@example.org", "B <b@example.org>"}

const subj = "ADS-B Alarm: DLH123 – 850 m, 2,3 km"
const body = "Grüße, Zeile 2\n"

func TestSendPlain(t *testing.T) {
	f := &fakeServer{authUser: "u", authPass: "pw"}
	startFake(t, f)
	if err := Send(baseSettings(f, "none", nil), rcpts, Message{Subject: subj, Text: body}); err != nil {
		t.Fatal(err)
	}
	checkMail(t, f)
}

func TestSendSTARTTLS(t *testing.T) {
	cert, pool := testCert(t)
	f := &fakeServer{authUser: "u", authPass: "pw", starttls: true, cert: cert}
	startFake(t, f)
	if err := Send(baseSettings(f, "starttls", pool), rcpts, Message{Subject: subj, Text: body}); err != nil {
		t.Fatal(err)
	}
	checkMail(t, f)
}

func TestSendImplicitTLS(t *testing.T) {
	cert, pool := testCert(t)
	f := &fakeServer{authUser: "u", authPass: "pw", implicit: true, cert: cert}
	startFake(t, f)
	if err := Send(baseSettings(f, "tls", pool), rcpts, Message{Subject: subj, Text: body}); err != nil {
		t.Fatal(err)
	}
	checkMail(t, f)
}

func TestCertificateIsVerified(t *testing.T) {
	cert, _ := testCert(t)
	f := &fakeServer{authUser: "u", authPass: "pw", starttls: true, cert: cert}
	startFake(t, f)
	// Default system roots do not know the self-signed test certificate.
	err := Send(baseSettings(f, "starttls", nil), rcpts, Message{Subject: subj, Text: body})
	if err == nil || !strings.Contains(err.Error(), "STARTTLS") {
		t.Fatalf("expected TLS failure, got %v", err)
	}
	if f.gotAuth || f.gotData != "" {
		t.Error("credentials or data sent over unverified connection")
	}
}

func TestAuthErrorHasHint(t *testing.T) {
	f := &fakeServer{authUser: "u", authPass: "richtig"}
	startFake(t, f)
	s := baseSettings(f, "none", nil)
	s.Password = "falsch"
	err := Send(s, rcpts, Message{Subject: subj, Text: body})
	if err == nil || !strings.Contains(err.Error(), "external access") || !strings.Contains(err.Error(), "535") {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), "falsch") {
		t.Error("password in error message")
	}
}

func TestStartTLSMissing(t *testing.T) {
	f := &fakeServer{authUser: "u", authPass: "pw"} // offers no STARTTLS
	startFake(t, f)
	err := Send(baseSettings(f, "starttls", nil), rcpts, Message{Subject: subj, Text: body})
	if err == nil || !strings.Contains(err.Error(), "does not offer STARTTLS") {
		t.Fatalf("err = %v", err)
	}
}

func TestInputValidationAndHeaderInjection(t *testing.T) {
	s := Settings{Server: "127.0.0.1", Port: 1, From: "nonsense"}
	if err := Send(s, rcpts, Message{Subject: "x", Text: "y"}); err == nil || !strings.Contains(err.Error(), "sender") {
		t.Errorf("from: %v", err)
	}
	s.From = "a@b.de"
	if err := Send(s, nil, Message{Subject: "x", Text: "y"}); err == nil {
		t.Error("no recipients accepted")
	}
	if err := Send(s, []string{"kaputt"}, Message{Subject: "x", Text: "y"}); err == nil || !strings.Contains(err.Error(), "kaputt") {
		t.Errorf("rcpt: %v", err)
	}
	from, _ := mail.ParseAddress("a@b.de")
	msg := string(buildMessage(from, []string{"c@d.de"}, Message{Subject: "Hallo\r\nBcc: evil@x.de", Text: "t"}, time.Now()))
	if strings.Contains(msg, "\r\nBcc:") {
		t.Error("header injection possible")
	}
}

func TestConnectionRefused(t *testing.T) {
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	err := Send(Settings{Server: "127.0.0.1", Port: port, From: "a@b.de", Timeout: time.Second}, []string{"c@d.de"}, Message{Subject: "x", Text: "y"})
	if err == nil || !strings.Contains(err.Error(), "Connection to") {
		t.Errorf("err = %v", err)
	}
}

func TestHTMLMessageStructure(t *testing.T) {
	from, _ := mail.ParseAddress("ADSB <adsb@example.org>")
	png := make([]byte, 300) // long enough for several base64 lines
	for i := range png {
		png[i] = byte(i)
	}
	msg := buildMessage(from, []string{"c@d.de"}, Message{
		Subject: "Wochenübersicht",
		Text:    "Grüße\nZeile 2\n",
		HTML:    `<p>Grüße</p><img src="cid:icon@adsbwatch">`,
		Images:  []Image{{CID: "icon@adsbwatch", Type: "image/png", Data: png}},
	}, time.Now())
	for _, line := range strings.Split(string(msg), "\r\n") {
		if len(line) > 78 {
			t.Errorf("line too long (%d): %q", len(line), line)
		}
	}
	m, err := mail.ReadMessage(strings.NewReader(string(msg)))
	if err != nil {
		t.Fatal(err)
	}
	mt, params, err := mime.ParseMediaType(m.Header.Get("Content-Type"))
	if err != nil || mt != "multipart/alternative" || params["boundary"] == "" {
		t.Fatalf("top: %q %v %v", mt, params, err)
	}
	alt := multipart.NewReader(m.Body, params["boundary"])
	part := func(r *multipart.Reader) (*multipart.Part, string, map[string]string, []byte) {
		t.Helper()
		p, err := r.NextPart()
		if err != nil {
			t.Fatal(err)
		}
		ct, ps, _ := mime.ParseMediaType(p.Header.Get("Content-Type"))
		var data []byte
		if p.Header.Get("Content-Transfer-Encoding") == "base64" {
			data, err = io.ReadAll(base64.NewDecoder(base64.StdEncoding, p))
		} else {
			data, err = io.ReadAll(p)
		}
		if err != nil {
			t.Fatal(err)
		}
		return p, ct, ps, data
	}

	_, ct, ps, data := part(alt)
	if ct != "text/plain" || ps["charset"] != "utf-8" || string(data) != "Grüße\r\nZeile 2\r\n" {
		t.Errorf("text part: %q %v %q", ct, ps, data)
	}
	_, ct, ps, data = part(alt)
	if ct != "multipart/related" || ps["boundary"] == "" || ps["boundary"] == params["boundary"] {
		t.Fatalf("related part: %q %v", ct, ps)
	}
	rel := multipart.NewReader(strings.NewReader(string(data)), ps["boundary"])
	_, ct, ps, html := part(rel)
	if ct != "text/html" || ps["charset"] != "utf-8" || !strings.Contains(string(html), "<p>Grüße</p>") {
		t.Errorf("html part: %q %v %q", ct, ps, html)
	}
	p, ct, _, img := part(rel)
	cid := strings.Trim(p.Header.Get("Content-ID"), "<>")
	if ct != "image/png" || string(img) != string(png) || !strings.HasPrefix(p.Header.Get("Content-Disposition"), "inline") {
		t.Errorf("image part: %q %v", ct, p.Header)
	}
	if !strings.Contains(string(html), `src="cid:`+cid+`"`) {
		t.Errorf("cid %q not referenced in html", cid)
	}
	if _, err := rel.NextPart(); err != io.EOF {
		t.Errorf("extra related part: %v", err)
	}
	if _, err := alt.NextPart(); err != io.EOF {
		t.Errorf("extra alternative part: %v", err)
	}
}

// Without pictures the HTML part sits directly in multipart/alternative.
func TestHTMLWithoutImages(t *testing.T) {
	from, _ := mail.ParseAddress("a@example.com")
	msg := buildMessage(from, []string{"c@example.com"}, Message{Subject: "s", Text: "t", HTML: "<p>h</p>"}, time.Now())
	m, err := mail.ReadMessage(strings.NewReader(string(msg)))
	if err != nil {
		t.Fatal(err)
	}
	mt, params, _ := mime.ParseMediaType(m.Header.Get("Content-Type"))
	if mt != "multipart/alternative" || strings.Contains(string(msg), "multipart/related") {
		t.Fatalf("top: %q", mt)
	}
	alt := multipart.NewReader(m.Body, params["boundary"])
	for _, want := range []string{"text/plain", "text/html"} {
		p, err := alt.NextPart()
		if err != nil {
			t.Fatal(err)
		}
		if ct, _, _ := mime.ParseMediaType(p.Header.Get("Content-Type")); ct != want {
			t.Errorf("part %q, want %q", ct, want)
		}
	}
	if _, err := alt.NextPart(); err != io.EOF {
		t.Errorf("extra part: %v", err)
	}
}

func TestRandomBoundaries(t *testing.T) {
	from, _ := mail.ParseAddress("a@b.de")
	m := Message{Subject: "s", Text: "t", HTML: "<p>t</p>"}
	a := buildMessage(from, []string{"c@d.de"}, m, time.Now())
	b := buildMessage(from, []string{"c@d.de"}, m, time.Now())
	get := func(msg []byte) string {
		mm, _ := mail.ReadMessage(strings.NewReader(string(msg)))
		_, ps, _ := mime.ParseMediaType(mm.Header.Get("Content-Type"))
		return ps["boundary"]
	}
	if get(a) == "" || get(a) == get(b) {
		t.Errorf("boundaries %q %q", get(a), get(b))
	}
}

// A rejected recipient does not keep the mail from the others.
func TestRejectedRecipient(t *testing.T) {
	send := func(reject string) (*fakeServer, error) {
		f := &fakeServer{authUser: "u", authPass: "pw", reject: reject}
		startFake(t, f)
		err := Send(baseSettings(f, "none", nil), append([]string{"c@example.net"}, rcpts...), Message{Subject: subj, Text: body})
		<-f.done
		return f, err
	}
	f, err := send("example.net")
	var part *Rejected
	if !errors.As(err, &part) || strings.Join(part.Addresses, ",") != "c@example.net" || !strings.Contains(err.Error(), "c@example.net") ||
		!strings.Contains(err.Error(), "550") || len(f.gotRcpt) != 2 || f.gotData == "" {
		t.Errorf("one rejected: %v, sent to %v", err, f.gotRcpt)
	}
	f, err = send("example.org")
	if !errors.As(err, &part) || strings.Join(part.Addresses, ",") != "a@example.org,b@example.org" || f.gotData == "" {
		t.Errorf("two rejected: %v", err)
	}
	f, err = send("example")
	part = nil
	if err == nil || errors.As(err, &part) || !strings.Contains(err.Error(), "c@example.net") || f.gotData != "" {
		t.Errorf("all rejected: %v", err)
	}
}
