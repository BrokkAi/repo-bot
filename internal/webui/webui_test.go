package webui

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func get(t *testing.T, url string) (int, string) {
	t.Helper()
	response, err := http.Get(url)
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

func TestDashboardURL(t *testing.T) {
	cases := map[string]string{
		"127.0.0.1:8090": "http://127.0.0.1:8090",
		":8090":          "http://localhost:8090",
		"0.0.0.0:8090":   "http://localhost:8090",
	}
	for input, want := range cases {
		if got := dashboardURL(input); got != want {
			t.Errorf("dashboardURL(%q) = %q, want %q", input, got, want)
		}
	}
}
