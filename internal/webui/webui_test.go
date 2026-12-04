package webui

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func get(t *testing.T, url string) (int, string) {
	t.Helper()
	return getWith(t, http.DefaultClient, url)
}

func getWith(t *testing.T, client *http.Client, url string) (int, string) {
	t.Helper()
	response, err := client.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, string(body)
}

func testHTTPServer(t *testing.T, certs Certificates) *http.Server {
	t.Helper()
	server, err := newHTTPServer("127.0.0.1:0", func(context.Context) (any, error) {
		return map[string]any{"repo": "acme/orchard"}, nil
	}, nil, certs)
	if err != nil {
		t.Fatal(err)
	}
	return server
}

func startTLS(t *testing.T, server *http.Server) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- server.ServeTLS(listener, "", "") }()
	t.Cleanup(func() {
		_ = server.Close()
		// Closing the listener directly also unblocks Serve when it has not
		// tracked the listener yet.
		_ = listener.Close()
		if err := <-done; err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			t.Errorf("serve TLS: %v", err)
		}
	})
	return "https://" + listener.Addr().String()
}

func trustedClient(t *testing.T, certificate tls.Certificate) *http.Client {
	t.Helper()
	leaf, err := x509.ParseCertificate(certificate.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	return &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{
		RootCAs:    pool,
		MinVersion: tls.VersionTLS12,
	}}}
}

func TestDashboardAndStatus(t *testing.T) {
	server := &Server{Source: func(context.Context) (any, error) {
		return map[string]any{"repo": "acme/orchard", "branch": "main", "health": "green"}, nil
	}}
	httpServer := httptest.NewServer(server.Handler())
	defer httpServer.Close()

	code, body := get(t, httpServer.URL+"/")
	if code != http.StatusOK || !strings.Contains(body, "Repo Bot status") {
		t.Fatalf("index = %d, body starts %q", code, body[:min(len(body), 80)])
	}
	code, body = get(t, httpServer.URL+"/api/status")
	if code != http.StatusOK {
		t.Fatalf("status code = %d, body = %s", code, body)
	}
	var status map[string]any
	if err := json.Unmarshal([]byte(body), &status); err != nil {
		t.Fatalf("status JSON: %v (%s)", err, body)
	}
	if status["repo"] != "acme/orchard" {
		t.Fatalf("status = %v", status)
	}
	code, body = get(t, httpServer.URL+"/healthz")
	if code != http.StatusOK || strings.TrimSpace(body) != `{"status":"ok"}` {
		t.Fatalf("healthz = %d, %q", code, body)
	}
	if code, _ = get(t, httpServer.URL+"/missing"); code != http.StatusNotFound {
		t.Fatalf("missing path code = %d", code)
	}
}

func TestDashboardShowsTheWholeCommitSHA(t *testing.T) {
	server := &Server{Source: func(context.Context) (any, error) {
		return map[string]any{"repo": "acme/orchard", "branch": "main"}, nil
	}}
	httpServer := httptest.NewServer(server.Handler())
	defer httpServer.Close()
	_, body := get(t, httpServer.URL+"/")
	for _, want := range []string{
		`setText("head", status.head)`,
		`head.textContent = entry.head`,
		`"pushed " + entry.pushed`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("the dashboard must show the full commit SHA, missing %q", want)
		}
	}
	for _, abbreviated := range []string{`short(entry.head)`, `short(status.head)`, `short(entry.pushed)`} {
		if strings.Contains(body, abbreviated) {
			t.Fatalf("the dashboard abbreviates a commit SHA: %q", abbreviated)
		}
	}
}

func TestStatusReportsSourceFailure(t *testing.T) {
	server := &Server{Source: func(context.Context) (any, error) {
		return nil, errors.New("state is unreadable")
	}}
	httpServer := httptest.NewServer(server.Handler())
	defer httpServer.Close()
	code, body := get(t, httpServer.URL+"/api/status")
	if code != http.StatusInternalServerError || !strings.Contains(body, "state is unreadable") {
		t.Fatalf("status = %d, %q", code, body)
	}
}

func TestStatusRequiresASource(t *testing.T) {
	httpServer := httptest.NewServer((&Server{}).Handler())
	defer httpServer.Close()
	if code, _ := get(t, httpServer.URL+"/api/status"); code != http.StatusInternalServerError {
		t.Fatalf("status code = %d", code)
	}
}

func TestServeDefaultsToSelfSignedCertificate(t *testing.T) {
	server := testHTTPServer(t, Certificates{})
	if len(server.TLSConfig.Certificates) != 1 {
		t.Fatalf("certificates = %d, want 1", len(server.TLSConfig.Certificates))
	}
	certificate := server.TLSConfig.Certificates[0]
	leaf := certificate.Leaf
	if leaf == nil {
		var err error
		if leaf, err = x509.ParseCertificate(certificate.Certificate[0]); err != nil {
			t.Fatal(err)
		}
	}
	if leaf.Subject.CommonName != "Repo Bot dashboard" {
		t.Errorf("common name = %q", leaf.Subject.CommonName)
	}
	if err := leaf.CheckSignature(leaf.SignatureAlgorithm, leaf.RawTBSCertificate, leaf.Signature); err != nil {
		t.Errorf("certificate is not self-signed: %v", err)
	}
	now := time.Now()
	if now.Before(leaf.NotBefore) || now.After(leaf.NotAfter) {
		t.Errorf("certificate validity %v..%v does not cover now", leaf.NotBefore, leaf.NotAfter)
	}
	if !hasIP(leaf.IPAddresses, net.ParseIP("127.0.0.1")) {
		t.Errorf("IP SANs = %v, want loopback", leaf.IPAddresses)
	}
	if !hasDNS(leaf.DNSNames, "localhost") {
		t.Errorf("DNS SANs = %v, want localhost", leaf.DNSNames)
	}

	url := startTLS(t, server)
	code, body := getWith(t, trustedClient(t, certificate), url+"/healthz")
	if code != http.StatusOK || strings.TrimSpace(body) != `{"status":"ok"}` {
		t.Fatalf("healthz = %d, %q", code, body)
	}
}

func TestServeUsesProvidedCertificate(t *testing.T) {
	certificate, err := selfSignedCertificate("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certFile := filepath.Join(dir, "dashboard.crt")
	keyFile := filepath.Join(dir, "dashboard.key")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate.Certificate[0]})
	if err := os.WriteFile(certFile, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(certificate.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	if err := os.WriteFile(keyFile, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}

	server := testHTTPServer(t, Certificates{CertFile: certFile, KeyFile: keyFile})
	if got := server.TLSConfig.Certificates[0].Certificate[0]; !bytes.Equal(got, certificate.Certificate[0]) {
		t.Fatal("the provided certificate was not loaded")
	}
	url := startTLS(t, server)
	code, body := getWith(t, trustedClient(t, certificate), url+"/")
	if code != http.StatusOK || !strings.Contains(body, "Repo Bot status") {
		t.Fatalf("index = %d, body starts %q", code, body[:min(len(body), 80)])
	}
}

func TestCertificateNeedsBothFiles(t *testing.T) {
	if _, err := newHTTPServer("127.0.0.1:0", nil, nil, Certificates{CertFile: "only.crt"}); err == nil {
		t.Fatal("a certificate without a key must be refused")
	}
	if _, err := newHTTPServer("127.0.0.1:0", nil, nil, Certificates{KeyFile: "only.key"}); err == nil {
		t.Fatal("a key without a certificate must be refused")
	}
}

func TestMissingCertificateFileIsReported(t *testing.T) {
	dir := t.TempDir()
	_, err := newHTTPServer("127.0.0.1:0", nil, nil, Certificates{
		CertFile: filepath.Join(dir, "missing.crt"),
		KeyFile:  filepath.Join(dir, "missing.key"),
	})
	if err == nil {
		t.Fatal("an unreadable certificate must be refused")
	}
}

func TestDashboardURL(t *testing.T) {
	cases := map[string]string{
		"127.0.0.1:8090": "https://127.0.0.1:8090",
		":8090":          "https://localhost:8090",
		"0.0.0.0:8090":   "https://localhost:8090",
	}
	for input, want := range cases {
		if got := dashboardURL(input); got != want {
			t.Errorf("dashboardURL(%q) = %q, want %q", input, got, want)
		}
	}
}

func hasIP(addresses []net.IP, want net.IP) bool {
	for _, candidate := range addresses {
		if candidate.Equal(want) {
			return true
		}
	}
	return false
}

func hasDNS(names []string, want string) bool {
	for _, candidate := range names {
		if candidate == want {
			return true
		}
	}
	return false
}
