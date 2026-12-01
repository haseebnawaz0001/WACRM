package mailer

import (
	"bufio"
	"context"
	"net"
	"strings"
	"testing"

	"github.com/shridarpatil/whatomate/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeSMTP accepts one message and hands back what it received.
func fakeSMTP(t *testing.T) (host string, port int, got <-chan string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	out := make(chan string, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		r := bufio.NewReader(conn)
		write := func(s string) { _, _ = conn.Write([]byte(s + "\r\n")) }
		write("220 fake ESMTP")
		var transcript strings.Builder
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			cmd := strings.ToUpper(strings.TrimSpace(line))
			transcript.WriteString(line)
			switch {
			case strings.HasPrefix(cmd, "EHLO"), strings.HasPrefix(cmd, "HELO"):
				write("250-fake")
				write("250 8BITMIME")
			case strings.HasPrefix(cmd, "DATA"):
				write("354 go ahead")
				for {
					l, err := r.ReadString('\n')
					if err != nil {
						return
					}
					if l == ".\r\n" {
						break
					}
					transcript.WriteString(l)
				}
				write("250 queued")
			case strings.HasPrefix(cmd, "QUIT"):
				write("221 bye")
				out <- transcript.String()
				return
			default:
				write("250 ok")
			}
		}
	}()
	addr := ln.Addr().(*net.TCPAddr)
	return addr.IP.String(), addr.Port, out
}

func TestSend_DeliversAPlainTextMessage(t *testing.T) {
	host, port, got := fakeSMTP(t)
	m := New(config.SMTPConfig{Host: host, Port: port, From: "crm@example.com", FromName: "WA CRM", TLS: "none"})
	require.True(t, m.Enabled())

	require.NoError(t, m.Send(context.Background(), "ada@example.com", "Reset your password", "Open this link:\nhttps://crm.example.com/reset-password?token=abc"))

	transcript := <-got
	assert.Contains(t, transcript, "MAIL FROM:<crm@example.com>")
	assert.Contains(t, transcript, "RCPT TO:<ada@example.com>")
	assert.Contains(t, transcript, "Subject: Reset your password")
	assert.Contains(t, transcript, "https://crm.example.com/reset-password?token=abc\r\n")
	assert.Contains(t, transcript, `From: "WA CRM" <crm@example.com>`)
}

func TestSend_NotConfigured(t *testing.T) {
	m := New(config.SMTPConfig{})
	assert.False(t, m.Enabled())
	assert.ErrorIs(t, m.Send(context.Background(), "a@example.com", "s", "b"), ErrNotConfigured)
}

func TestBuildMessage_RefusesHeaderInjection(t *testing.T) {
	_, err := buildMessage("x", "a@example.com", "b@example.com", "hi\r\nBcc: evil@example.com", "body")
	assert.Error(t, err)
}

func TestSend_RefusesStartTLSWhenTheServerLacksIt(t *testing.T) {
	host, port, _ := fakeSMTP(t)
	m := New(config.SMTPConfig{Host: host, Port: port, From: "crm@example.com", TLS: "starttls"})
	err := m.Send(context.Background(), "ada@example.com", "s", "b")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "STARTTLS")
}
