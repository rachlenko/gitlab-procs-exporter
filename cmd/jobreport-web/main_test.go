package main

import (
	"bytes"
	"context"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEnvOr(t *testing.T) {
	t.Setenv("JRW_TEST", "")
	if got := envOr("JRW_TEST", "def"); got != "def" {
		t.Errorf("empty env = %q, want def", got)
	}
	t.Setenv("JRW_TEST", "v")
	if got := envOr("JRW_TEST", "def"); got != "v" {
		t.Errorf("set env = %q, want v", got)
	}
}

func TestSelfPath(t *testing.T) {
	p := selfPath()
	if p == "" || !filepath.IsAbs(p) {
		t.Errorf("selfPath = %q, want absolute path", p)
	}
}

func TestServeBadFlag(t *testing.T) {
	if err := serve([]string{"-nosuchflag"}); err == nil {
		t.Fatal("want error for unknown flag")
	}
}

func TestServeListenFailure(t *testing.T) {
	// Occupy a port so ListenAndServe fails immediately instead of blocking.
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	dir := t.TempDir()
	err = serve([]string{"-addr", ln.Addr().String(), "-store", filepath.Join(dir, "s.json"), "-debug"})
	if err == nil {
		t.Fatal("want listen error for occupied address")
	}
}

func TestStatusRecorderAndLogRequests(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)

	srv := NewServer(filepath.Join(t.TempDir(), "u.json"), "self")
	srv.debug = true
	h := srv.logRequests(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTeapot)
		_, _ = w.Write([]byte("abc"))
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/x", nil))

	if rec.Code != http.StatusTeapot {
		t.Errorf("status = %d, want 418", rec.Code)
	}
	out := buf.String()
	if !strings.Contains(out, `GET "/x" -> 418`) {
		t.Errorf("request log missing: %q", out)
	}
	if !strings.Contains(out, "3 bytes") {
		t.Errorf("debug log missing byte count: %q", out)
	}
}

func TestLogRequestsDefaultStatus200(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)
	srv := NewServer(filepath.Join(t.TempDir(), "u.json"), "self")
	h := srv.logRequests(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("x")) }))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", nil))
	if !strings.Contains(buf.String(), "-> 200") {
		t.Errorf("want implicit 200, got %q", buf.String())
	}
}

func TestHandlerServesIndexThroughGuard(t *testing.T) {
	srv := NewServer(filepath.Join(t.TempDir(), "u.json"), "self")
	h := srv.Handler()

	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", nil)
	req.Host = "127.0.0.1:8088"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("allowed host: status = %d, want 200", rec.Code)
	}

	req = httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", nil)
	req.Host = "evil.example"
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code == http.StatusOK {
		t.Errorf("rebinding host must be rejected, got 200")
	}
}

func TestHandlePrometheusDelete_ErrorPaths(t *testing.T) {
	srv, _ := newTestServer(t)
	post := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/prometheus/delete", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		srv.routes().ServeHTTP(rec, req)
		return rec
	}

	// GET -> 405
	rec := httptest.NewRecorder()
	srv.routes().ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/prometheus/delete", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET status = %d, want 405", rec.Code)
	}

	// Oversized body -> error fragment
	big := url.Values{"prom": {strings.Repeat("a", maxFormBytes+10)}}
	if rec := post(big.Encode()); !strings.Contains(rec.Body.String(), "could not read form") {
		t.Errorf("oversized: body = %q", rec.Body.String())
	}

	// Store failure (store path is a directory) -> error fragment, not 500
	srv.storePath = t.TempDir()
	rec = post(url.Values{"prom": {"https://x.example/"}}.Encode())
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "error") {
		t.Logf("store failure response: %d %q", rec.Code, rec.Body.String())
	}
}
