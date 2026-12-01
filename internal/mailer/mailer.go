// Package mailer sends plain-text email through the optional SMTP server in
// the [smtp] config section. It exists for account mail only (password reset
// and email-change links); with no server configured, callers show the link
// to the admin instead of sending it.
package mailer

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"mime"
	"net"
	"net/mail"
	"net/smtp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/config"
)

// ErrNotConfigured is returned by Send when no SMTP host is set.
var ErrNotConfigured = errors.New("mailer: no SMTP server configured")

// Sender sends one message. The App holds this interface so tests can capture
// mail without a server.
type Sender interface {
	Enabled() bool
	Send(ctx context.Context, to, subject, body string) error
}

// Mailer sends through an SMTP server.
type Mailer struct {
	cfg     config.SMTPConfig
	timeout time.Duration
}

// New returns a mailer for cfg. It is always non-nil; Enabled reports whether
// it can send.
func New(cfg config.SMTPConfig) *Mailer {
	return &Mailer{cfg: cfg, timeout: 30 * time.Second}
}

// Enabled reports whether an SMTP server is configured.
func (m *Mailer) Enabled() bool { return m != nil && m.cfg.Enabled() }

// Send delivers a plain-text message to one recipient.
func (m *Mailer) Send(ctx context.Context, to, subject, body string) error {
	if !m.Enabled() {
		return ErrNotConfigured
	}
	from := m.cfg.From
	if _, err := mail.ParseAddress(from); err != nil {
		return fmt.Errorf("mailer: invalid from address %q: %w", from, err)
	}
	rcpt, err := mail.ParseAddress(to)
	if err != nil {
		return fmt.Errorf("mailer: invalid recipient: %w", err)
	}
	msg, err := buildMessage(m.cfg.FromName, from, rcpt.Address, subject, body)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(ctx, m.timeout)
	defer cancel()
	addr := net.JoinHostPort(m.cfg.Host, strconv.Itoa(m.cfg.Port))
	dialer := &net.Dialer{}
	var conn net.Conn
	if strings.EqualFold(m.cfg.TLS, "tls") {
		conn, err = (&tls.Dialer{NetDialer: dialer, Config: &tls.Config{ServerName: m.cfg.Host, MinVersion: tls.VersionTLS12}}).DialContext(ctx, "tcp", addr)
	} else {
		conn, err = dialer.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return fmt.Errorf("mailer: connect to %s: %w", addr, err)
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	c, err := smtp.NewClient(conn, m.cfg.Host)
	if err != nil {
		_ = conn.Close()
		return fmt.Errorf("mailer: %w", err)
	}
	defer func() { _ = c.Close() }()

	if strings.EqualFold(m.cfg.TLS, "starttls") {
		if ok, _ := c.Extension("STARTTLS"); !ok {
			return errors.New("mailer: the server does not offer STARTTLS; set smtp.tls to \"tls\" or \"none\"")
		}
		if err := c.StartTLS(&tls.Config{ServerName: m.cfg.Host, MinVersion: tls.VersionTLS12}); err != nil {
			return fmt.Errorf("mailer: starttls: %w", err)
		}
	}
	if m.cfg.Username != "" {
		if err := c.Auth(smtp.PlainAuth("", m.cfg.Username, m.cfg.Password, m.cfg.Host)); err != nil {
			return fmt.Errorf("mailer: auth: %w", err)
		}
	}
	if err := c.Mail(from); err != nil {
		return fmt.Errorf("mailer: MAIL FROM: %w", err)
	}
	if err := c.Rcpt(rcpt.Address); err != nil {
		return fmt.Errorf("mailer: RCPT TO: %w", err)
	}
	w, err := c.Data()
	if err != nil {
		return fmt.Errorf("mailer: DATA: %w", err)
	}
	if _, err := w.Write(msg); err != nil {
		return fmt.Errorf("mailer: write: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("mailer: send: %w", err)
	}
	return c.Quit()
}

// buildMessage renders the headers and body. Header values are checked for
// line breaks so nothing a user typed can add a header.
func buildMessage(fromName, from, to, subject, body string) ([]byte, error) {
	for _, v := range []string{fromName, from, to, subject} {
		if strings.ContainsAny(v, "\r\n") {
			return nil, errors.New("mailer: header value contains a line break")
		}
	}
	fromHeader := (&mail.Address{Name: fromName, Address: from}).String()
	var b strings.Builder
	b.WriteString("From: " + fromHeader + "\r\n")
	b.WriteString("To: " + to + "\r\n")
	b.WriteString("Subject: " + mime.QEncoding.Encode("utf-8", subject) + "\r\n")
	b.WriteString("Date: " + time.Now().UTC().Format(time.RFC1123Z) + "\r\n")
	b.WriteString("Message-ID: <" + uuid.NewString() + "@" + domainOf(from) + ">\r\n")
	b.WriteString("MIME-Version: 1.0\r\n")
	b.WriteString("Content-Type: text/plain; charset=utf-8\r\n")
	b.WriteString("Content-Transfer-Encoding: 8bit\r\n\r\n")
	// SMTP lines end in CRLF, and a line holding only "." would end the
	// message early; net/smtp's DATA writer dot-stuffs, so only normalise
	// line endings here.
	b.WriteString(strings.ReplaceAll(strings.ReplaceAll(body, "\r\n", "\n"), "\n", "\r\n"))
	return []byte(b.String()), nil
}

func domainOf(addr string) string {
	if i := strings.LastIndex(addr, "@"); i >= 0 && i < len(addr)-1 {
		return addr[i+1:]
	}
	return "localhost"
}
