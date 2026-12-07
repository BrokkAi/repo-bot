package webui

import (
	"bufio"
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
	"sync"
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
	server, err := newHTTPServer("127.0.0.1:0", &Server{Source: func(context.Context) (any, error) {
		return map[string]any{"repo": "acme/orchard"}, nil
	}}, certs)
	if err != nil {
		t.Fatal(err)
	}
	return server
}

func startTLS(t *testing.T, server *http.Server) string {
	t.Helper()
	return startServer(t, server, false)
}

func startPlainHTTP(t *testing.T, server *http.Server) string {
	t.Helper()
	return startServer(t, server, true)
}

func startServer(t *testing.T, server *http.Server, plainHTTP bool) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		if plainHTTP {
			done <- server.Serve(listener)
			return
		}
		done <- server.ServeTLS(listener, "", "")
	}()
	t.Cleanup(func() {
		_ = server.Close()
		// Closing the listener directly also unblocks Serve when it has not
		// tracked the listener yet.
		_ = listener.Close()
		if err := <-done; err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			t.Errorf("serve dashboard: %v", err)
		}
	})
	scheme := "https"
	if plainHTTP {
		scheme = "http"
	}
	return scheme + "://" + listener.Addr().String()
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
		`setText("release-target", release.target)`,
		`setText("release-commit", release.commit)`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("the dashboard must show the full commit SHA, missing %q", want)
		}
	}
	for _, abbreviated := range []string{`short(entry.head)`, `short(status.head)`, `short(entry.pushed)`, `short(release.target)`, `short(release.commit)`} {
		if strings.Contains(body, abbreviated) {
			t.Fatalf("the dashboard abbreviates a commit SHA: %q", abbreviated)
		}
	}
}

func TestDashboardShowsReleaseJobOutput(t *testing.T) {
	server := &Server{Source: func(context.Context) (any, error) {
		return map[string]any{"repo": "acme/orchard"}, nil
	}}
	httpServer := httptest.NewServer(server.Handler())
	defer httpServer.Close()
	_, body := get(t, httpServer.URL+"/")
	for _, want := range []string{
		`id="release-section"`,
		`id="release-target"`,
		`id="release-commit"`,
		`id="release-phase"`,
		`id="release-attempts"`,
		`id="release-output"`,
		`release.output`,
		`release.output_updated`,
		`release.max_tries`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("the dashboard must show the release job, missing %q", want)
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

func TestServePlainHTTP(t *testing.T) {
	server := testHTTPServer(t, Certificates{PlainHTTP: true})
	if server.TLSConfig != nil {
		t.Fatal("plain HTTP must not configure TLS")
	}
	url := startPlainHTTP(t, server)
	code, body := get(t, url+"/healthz")
	if code != http.StatusOK || strings.TrimSpace(body) != `{"status":"ok"}` {
		t.Fatalf("healthz = %d, %q", code, body)
	}
	code, body = get(t, url+"/api/status")
	if code != http.StatusOK || !strings.Contains(body, "acme/orchard") {
		t.Fatalf("status = %d, %q", code, body)
	}
}

func TestPlainHTTPRejectsCertificate(t *testing.T) {
	_, err := newHTTPServer("127.0.0.1:0", &Server{}, Certificates{
		PlainHTTP: true,
		CertFile:  "dashboard.crt",
		KeyFile:   "dashboard.key",
	})
	if err == nil {
		t.Fatal("plain HTTP with a certificate must be refused")
	}
}

func TestCertificateNeedsBothFiles(t *testing.T) {
	if _, err := newHTTPServer("127.0.0.1:0", nil, Certificates{CertFile: "only.crt"}); err == nil {
		t.Fatal("a certificate without a key must be refused")
	}
	if _, err := newHTTPServer("127.0.0.1:0", nil, Certificates{KeyFile: "only.key"}); err == nil {
		t.Fatal("a key without a certificate must be refused")
	}
}

func TestMissingCertificateFileIsReported(t *testing.T) {
	dir := t.TempDir()
	_, err := newHTTPServer("127.0.0.1:0", nil, Certificates{
		CertFile: filepath.Join(dir, "missing.crt"),
		KeyFile:  filepath.Join(dir, "missing.key"),
	})
	if err == nil {
		t.Fatal("an unreadable certificate must be refused")
	}
}

type streamEvent struct {
	name string
	data string
}

func openStream(t *testing.T, url string) *http.Response {
	t.Helper()
	return openStreamWith(t, http.DefaultClient, url)
}

func openStreamWith(t *testing.T, client *http.Client, url string) *http.Response {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = response.Body.Close() })
	if got := response.Header.Get("Content-Type"); !strings.HasPrefix(got, "text/event-stream") {
		t.Fatalf("Content-Type = %q", got)
	}
	return response
}

// readStreamEvent reads one event, skipping comments and the retry hint.
func readStreamEvent(t *testing.T, reader *bufio.Reader) streamEvent {
	t.Helper()
	var event streamEvent
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("read status stream: %v", err)
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			if event.name != "" || event.data != "" {
				return event
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		field, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		switch field {
		case "event":
			event.name = strings.TrimPrefix(value, " ")
		case "data":
			if event.data != "" {
				event.data += "\n"
			}
			event.data += strings.TrimPrefix(value, " ")
		}
	}
}

func TestStatusStreamSendsChanges(t *testing.T) {
	var mu sync.Mutex
	health := "green"
	changes := make(chan struct{}, 1)
	server := &Server{
		Source: func(context.Context) (any, error) {
			mu.Lock()
			defer mu.Unlock()
			return map[string]any{"health": health}, nil
		},
		Changes: changes,
	}
	httpServer := httptest.NewServer(server.Handler())
	t.Cleanup(httpServer.Close)

	response := openStream(t, httpServer.URL+"/api/status/stream")
	reader := bufio.NewReader(response.Body)
	first := readStreamEvent(t, reader)
	if first.name != "status" || !strings.Contains(first.data, `"green"`) {
		t.Fatalf("first event = %+v", first)
	}

	mu.Lock()
	health = "red"
	mu.Unlock()
	changes <- struct{}{}

	second := readStreamEvent(t, reader)
	if second.name != "status" || !strings.Contains(second.data, `"red"`) {
		t.Fatalf("second event = %+v", second)
	}
}

func TestStatusStreamReportsSourceFailure(t *testing.T) {
	server := &Server{Source: func(context.Context) (any, error) {
		return nil, errors.New("state is unreadable")
	}}
	httpServer := httptest.NewServer(server.Handler())
	t.Cleanup(httpServer.Close)

	response := openStream(t, httpServer.URL+"/api/status/stream")
	event := readStreamEvent(t, bufio.NewReader(response.Body))
	if event.name != "problem" || !strings.Contains(event.data, "state is unreadable") {
		t.Fatalf("event = %+v", event)
	}
}

func TestServeStopsWithAnOpenStream(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	httpServer, err := newHTTPServer(listener.Addr().String(), &Server{Source: func(context.Context) (any, error) {
		return map[string]any{"health": "green"}, nil
	}}, Certificates{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serve(ctx, listener, httpServer, false) }()

	client := trustedClient(t, httpServer.TLSConfig.Certificates[0])
	response := openStreamWith(t, client, "https://"+listener.Addr().String()+"/api/status/stream")
	if event := readStreamEvent(t, bufio.NewReader(response.Body)); event.name != "status" {
		t.Fatalf("first event = %+v", event)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serve returned %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("serve did not stop with an open stream")
	}
}

func TestStreamKeyIgnoresGenerationTime(t *testing.T) {
	first := []byte(`{"generated_at":"2026-12-04T10:00:00Z","health":"green","head":"abc"}`)
	second := []byte(`{"generated_at":"2026-12-04T10:00:05Z","health":"green","head":"abc"}`)
	if !bytes.Equal(streamKey(first), streamKey(second)) {
		t.Fatalf("generation time changed the key: %s != %s", streamKey(first), streamKey(second))
	}
	third := []byte(`{"generated_at":"2026-12-04T10:00:05Z","health":"red","head":"abc"}`)
	if bytes.Equal(streamKey(first), streamKey(third)) {
		t.Fatalf("health change did not change the key: %s", streamKey(third))
	}
}

func TestDashboardURL(t *testing.T) {
	cases := []struct {
		addr      string
		plainHTTP bool
		want      string
	}{
		{"127.0.0.1:8090", false, "https://127.0.0.1:8090"},
		{":8090", false, "https://localhost:8090"},
		{"0.0.0.0:8090", false, "https://localhost:8090"},
		{"127.0.0.1:8090", true, "http://127.0.0.1:8090"},
		{":8090", true, "http://localhost:8090"},
	}
	for _, tc := range cases {
		if got := dashboardURL(tc.addr, tc.plainHTTP); got != tc.want {
			t.Errorf("dashboardURL(%q, %v) = %q, want %q", tc.addr, tc.plainHTTP, got, tc.want)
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

func TestDashboardShowsHowLongAReleaseStepHasRun(t *testing.T) {
	server := &Server{Source: func(context.Context) (any, error) {
		return map[string]any{"repo": "acme/orchard", "branch": "main"}, nil
	}}
	httpServer := httptest.NewServer(server.Handler())
	defer httpServer.Close()
	_, body := get(t, httpServer.URL+"/")
	for _, want := range []string{
		`function elapsed(value)`,
		`elapsed(live.since)`,
		`elapsed(release.started)`,
		`elapsed(release.attempt_started)`,
		`release-progress-wrap`,
		`release-progress-fill`,
		`function renderProgress(release)`,
		`release.progress`,
		`duration(step.started, step.finished)`,
		`tasks complete · `,
		`"attempt " + release.tries`,
		`"job started " + when(release.started)`,
		`"attempt started " + when(release.attempt_started)`,
		`release.work_branch`,
		`setInterval(`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("the dashboard must show elapsed release time, missing %q", want)
		}
	}
}
