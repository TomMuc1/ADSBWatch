// Package mailer sends UTF-8 mails via net/smtp (SPEC 7): plain text, or HTML with a text
// alternative and inline images. STARTTLS and implicit TLS, certificates are always verified.
package mailer

import (
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"strconv"
	"strings"
	"time"

	"adsbwatch/internal/i18n"
)

// AuthHint is the key of the hint appended to authentication errors (SPEC 4).
const AuthHint = "err.smtp.auth_hint"

// Settings describes the SMTP account. Security is "none", "starttls" or "tls".
type Settings struct {
	Server   string
	Port     int
	Security string
	User     string
	Password string
	From     string         // plain address or "Name <addr>"
	RootCAs  *x509.CertPool // nil = system roots (tests inject their own)
	Timeout  time.Duration  // whole connection; 0 = 60 s
}

// Image is an inline picture of an HTML mail, referenced as src="cid:<CID>".
type Image struct {
	CID  string // without angle brackets
	Type string // e.g. "image/png"
	Data []byte
}

// Message is one mail. Without HTML it is sent as text/plain; with HTML as
// multipart/alternative: Text, then HTML, the latter in a multipart/related with the
// Images if there are any.
type Message struct {
	Subject string
	Text    string
	HTML    string
	Images  []Image
}

// Rejected is the error of Send when the mail has gone out, but not to these recipients: the server does not take
// mail for them.
type Rejected struct {
	Addresses []string
	Err       error // says so to the user
}

func (r *Rejected) Error() string { return r.Err.Error() }
func (r *Rejected) Unwrap() error { return r.Err }

// Send delivers one mail to all recipients. One that the server rejects is left out (*Rejected). Errors are *i18n.Error (English via Error(),
// translated with i18n.Msg); secrets never appear in them.
func Send(s Settings, to []string, m Message) error {
	if len(to) == 0 {
		return i18n.E("err.smtp.no_recipient")
	}
	from, err := mail.ParseAddress(s.From)
	if err != nil {
		return i18n.E("err.smtp.bad_from")
	}
	var rcpt []string
	for _, r := range to {
		a, err := mail.ParseAddress(r)
		if err != nil {
			return i18n.E("err.smtp.bad_recipient", "address", r)
		}
		rcpt = append(rcpt, a.Address)
	}
	if s.Security == "none" && s.User != "" && s.Server != "localhost" && s.Server != "127.0.0.1" && s.Server != "::1" {
		return i18n.E("err.mail.plain_user") // smtp.PlainAuth refuses it, too
	}
	msg := buildMessage(from, rcpt, m, time.Now())

	timeout := s.Timeout
	if timeout == 0 {
		timeout = 60 * time.Second
	}
	addr := net.JoinHostPort(s.Server, strconv.Itoa(s.Port))
	tlsCfg := &tls.Config{ServerName: s.Server, RootCAs: s.RootCAs, MinVersion: tls.VersionTLS12}

	conn, err := (&net.Dialer{Timeout: timeout}).Dial("tcp", addr)
	if err != nil {
		return i18n.E("err.smtp.connect", "server", addr, "error", shorten(err))
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(timeout))
	if s.Security == "tls" {
		conn = tls.Client(conn, tlsCfg)
	}
	c, err := smtp.NewClient(conn, s.Server)
	if err != nil {
		return i18n.E("err.smtp.not_smtp", "server", addr, "error", shorten(err))
	}
	defer c.Close()
	if s.Security == "starttls" {
		if ok, _ := c.Extension("STARTTLS"); !ok {
			return i18n.E("err.smtp.no_starttls")
		}
		if err := c.StartTLS(tlsCfg); err != nil {
			return i18n.E("err.smtp.starttls", "error", shorten(err))
		}
	}
	if s.User != "" {
		if err := c.Auth(smtp.PlainAuth("", s.User, s.Password, s.Server)); err != nil {
			return authError(err)
		}
	}
	if err := c.Mail(from.Address); err != nil {
		return i18n.E("err.smtp.from_rejected", "error", shorten(err))
	}
	var rejected, why []string
	for _, r := range rcpt {
		if err := c.Rcpt(r); err != nil {
			var answer *textproto.Error
			if !errors.As(err, &answer) { // the connection is gone
				return i18n.E("err.smtp.send", "error", shorten(err))
			}
			rejected, why = append(rejected, r), append(why, shorten(err))
		}
	}
	reject := func() error {
		return i18n.E("err.smtp.recipient_rejected", "address", strings.Join(rejected, ", "), "error", strings.Join(why, "; "))
	}
	if len(rejected) == len(rcpt) {
		return reject()
	}
	w, err := c.Data()
	if err != nil {
		return i18n.E("err.smtp.send", "error", shorten(err))
	}
	if _, err := w.Write(msg); err != nil {
		return i18n.E("err.smtp.send", "error", shorten(err))
	}
	if err := w.Close(); err != nil {
		return i18n.E("err.smtp.not_accepted", "error", shorten(err))
	}
	c.Quit()
	if len(rejected) > 0 {
		return &Rejected{Addresses: rejected, Err: reject()}
	}
	return nil
}

func authError(err error) error {
	var te *textproto.Error
	if errors.As(err, &te) && (te.Code == 530 || te.Code == 534 || te.Code == 535 || te.Code == 538) {
		return i18n.E("err.smtp.auth", "error", fmt.Sprintf("%d %s", te.Code, te.Msg), "hint", i18n.E(AuthHint))
	}
	return i18n.E("err.smtp.auth", "error", shorten(err), "hint", i18n.E(AuthHint))
}

func shorten(err error) string {
	s := strings.Join(strings.Fields(err.Error()), " ")
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return s
}

func clean(s string) string { return strings.NewReplacer("\r", " ", "\n", " ").Replace(s) }

func buildMessage(from *mail.Address, to []string, m Message, now time.Time) []byte {
	var id [8]byte
	rand.Read(id[:])
	domain := "adsbwatch.local"
	if i := strings.LastIndex(from.Address, "@"); i >= 0 {
		domain = from.Address[i+1:]
	}
	var b strings.Builder
	h := func(k, v string) { b.WriteString(k + ": " + clean(v) + "\r\n") }
	h("From", from.String())
	h("To", strings.Join(to, ", "))
	h("Subject", mime.QEncoding.Encode("utf-8", clean(m.Subject)))
	h("Date", now.Format(time.RFC1123Z))
	h("Message-ID", "<"+hex.EncodeToString(id[:])+"@"+domain+">")
	h("MIME-Version", "1.0")
	if m.HTML == "" {
		h("Content-Type", `text/plain; charset="utf-8"`)
		h("Content-Transfer-Encoding", "quoted-printable")
		b.WriteString("\r\n")
		qp := quotedprintable.NewWriter(&b)
		qp.Write([]byte(crlf(m.Text)))
		qp.Close()
		b.WriteString("\r\n")
		return []byte(b.String())
	}

	// multipart/alternative: text first, the preferred HTML (with its images) last (RFC 2046).
	alt := multipart.NewWriter(&b) // random boundary
	b.WriteString("Content-Type: multipart/alternative;\r\n boundary=\"" + alt.Boundary() + "\"\r\n\r\n")
	writePart(alt, "text/plain; charset=\"utf-8\"", nil, []byte(crlf(m.Text)))

	if len(m.Images) == 0 {
		writePart(alt, "text/html; charset=\"utf-8\"", nil, []byte(crlf(m.HTML)))
		alt.Close()
		return []byte(b.String())
	}
	var rel strings.Builder
	relW := multipart.NewWriter(&rel)
	writePart(relW, "text/html; charset=\"utf-8\"", nil, []byte(crlf(m.HTML)))
	for _, img := range m.Images {
		writePart(relW, clean(img.Type), textproto.MIMEHeader{
			"Content-Id":          {"<" + clean(img.CID) + ">"},
			"Content-Disposition": {"inline"},
		}, img.Data)
	}
	relW.Close()
	pw, _ := alt.CreatePart(textproto.MIMEHeader{
		"Content-Type": {"multipart/related; type=\"text/html\";\r\n boundary=\"" + relW.Boundary() + "\""},
	})
	io.WriteString(pw, rel.String())
	alt.Close()
	return []byte(b.String())
}

// writePart adds one base64 part (lines of at most 76 characters).
func writePart(w *multipart.Writer, ctype string, extra textproto.MIMEHeader, data []byte) {
	hdr := textproto.MIMEHeader{"Content-Type": {ctype}, "Content-Transfer-Encoding": {"base64"}}
	for k, v := range extra {
		hdr[k] = v
	}
	pw, _ := w.CreatePart(hdr)
	enc := base64.StdEncoding.EncodeToString(data)
	for len(enc) > 76 {
		io.WriteString(pw, enc[:76]+"\r\n")
		enc = enc[76:]
	}
	io.WriteString(pw, enc+"\r\n")
}

func crlf(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\n", "\r\n")
}
