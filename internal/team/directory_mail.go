package team

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/mail"
	"net/smtp"
	"strconv"
	"strings"
	"time"
)

type mailConfig struct {
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
	From     string `json:"from"`
}

func validMailbox(s string) bool {
	// One plain ASCII mailbox, no comments, groups, display names or headers.
	if len(s) > 254 || strings.Count(s, "@") != 1 || strings.ContainsAny(s, " \r\n\t<>\\\"") || strings.IndexFunc(s, func(r rune) bool { return r < 33 || r > 126 }) >= 0 {
		return false
	}
	addr, err := mail.ParseAddress(s)
	return err == nil && addr.Address == s
}

func (m mailConfig) valid() bool {
	return validMailbox(m.From) && m.Host != "" && !strings.ContainsAny(m.Host, " \r\n\t/") && m.Port > 0 && m.Port <= 65535 && (m.Username == "") == (m.Password == "")
}

func (m mailConfig) deliver(ctx context.Context, recipient, code string) error {
	dial := net.Dialer{Timeout: 5 * time.Second}
	conn, err := dial.DialContext(ctx, "tcp", net.JoinHostPort(m.Host, strconv.Itoa(m.Port)))
	if err != nil {
		return err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if t, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(t)
	}
	return m.write(conn, &tls.Config{ServerName: m.Host, MinVersion: tls.VersionTLS12}, recipient, code)
}

// Fail closed on unencrypted SMTP. No SMTP transcript, recipient or code is
// returned by the HTTP handler, even if the server echoes it in an error.
func (m mailConfig) write(conn net.Conn, security *tls.Config, recipient, code string) error {
	if m.Port == 465 {
		conn = tls.Client(conn, security)
	}
	c, err := smtp.NewClient(conn, m.Host)
	if err != nil {
		return err
	}
	defer c.Close()
	if m.Port != 465 {
		if ok, _ := c.Extension("STARTTLS"); !ok {
			return errors.New("SMTP requires TLS")
		}
		if err := c.StartTLS(security); err != nil {
			return err
		}
	}
	if m.Username != "" {
		if err := c.Auth(smtp.PlainAuth("", m.Username, m.Password, m.Host)); err != nil {
			return err
		}
	}
	if err := c.Mail(m.From); err != nil {
		return err
	}
	if err := c.Rcpt(recipient); err != nil {
		return err
	}
	body, err := c.Data()
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(body, "From: Coder <%s>\r\nTo: <%s>\r\nSubject: Coder sign-in code\r\nDate: %s\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n%s\r\n\r\nThis Coder code expires in 10 minutes. Never share it. Ignore this email if you did not request it.\r\n", m.From, recipient, time.Now().Format(time.RFC1123Z), code); err != nil {
		return err
	}
	if err := body.Close(); err != nil {
		return err
	}
	_ = c.Quit()
	return nil
}
