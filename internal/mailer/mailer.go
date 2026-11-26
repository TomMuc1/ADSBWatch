// Package mailer sends plain-text UTF-8 mails via net/smtp (SPEC 7):
// STARTTLS and implicit TLS, certificates are always verified.
package mailer

import (
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"mime"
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

// Send delivers one mail to all recipients. Errors are *i18n.Error (English via Error(),
// translated with i18n.Msg); secrets never appear in them.
func Send(s Settings, to []string, subject, body string) error {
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
	msg := buildMessage(from, rcpt, subject, body, time.Now())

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
	for _, r := range rcpt {
		if err := c.Rcpt(r); err != nil {
			return i18n.E("err.smtp.recipient_rejected", "address", r, "error", shorten(err))
		}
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

func buildMessage(from *mail.Address, to []string, subject, body string, now time.Time) []byte {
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
	h("Subject", mime.QEncoding.Encode("utf-8", clean(subject)))
	h("Date", now.Format(time.RFC1123Z))
	h("Message-ID", "<"+hex.EncodeToString(id[:])+"@"+domain+">")
	h("MIME-Version", "1.0")
	h("Content-Type", `text/plain; charset="utf-8"`)
	h("Content-Transfer-Encoding", "quoted-printable")
	b.WriteString("\r\n")
	qp := quotedprintable.NewWriter(&b)
	qp.Write([]byte(strings.ReplaceAll(strings.ReplaceAll(body, "\r\n", "\n"), "\n", "\r\n")))
	qp.Close()
	b.WriteString("\r\n")
	return []byte(b.String())
}
