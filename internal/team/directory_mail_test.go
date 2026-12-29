package team

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Run the real SMTP client against a local server. In particular, a server
// advertising AUTH without STARTTLS must receive neither a password nor mail.
func TestDirectoryMailTransport(t *testing.T) {
	cert := httptest.NewTLSServer(nil)
	cert.Close()
	trust := x509.NewCertPool()
	trust.AddCert(cert.Certificate())
	client := &tls.Config{RootCAs: trust, ServerName: "127.0.0.1", MinVersion: tls.VersionTLS12}
	server := &tls.Config{Certificates: cert.TLS.Certificates, MinVersion: tls.VersionTLS12}
	for _, mode := range []string{"starttls", "implicit", "plaintext"} {
		t.Run(mode, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			c, err := net.Dial("tcp", ln.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			conn, err := ln.Accept()
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			deadline := time.Now().Add(5 * time.Second)
			_ = c.SetDeadline(deadline)
			_ = conn.SetDeadline(deadline)
			m := mailConfig{Host: "127.0.0.1", Port: 587, Username: "tester", Password: "fixture", From: "login@example.test"}
			if mode == "implicit" {
				m.Port = 465
				conn = tls.Server(conn, server)
			}
			result := make(chan error, 1)
			go func() {
				result <- m.write(c, client, "member@example.test", "01234567")
				_ = c.Close()
			}()
			in := bufio.NewReader(conn)
			say := func(s string) {
				t.Helper()
				if _, err := fmt.Fprint(conn, s+"\r\n"); err != nil {
					t.Fatal(err)
				}
			}
			expect := func(prefix string) {
				t.Helper()
				line, err := in.ReadString('\n')
				if err != nil || !strings.HasPrefix(line, prefix) {
					t.Fatalf("expected %s, read error %v", prefix, err)
				}
			}
			say("220 mail.example.test ready")
			expect("EHLO ")
			if mode == "plaintext" {
				say("250-mail.example.test\r\n250 AUTH PLAIN")
				if line, err := in.ReadString('\n'); err == nil || line != "" {
					t.Fatal("client sent credentials without TLS")
				}
				if <-result == nil {
					t.Fatal("plaintext SMTP accepted")
				}
				return
			}
			if mode == "starttls" {
				say("250-mail.example.test\r\n250 STARTTLS")
				expect("STARTTLS")
				say("220 Go ahead")
				conn = tls.Server(conn, server)
				in = bufio.NewReader(conn)
				expect("EHLO ")
			}
			say("250-mail.example.test\r\n250 AUTH PLAIN")
			expect("AUTH PLAIN ")
			say("235 Authenticated")
			expect("MAIL FROM:<login@example.test>")
			say("250 OK")
			expect("RCPT TO:<member@example.test>")
			say("250 OK")
			expect("DATA")
			say("354 Send mail")
			var body strings.Builder
			for {
				line, err := in.ReadString('\n')
				if err != nil {
					t.Fatal(err)
				}
				if line == ".\r\n" {
					break
				}
				body.WriteString(line)
			}
			if !strings.Contains(body.String(), "\r\n\r\n01234567\r\n") || strings.Contains(body.String(), m.Password) {
				t.Fatal("unexpected sign-in mail")
			}
			say("250 Accepted")
			expect("QUIT")
			say("221 Goodbye")
			if err := <-result; err != nil {
				t.Fatal(err)
			}
		})
	}
}
