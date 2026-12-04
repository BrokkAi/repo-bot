// Package webui serves the optional Repo Bot status dashboard.
//
// The dashboard is read-only. It streams the bot's status source, which reads
// the durable observation and release state, so serving it never changes what
// the bot does. It speaks HTTPS by default, using a configured certificate when
// one is given and a generated self-signed certificate otherwise; PlainHTTP
// opts into unencrypted HTTP.
package webui

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

//go:embed index.html
var indexHTML []byte

// Source returns one status snapshot. The dashboard encodes it as JSON.
type Source func(context.Context) (any, error)

// Certificates selects how the dashboard protects its listener. The zero value
// asks Serve to generate a self-signed certificate at startup.
type Certificates struct {
	// PlainHTTP serves unencrypted HTTP instead of HTTPS. It is for a loopback
	// binding or a TLS-terminating reverse proxy, and cannot be combined with
	// CertFile or KeyFile.
	PlainHTTP bool
	// CertFile is a PEM certificate, optionally with its chain.
	CertFile string
	// KeyFile is the PEM private key for CertFile. It must be set with
	// CertFile.
	KeyFile string
}

// Server serves the dashboard and its status endpoint.
type Server struct {
	Source Source
	// Changes, when set, reports that Source may return a different snapshot.
	// The stream still re-reads on a slow tick so writes made outside this
	// process are picked up.
	Changes <-chan struct{}
	Log     *slog.Logger
}

// Serve listens on addr until ctx is done. It serves HTTPS and, with no
// configured certificate, generates a self-signed one at startup, so clients
// must accept or trust a new certificate after every restart. PlainHTTP opts
// into unencrypted HTTP. An empty addr is a programming error; callers keep the
// dashboard off by not calling Serve.
func Serve(ctx context.Context, addr string, server *Server, certs Certificates) error {
	if strings.TrimSpace(addr) == "" {
		return errors.New("web UI address is required")
	}
	if server == nil {
		return errors.New("web UI server is required")
	}
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	address := listener.Addr().String()
	httpServer, err := newHTTPServer(addr, server, certs)
	if err != nil {
		_ = listener.Close()
		return err
	}
	if server.Log != nil {
		url := dashboardURL(address, certs.PlainHTTP)
		if certs.PlainHTTP {
			server.Log.Info("Web UI listening", "address", address, "url", url)
			server.Log.Warn("Web UI is serving plain HTTP; bind it to loopback or put a TLS-terminating proxy in front of it")
		} else {
			certificate := "provided"
			if certs.CertFile == "" {
				certificate = "self-signed"
			}
			server.Log.Info("Web UI listening", "address", address, "url", url, "certificate", certificate)
			if certs.CertFile == "" {
				server.Log.Warn("Web UI uses a generated self-signed certificate; clients must accept it or trust it explicitly")
			}
		}
	}
	return serve(ctx, listener, httpServer, certs.PlainHTTP)
}

func serve(ctx context.Context, listener net.Listener, httpServer *http.Server, plainHTTP bool) error {
	// Status streams live until the dashboard stops. Making the watch context
	// their base context lets shutdown cancel them instead of waiting for
	// connections that would never go idle.
	httpServer.BaseContext = func(net.Listener) context.Context { return ctx }
	errCh := make(chan error, 1)
	go func() {
		if plainHTTP {
			errCh <- httpServer.Serve(listener)
			return
		}
		errCh <- httpServer.ServeTLS(listener, "", "")
	}()
	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return httpServer.Shutdown(shutdownCtx)
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

func newHTTPServer(addr string, server *Server, certs Certificates) (*http.Server, error) {
	if server == nil {
		return nil, errors.New("web UI server is required")
	}
	httpServer := &http.Server{
		Addr:              addr,
		Handler:           server.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
	}
	if certs.PlainHTTP {
		if certs.CertFile != "" || certs.KeyFile != "" {
			return nil, errors.New("the dashboard cannot combine plain HTTP with a certificate")
		}
		return httpServer, nil
	}
	tlsConfig, err := certs.tlsConfig(addr)
	if err != nil {
		return nil, err
	}
	httpServer.TLSConfig = tlsConfig
	return httpServer, nil
}

func (c Certificates) tlsConfig(addr string) (*tls.Config, error) {
	if (c.CertFile == "") != (c.KeyFile == "") {
		return nil, errors.New("the dashboard needs both a certificate and a key file")
	}
	if c.CertFile == "" {
		certificate, err := selfSignedCertificate(addr)
		if err != nil {
			return nil, fmt.Errorf("generate the dashboard certificate: %w", err)
		}
		return &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12}, nil
	}
	certificate, err := tls.LoadX509KeyPair(c.CertFile, c.KeyFile)
	if err != nil {
		return nil, fmt.Errorf("load the dashboard certificate: %w", err)
	}
	return &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12}, nil
}

// selfSignedCertificate returns a fresh certificate for the dashboard. It
// names loopback, the machine and the concrete address the dashboard binds, so
// a browser reaches it without a hostname mismatch once the certificate is
// accepted.
func selfSignedCertificate(addr string) (tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return tls.Certificate{}, err
	}
	template := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "Repo Bot dashboard", Organization: []string{"Repo Bot"}},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(365 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              []string{"localhost"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")},
	}
	if hostname, err := os.Hostname(); err == nil && hostname != "" {
		template.DNSNames = appendUnique(template.DNSNames, hostname)
	}
	if host, _, err := net.SplitHostPort(addr); err == nil {
		host = strings.Trim(host, "[]")
		switch ip := net.ParseIP(host); {
		case ip != nil && !ip.IsUnspecified():
			template.IPAddresses = appendUniqueIP(template.IPAddresses, ip)
		case ip == nil && host != "":
			template.DNSNames = appendUnique(template.DNSNames, host)
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, nil
}

func appendUnique(values []string, value string) []string {
	for _, existing := range values {
		if existing == value {
			return values
		}
	}
	return append(values, value)
}

func appendUniqueIP(values []net.IP, value net.IP) []net.IP {
	for _, existing := range values {
		if existing.Equal(value) {
			return values
		}
	}
	return append(values, value)
}

// Handler returns the dashboard's HTTP routes.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /", s.index)
	mux.HandleFunc("GET /api/status", s.status)
	mux.HandleFunc("GET /api/status/stream", s.stream)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}` + "\n"))
	})
	return mux
}

func (s *Server) index(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	headers(w)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(indexHTML)
}

func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	headers(w)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if s.Source == nil {
		writeError(w, http.StatusInternalServerError, "status source is not configured")
		return
	}
	value, err := s.Source(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := json.NewEncoder(w).Encode(value); err != nil && s.Log != nil {
		s.Log.Error("write status response", "error", err)
	}
}

const (
	streamHeartbeat    = 15 * time.Second
	streamRefresh      = 30 * time.Second
	streamRetry        = 3 * time.Second
	streamWriteTimeout = 30 * time.Second
)

// stream sends the status as server-sent events. Every event carries the whole
// snapshot, so a client never merges deltas and a reconnect starts from the
// current state.
func (s *Server) stream(w http.ResponseWriter, r *http.Request) {
	if s.Source == nil {
		writeError(w, http.StatusInternalServerError, "status source is not configured")
		return
	}
	headers(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	// A proxy that buffers by default would hold events until the buffer fills.
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	controller := http.NewResponseController(w)
	write := func(text string) bool {
		// A client that stops reading must not pin this handler and its socket
		// forever; the heartbeat below resets the deadline while it is alive.
		_ = controller.SetWriteDeadline(time.Now().Add(streamWriteTimeout))
		if _, err := io.WriteString(w, text); err != nil {
			return false
		}
		return controller.Flush() == nil
	}
	send := func(event string, data []byte) bool {
		return write("event: " + event + "\ndata: " + string(data) + "\n\n")
	}
	if !write(fmt.Sprintf("retry: %d\n\n", streamRetry.Milliseconds())) {
		return
	}

	var last []byte
	sendSnapshot := func() bool {
		data, err := s.snapshot(r.Context())
		if err != nil {
			// A later success must be sent even when it looks unchanged, so
			// the client can clear its error banner.
			last = nil
			problem, _ := json.Marshal(map[string]string{"error": err.Error()})
			return send("problem", problem)
		}
		key := streamKey(data)
		if bytes.Equal(key, last) {
			return true
		}
		if !send("status", data) {
			return false
		}
		last = key
		return true
	}
	if !sendSnapshot() {
		return
	}

	heartbeat := time.NewTicker(streamHeartbeat)
	defer heartbeat.Stop()
	refresh := time.NewTicker(streamRefresh)
	defer refresh.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.Changes:
			if !sendSnapshot() {
				return
			}
		case <-refresh.C:
			if !sendSnapshot() {
				return
			}
		case <-heartbeat.C:
			// A comment keeps idle proxies from closing a quiet stream.
			if !write(": keepalive\n\n") {
				return
			}
		}
	}
}

func (s *Server) snapshot(ctx context.Context) ([]byte, error) {
	value, err := s.Source(ctx)
	if err != nil {
		return nil, err
	}
	return json.Marshal(value)
}

// streamKey normalizes a snapshot for change detection. Every snapshot is
// generated at a new time, so comparing raw bytes would never find a match.
func streamKey(data []byte) []byte {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return data
	}
	delete(fields, "generated_at")
	key, err := json.Marshal(fields)
	if err != nil {
		return data
	}
	return key
}

func headers(w http.ResponseWriter) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; connect-src 'self'")
}

func writeError(w http.ResponseWriter, status int, message string) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
}

func dashboardURL(addr string, plainHTTP bool) string {
	scheme := "https"
	if plainHTTP {
		scheme = "http"
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return scheme + "://" + addr
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "localhost"
	}
	return scheme + "://" + net.JoinHostPort(host, port)
}
