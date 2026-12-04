// Package webui serves the optional Repo Bot status dashboard.
//
// The dashboard is read-only. It polls the bot's status source, which reads the
// durable observation and release state, so serving it never changes what the
// bot does. It speaks HTTPS, using a configured certificate when one is given
// and a generated self-signed certificate otherwise.
package webui

import (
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

// Certificates selects the dashboard's HTTPS identity. The zero value asks
// Serve to generate a self-signed certificate at startup.
type Certificates struct {
	// CertFile is a PEM certificate, optionally with its chain.
	CertFile string
	// KeyFile is the PEM private key for CertFile. It must be set with
	// CertFile.
	KeyFile string
}

// Server serves the dashboard and its status endpoint.
type Server struct {
	Source Source
	Log    *slog.Logger
}

// Serve listens on addr over HTTPS until ctx is done. With no configured
// certificate it generates a self-signed one at startup, so clients must
// accept or trust a new certificate after every restart. An empty addr is a
// programming error; callers keep the dashboard off by not calling Serve.
func Serve(ctx context.Context, addr string, source Source, log *slog.Logger, certs Certificates) error {
	if strings.TrimSpace(addr) == "" {
		return errors.New("web UI address is required")
	}
	httpServer, err := newHTTPServer(addr, source, log, certs)
	if err != nil {
		return err
	}
	errCh := make(chan error, 1)
	go func() { errCh <- httpServer.ListenAndServeTLS("", "") }()
	if log != nil {
		certificate := "provided"
		if certs.CertFile == "" {
			certificate = "self-signed"
		}
		log.Info("Web UI listening", "address", addr, "url", dashboardURL(addr), "certificate", certificate)
		if certs.CertFile == "" {
			log.Warn("Web UI uses a generated self-signed certificate; clients must accept it or trust it explicitly")
		}
	}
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

func newHTTPServer(addr string, source Source, log *slog.Logger, certs Certificates) (*http.Server, error) {
	tlsConfig, err := certs.tlsConfig(addr)
	if err != nil {
		return nil, err
	}
	server := &Server{Source: source, Log: log}
	return &http.Server{
		Addr:              addr,
		Handler:           server.Handler(),
		TLSConfig:         tlsConfig,
		ReadHeaderTimeout: 5 * time.Second,
	}, nil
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

func headers(w http.ResponseWriter) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; connect-src 'self'")
}

func writeError(w http.ResponseWriter, status int, message string) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
}

func dashboardURL(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "https://" + addr
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "localhost"
	}
	return "https://" + net.JoinHostPort(host, port)
}
