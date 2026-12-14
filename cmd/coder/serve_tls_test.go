package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/threads3/coder/internal/t3"
)

type testCertificateAuthority struct {
	certificate *x509.Certificate
	key         ed25519.PrivateKey
	pem         []byte
}

func newTestCertificateAuthority(t *testing.T, dir, name string) testCertificateAuthority {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := x509.Certificate{
		SerialNumber:          testCertificateSerial(t),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, public, private)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if err := os.WriteFile(filepath.Join(dir, name+"-ca.pem"), pemBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	return testCertificateAuthority{certificate: certificate, key: private, pem: pemBytes}
}

func testCertificateSerial(t *testing.T) *big.Int {
	t.Helper()
	limit := new(big.Int).Lsh(big.NewInt(1), 120)
	serial, err := rand.Int(rand.Reader, limit)
	if err != nil {
		t.Fatal(err)
	}
	return serial
}

func issueTestCertificate(t *testing.T, ca testCertificateAuthority, dir, name string, client bool) (certPath, keyPath string) {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	usage := x509.ExtKeyUsageServerAuth
	if client {
		usage = x509.ExtKeyUsageClientAuth
	}
	template := x509.Certificate{
		SerialNumber: testCertificateSerial(t),
		Subject:      pkix.Name{CommonName: name},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{usage},
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, &template, ca.certificate, public, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	certPath = filepath.Join(dir, name+".pem")
	keyPath = filepath.Join(dir, name+"-key.pem")
	certPEM := append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), ca.pem...)
	keyDER, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	if err := os.WriteFile(certPath, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	return certPath, keyPath
}

func testTLSClient(t *testing.T, caPEM []byte, clientCert, clientKey string) *http.Client {
	t.Helper()
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		t.Fatal("test CA PEM did not parse")
	}
	config := &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	if clientCert != "" {
		certificate, err := tls.LoadX509KeyPair(clientCert, clientKey)
		if err != nil {
			t.Fatal(err)
		}
		config.Certificates = []tls.Certificate{certificate}
	}
	return &http.Client{Transport: &http.Transport{TLSClientConfig: config}, Timeout: 3 * time.Second}
}

func TestValidateServiceListenConfig(t *testing.T) {
	for _, addr := range []string{"127.0.0.1:7788", "[::1]:7788", "localhost:7788"} {
		if err := validateServiceListenConfig(addr, "", "", ""); err != nil {
			t.Errorf("plaintext loopback %s: %v", addr, err)
		}
	}
	for _, addr := range []string{":7788", "0.0.0.0:7788", "192.168.1.10:7788"} {
		if err := validateServiceListenConfig(addr, "", "", ""); err == nil {
			t.Errorf("plaintext non-loopback %s unexpectedly accepted", addr)
		}
	}
	if err := validateServiceListenConfig("127.0.0.1:7788", "cert.pem", "", ""); err == nil || !strings.Contains(err.Error(), "both") {
		t.Fatalf("missing key err %v", err)
	}
	if err := validateServiceListenConfig("127.0.0.1:7788", "", "key.pem", ""); err == nil || !strings.Contains(err.Error(), "both") {
		t.Fatalf("missing cert err %v", err)
	}
	if err := validateServiceListenConfig("127.0.0.1:7788", "", "", "ca.pem"); err == nil || !strings.Contains(err.Error(), "requires TLS") {
		t.Fatalf("client CA without TLS err %v", err)
	}
	for _, addr := range []string{"127.0.0.1:7788", ":7788", "0.0.0.0:7788", "192.168.1.10:7788"} {
		if err := validateServiceListenConfig(addr, "cert.pem", "key.pem", ""); err != nil {
			t.Errorf("TLS listener %s: %v", addr, err)
		}
	}
}

func TestLoadServiceTLSConfigValidation(t *testing.T) {
	dir := coderTestRoot(t)
	ca := newTestCertificateAuthority(t, dir, "coder-test-ca")
	serverCert, serverKey := issueTestCertificate(t, ca, dir, "server", false)
	caFile := filepath.Join(dir, "coder-test-ca-ca.pem")

	if _, err := loadServiceTLSConfig("", "", caFile, nil); err == nil || !strings.Contains(err.Error(), "requires TLS") {
		t.Fatalf("client CA without TLS load err %v", err)
	}

	config, err := loadServiceTLSConfig(serverCert, serverKey, caFile, nil)
	if err != nil {
		t.Fatal(err)
	}
	if config == nil || len(config.Certificates) != 1 || config.ClientAuth != tls.RequireAndVerifyClientCert || config.ClientCAs == nil {
		t.Fatalf("TLS config %+v", config)
	}
	if config.MinVersion != tls.VersionTLS12 {
		t.Fatalf("TLS min version %x", config.MinVersion)
	}
	withoutClientCA, err := loadServiceTLSConfig(serverCert, serverKey, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if withoutClientCA.ClientAuth != tls.NoClientCert || withoutClientCA.ClientCAs != nil {
		t.Fatalf("TLS without client CA auth=%v CAs=%v", withoutClientCA.ClientAuth, withoutClientCA.ClientCAs)
	}

	if err := os.Chmod(caFile, 0o660); err != nil {
		t.Fatal(err)
	}
	if _, err := loadServiceTLSConfig(serverCert, serverKey, caFile, nil); err == nil || !strings.Contains(err.Error(), "writable by group/other") {
		t.Fatalf("group-writable CA err %v", err)
	}
	if err := os.Chmod(caFile, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(serverKey, 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := loadServiceTLSConfig(serverCert, serverKey, "", nil); err == nil || !strings.Contains(err.Error(), "group/other") {
		t.Fatalf("group-readable key err %v", err)
	}
	if err := os.Chmod(serverKey, 0o600); err != nil {
		t.Fatal(err)
	}

	workdir := coderTestRoot(t)
	insideKey := filepath.Join(workdir, "service-key.pem")
	rawKey, err := os.ReadFile(serverKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(insideKey, rawKey, 0o600); err != nil {
		t.Fatal(err)
	}
	workspaces := []t3.ServiceWorkspace{{Name: "task-tls", Config: t3.Config{Workdir: workdir}}}
	if _, err := loadServiceTLSConfig(serverCert, insideKey, "", workspaces); err == nil || !strings.Contains(err.Error(), "must not be inside") {
		t.Fatalf("workspace key err %v", err)
	}
	insideCA := filepath.Join(workdir, "client-ca.pem")
	rawCA, err := os.ReadFile(caFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(insideCA, rawCA, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadServiceTLSConfig(serverCert, serverKey, insideCA, workspaces); err == nil || !strings.Contains(err.Error(), "must not be inside") {
		t.Fatalf("workspace client CA err %v", err)
	}

	badCA := filepath.Join(dir, "bad-ca.pem")
	if err := os.WriteFile(badCA, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadServiceTLSConfig(serverCert, serverKey, badCA, nil); err == nil || !strings.Contains(err.Error(), "PEM certificate") {
		t.Fatalf("bad CA err %v", err)
	}
}

func TestServeCommandTLSAndClientCertificates(t *testing.T) {
	state := coderTestRoot(t)
	t.Setenv("CODER_HOME", state)
	certDir := coderTestRoot(t)
	ca := newTestCertificateAuthority(t, certDir, "coder-test-root")
	serverCert, serverKey := issueTestCertificate(t, ca, certDir, "server", false)
	clientCert, clientKey := issueTestCertificate(t, ca, certDir, "operator-client", true)
	caFile := filepath.Join(certDir, "coder-test-root-ca.pem")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var stdout lockedBuffer
	var stderr lockedBuffer
	done := make(chan int, 1)
	go func() {
		done <- serveCommand(ctx, []string{
			"--addr", "127.0.0.1:0", "--workers", "0",
			"--tls-cert-file", serverCert, "--tls-key-file", serverKey, "--tls-client-ca-file", caFile,
		}, &stdout, &stderr)
	}()

	var serviceURL string
	deadline := time.Now().Add(5 * time.Second)
	for serviceURL == "" {
		select {
		case code := <-done:
			t.Fatalf("service exited before TLS startup: code=%d stderr=%q", code, stderr.String())
		default:
		}
		line := stderr.String()
		if strings.Contains(line, "coder service listening on https://") {
			start := strings.Index(line, "https://")
			end := strings.IndexAny(line[start:], " (")
			if end > 0 {
				serviceURL = line[start : start+end]
			}
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("TLS service did not report startup: %q", stderr.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	defer func() {
		cancel()
		select {
		case code := <-done:
			if code != 130 {
				t.Errorf("cancelled TLS service exit code %d, want 130", code)
			}
		case <-time.After(5 * time.Second):
			t.Error("TLS service did not exit after cancellation")
		}
	}()

	tokenBytes, err := os.ReadFile(filepath.Join(state, "threads3", "sessions", "service", "operator-token"))
	if err != nil {
		t.Fatal(err)
	}
	token := strings.TrimSpace(string(tokenBytes))

	withoutClientCertificate := testTLSClient(t, ca.pem, "", "")
	if _, err := withoutClientCertificate.Get(serviceURL + "/coder/v1/tasks"); err == nil {
		t.Fatal("mTLS endpoint accepted a client without a certificate")
	}

	withClientCertificate := testTLSClient(t, ca.pem, clientCert, clientKey)
	request, err := http.NewRequestWithContext(t.Context(), "GET", serviceURL+"/coder/v1/tasks", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := withClientCertificate.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusUnauthorized && response.StatusCode != http.StatusForbidden {
		t.Fatalf("TLS request without bearer token status %d", response.StatusCode)
	}

	request, err = http.NewRequestWithContext(t.Context(), "GET", serviceURL+"/coder/v1/tasks", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+token)
	response, err = withClientCertificate.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("authenticated TLS request status %d", response.StatusCode)
	}
}
