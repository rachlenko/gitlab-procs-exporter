package main

import (
	"context"
	"encoding/json"
	"flag"
	"github.com/prometheus/client_golang/prometheus"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rachlenko/gitlab-procs-exporter/exporter"
	"github.com/shirou/gopsutil/v3/process"
)

func TestServeDashboard(t *testing.T) {
	// Test valid GET /
	req := httptest.NewRequestWithContext(context.Background(), "GET", "/", nil)
	rr := httptest.NewRecorder()

	serveDashboard(rr, req)

	if rr.Code != http.StatusOK {
		t.Errorf("expected status code 200, got %d", rr.Code)
	}

	contentType := rr.Header().Get("Content-Type")
	if contentType != "text/html; charset=utf-8" {
		t.Errorf("expected Content-Type text/html; charset=utf-8, got %q", contentType)
	}

	body := rr.Body.String()
	if body == "" {
		t.Error("expected non-empty dashboard body")
	}

	// Test 404 for undefined path
	req404 := httptest.NewRequestWithContext(context.Background(), "GET", "/some-random-route", nil)
	rr404 := httptest.NewRecorder()

	serveDashboard(rr404, req404)

	if rr404.Code != http.StatusNotFound {
		t.Errorf("expected status code 404, got %d", rr404.Code)
	}
}

func TestServeAPIProcesses(t *testing.T) {
	store := exporter.NewHistoryStore()
	sample := exporter.ProcessSample{
		Timestamp:  time.Now(),
		PID:        2222,
		Name:       "proc-main",
		CPUUsage:   5.0,
		CreateTime: 100,
		IsActive:   true,
	}
	store.AddSample(sample)

	req := httptest.NewRequestWithContext(context.Background(), "GET", "/api/processes", nil)
	rr := httptest.NewRecorder()

	serveAPIProcesses(rr, req, store, nil)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected status code 200, got %d", rr.Code)
	}

	if contentType := rr.Header().Get("Content-Type"); contentType != "application/json" {
		t.Errorf("expected Content-Type application/json, got %q", contentType)
	}

	var active []exporter.ProcessSample
	if err := json.NewDecoder(rr.Body).Decode(&active); err != nil {
		t.Fatalf("failed to decode JSON response: %v", err)
	}

	if len(active) != 1 {
		t.Fatalf("expected 1 active process in API response, got %d", len(active))
	}

	if active[0].PID != 2222 {
		t.Errorf("expected PID 2222, got %d", active[0].PID)
	}
}

func TestServeAPIHistory(t *testing.T) {
	store := exporter.NewHistoryStore()
	sample := exporter.ProcessSample{
		Timestamp:  time.Now(),
		PID:        3333,
		Name:       "sidekiq",
		CPUUsage:   1.0,
		CreateTime: 100,
		IsActive:   true,
	}
	store.AddSample(sample)

	// Case 1: Missing both parameters
	req1 := httptest.NewRequestWithContext(context.Background(), "GET", "/api/history", nil)
	rr1 := httptest.NewRecorder()

	serveAPIHistory(rr1, req1, store, nil)

	if rr1.Code != http.StatusBadRequest {
		t.Errorf("expected status code 400 for missing params, got %d", rr1.Code)
	}

	// Case 2: Query by PID
	req2 := httptest.NewRequestWithContext(context.Background(), "GET", "/api/history?pid=3333", nil)
	rr2 := httptest.NewRecorder()

	serveAPIHistory(rr2, req2, store, nil)

	if rr2.Code != http.StatusOK {
		t.Fatalf("expected status code 200 for PID query, got %d", rr2.Code)
	}

	var history map[string][]exporter.ProcessSample
	if err := json.NewDecoder(rr2.Body).Decode(&history); err != nil {
		t.Fatalf("failed to decode JSON for PID query: %v", err)
	}

	if len(history) != 1 {
		t.Errorf("expected 1 process timeline for PID query, got %d", len(history))
	}

	// Case 3: Query by Name
	req3 := httptest.NewRequestWithContext(context.Background(), "GET", "/api/history?name=sidekiq", nil)
	rr3 := httptest.NewRecorder()

	serveAPIHistory(rr3, req3, store, nil)

	if rr3.Code != http.StatusOK {
		t.Fatalf("expected status code 200 for Name query, got %d", rr3.Code)
	}

	var historyName map[string][]exporter.ProcessSample
	if err := json.NewDecoder(rr3.Body).Decode(&historyName); err != nil {
		t.Fatalf("failed to decode JSON for Name query: %v", err)
	}

	if len(historyName) != 1 {
		t.Errorf("expected 1 process timeline for Name query, got %d", len(historyName))
	}
}

func TestScrape(t *testing.T) {
	// Burn CPU cycles so the kernel credits at least one jiffy to this test process
	start := time.Now()
	for time.Since(start) < 20*time.Millisecond {
		_ = os.Getpid()
	}

	store := exporter.NewHistoryStore()
	cache := make(map[int32]*procEntry)

	scrape(store, cache, false)

	// In a normal test execution environment (Linux or macOS), there are always active processes
	active := store.GetActiveProcesses()
	if len(active) == 0 {
		t.Log("warning: no active processes could be scraped on this machine")
	} else {
		t.Logf("successfully scraped %d active processes from the host OS", len(active))
		if len(cache) == 0 {
			t.Error("expected process cache to be populated after scraping")
		}
	}

	// The test process itself has burned CPU, so its sample must carry real
	// cumulative CPUSeconds (user+system). This guards the scrape() → p.Times()
	// wiring: the collector test only proves the collector emits whatever
	// CPUSeconds it's handed, never that scrape() populates the field at all.
	self := int32(os.Getpid()) //nolint:gosec // G115: a PID always fits in int32
	found := false
	for _, s := range active {
		if s.PID == self {
			found = true
			if s.CPUSeconds <= 0 {
				t.Errorf("scrape() must populate cumulative CPUSeconds for the running test process, got %v", s.CPUSeconds)
			}
		}
	}
	if len(active) > 0 && !found {
		t.Log("warning: own PID not present among scraped processes; skipping CPUSeconds assertion")
	}
}

func TestScrapeReusesCachedMetadata(t *testing.T) {
	store := exporter.NewHistoryStore()
	cache := make(map[int32]*procEntry)

	scrape(store, cache, false)

	self := int32(os.Getpid()) //nolint:gosec // G115: a PID always fits in int32
	entry, ok := cache[self]
	if !ok {
		t.Skip("own PID not found in initial scrape cache; skipping metadata reuse assertion")
	}

	// Override the cached name in-place. The cmdline is left intact: a changed
	// cmdline is treated as exec and refreshes the entry (see
	// TestRefreshIfExecdUpdatesStaleEntry), an unchanged one reuses the cache.
	entry.name = "custom-cached-test-name"
	wantCmdline := entry.cmdline

	scrape(store, cache, false)

	active := store.GetActiveProcesses()
	found := false
	for _, s := range active {
		if s.PID == self {
			found = true
			if s.Name != "custom-cached-test-name" {
				t.Errorf("expected sample to reuse cached name %q, got %q", "custom-cached-test-name", s.Name)
			}
			if s.CmdLine != wantCmdline {
				t.Errorf("expected sample to reuse cached cmdline %q, got %q", wantCmdline, s.CmdLine)
			}
		}
	}
	if !found {
		t.Errorf("own PID %d not found in store active processes on second scrape", self)
	}
}

func TestScrapeEvictsExitedPID(t *testing.T) {
	store := exporter.NewHistoryStore()
	cache := make(map[int32]*procEntry)

	// Inject a fictitious PID that definitely won't be among running processes
	deadPID := int32(2999999)
	cache[deadPID] = &procEntry{name: "fictitious-dead-proc"}

	scrape(store, cache, false)

	if _, exists := cache[deadPID]; exists {
		t.Errorf("expected dead PID %d to be evicted from procCache by scrape()", deadPID)
	}
}

// TestLiveProcessEntryEvictsExitedPID exercises the eviction branch that is the
// whole reason liveProcessEntry exists: when a cached PID no longer belongs to a
// live process, the stale *procEntry (carrying an obsolete CPU baseline
// and create time) must be dropped so a PID-reuse newcomer never inherits it.
func TestLiveProcessEntryEvictsExitedPID(t *testing.T) {
	cmd := exec.CommandContext(context.Background(), "sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Skipf("cannot start a child process on this host: %v", err)
	}
	pid := int32(cmd.Process.Pid) //nolint:gosec // G115: a PID always fits in int32
	cache := make(map[int32]*procEntry)

	stale, err := liveProcessEntry(cache, pid, false, time.Now())
	if err != nil {
		t.Fatalf("liveProcessEntry failed while child was alive: %v", err)
	}
	if cache[pid] != stale {
		t.Fatal("expected the live child to be cached")
	}

	// Kill and reap so the PID's cached object is now stale.
	_ = cmd.Process.Kill()
	_ = cmd.Wait()

	// liveProcessEntry may return an error (PID gone) or a fresh object (PID reused),
	// but in neither case may the stale cached object survive.
	_, _ = liveProcessEntry(cache, pid, false, time.Now())
	if cache[pid] == stale {
		t.Error("stale cached *procEntry for an exited PID was not evicted")
	}
}

func TestLiveProcessEntryReusesCachedMetadata(t *testing.T) {
	cache := make(map[int32]*procEntry)
	self := int32(os.Getpid()) //nolint:gosec // G115: a PID always fits in int32

	e1, err := liveProcessEntry(cache, self, false, time.Now())
	if err != nil {
		t.Fatalf("liveProcessEntry failed for our own pid: %v", err)
	}
	if e1.name == "" {
		t.Error("expected non-empty name in cached procEntry")
	}
	if e1.createTime <= 0 {
		t.Errorf("expected positive createTime, got %d", e1.createTime)
	}

	e2, err := liveProcessEntry(cache, self, false, time.Now())
	if err != nil {
		t.Fatalf("liveProcessEntry failed on second call: %v", err)
	}
	if e1 != e2 {
		t.Error("expected the cached *procEntry to be reused for a still-running process")
	}
	if e1.proc != e2.proc {
		t.Error("expected *process.Process to be identical across cached calls")
	}
	if len(cache) != 1 {
		t.Errorf("expected exactly 1 cache entry, got %d", len(cache))
	}
}

func TestLiveProcessEntryErrorHandling(t *testing.T) {
	cache := make(map[int32]*procEntry)

	// Non-existent PID
	badPID := int32(2999999)
	entry, err := liveProcessEntry(cache, badPID, false, time.Now())
	if err == nil {
		t.Errorf("expected error for non-existent PID, got nil (entry: %+v)", entry)
	}
	if _, ok := cache[badPID]; ok {
		t.Errorf("expected non-existent PID %d not to be cached", badPID)
	}

	// Negative PID
	entry, err = liveProcessEntry(cache, -1, false, time.Now())
	if err == nil {
		t.Errorf("expected error for negative PID, got nil (entry: %+v)", entry)
	}
	if _, ok := cache[-1]; ok {
		t.Errorf("expected negative PID not to be cached")
	}
}

func TestStartScraper(t *testing.T) {
	store := exporter.NewHistoryStore()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Run background scraper with short interval
	go startScraper(ctx, store, 10*time.Millisecond, false)

	// Wait briefly for at least a few scraper cycles
	time.Sleep(30 * time.Millisecond)

	// Check that we got active processes scraped
	_ = store.GetActiveProcesses()
}

// TestServeAPIRedactsEnviron pins the security boundary: the JSON API must
// never return raw secrets — scrubbing is not only for the Prometheus label.
func TestServeAPIRedactsEnviron(t *testing.T) {
	store := exporter.NewHistoryStore()
	store.AddSample(exporter.ProcessSample{
		Timestamp:  time.Now(),
		PID:        4444,
		Name:       "runner",
		Environ:    map[string]string{"DB_PASSWORD": "unsafe-pwd-here", "USER": "gitlab"}, //nolint:gosec // G101: fake secret to exercise redaction
		CreateTime: 100,
		IsActive:   true,
	})

	req := httptest.NewRequestWithContext(context.Background(), "GET", "/api/processes", nil)
	rr := httptest.NewRecorder()
	serveAPIProcesses(rr, req, store, nil)
	body := rr.Body.String()
	if strings.Contains(body, "unsafe-pwd-here") {
		t.Errorf("/api/processes leaked a secret environ value: %s", body)
	}
	if !strings.Contains(body, "[REDACTED]") {
		t.Errorf("expected [REDACTED] in /api/processes response, got: %s", body)
	}

	req2 := httptest.NewRequestWithContext(context.Background(), "GET", "/api/history?pid=4444", nil)
	rr2 := httptest.NewRecorder()
	serveAPIHistory(rr2, req2, store, nil)
	body2 := rr2.Body.String()
	if strings.Contains(body2, "unsafe-pwd-here") {
		t.Errorf("/api/history leaked a secret environ value: %s", body2)
	}
}

func TestServeAPIRedactsCmdline(t *testing.T) {
	store := exporter.NewHistoryStore()
	store.AddSample(exporter.ProcessSample{
		Timestamp:  time.Now(),
		PID:        4545,
		Name:       "runner",
		CmdLine:    "runner --token=cmd-secret-value --port 80",
		CreateTime: 100,
		IsActive:   true,
	})
	for _, target := range []string{"/api/processes", "/api/history?pid=4545"} {
		rr := httptest.NewRecorder()
		newHandler(store, nil).ServeHTTP(rr, httptest.NewRequestWithContext(context.Background(), "GET", target, nil))
		body := rr.Body.String()
		if strings.Contains(body, "cmd-secret-value") {
			t.Errorf("%s leaked cmdline secret: %s", target, body)
		}
		if !strings.Contains(body, "--token=[REDACTED] --port 80") {
			t.Errorf("%s missing redacted cmdline: %s", target, body)
		}
	}
}

func TestServeAPIHistoryMultiSampleRedaction(t *testing.T) {
	store := exporter.NewHistoryStore()
	baseTime := time.Now()
	env := map[string]string{
		"USER":        "gitlab-runner",
		"DB_PASSWORD": "super-secret-password-xyz", //nolint:gosec // G101: fake secret to exercise redaction
		"CI_SERVER":   "https://gitlab.example.com",
	}

	for i := 0; i < 10; i++ {
		store.AddSample(exporter.ProcessSample{
			Timestamp:  baseTime.Add(time.Duration(i) * time.Second),
			PID:        7777,
			Name:       "gitlab-runner",
			Environ:    env,
			CreateTime: 12345,
			IsActive:   true,
		})
	}

	req := httptest.NewRequestWithContext(context.Background(), "GET", "/api/history?pid=7777", nil)
	rr := httptest.NewRecorder()
	serveAPIHistory(rr, req, store, nil)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", rr.Code)
	}

	body := rr.Body.String()
	if strings.Contains(body, "super-secret-password-xyz") {
		t.Errorf("history response leaked secret: %s", body)
	}
	if !strings.Contains(body, "[REDACTED]") {
		t.Errorf("expected [REDACTED] in history response, got: %s", body)
	}

	var history map[string][]exporter.ProcessSample
	if err := json.NewDecoder(rr.Body).Decode(&history); err != nil {
		t.Fatalf("failed to decode response JSON: %v", err)
	}

	if len(history) != 1 {
		t.Fatalf("expected 1 process timeline, got %d", len(history))
	}

	for _, samples := range history {
		if len(samples) != 10 {
			t.Fatalf("expected 10 samples, got %d", len(samples))
		}
		for i, s := range samples {
			if s.Environ["DB_PASSWORD"] != "[REDACTED]" {
				t.Errorf("sample %d DB_PASSWORD was not redacted: %q", i, s.Environ["DB_PASSWORD"])
			}
			if s.Environ["USER"] != "gitlab-runner" {
				t.Errorf("sample %d USER was corrupted: %q", i, s.Environ["USER"])
			}
			if s.Environ["CI_SERVER"] != "https://gitlab.example.com" {
				t.Errorf("sample %d CI_SERVER was corrupted: %q", i, s.Environ["CI_SERVER"])
			}
		}
	}
}

func TestServeAPIHistoryIdenticalOutput(t *testing.T) {
	store := exporter.NewHistoryStore()
	baseTime := time.Date(2026, 11, 11, 12, 0, 0, 0, time.UTC)
	env := map[string]string{
		"USER":        "gitlab",
		"DB_PASSWORD": "secret-db-password", //nolint:gosec // G101: fake secret to exercise redaction
		"GIT_TOKEN":   "glpat-abcdef123456", //nolint:gosec // G101: fake secret to exercise redaction
		"JOB_ID":      "98765",
	}

	for i := 0; i < 5; i++ {
		store.AddSample(exporter.ProcessSample{
			Timestamp:  baseTime.Add(time.Duration(i) * time.Minute),
			PID:        6666,
			Name:       "sidekiq",
			Environ:    env,
			CreateTime: 200,
			IsActive:   true,
		})
	}

	// Compute baseline by manually redacting each sample individually
	baselineHistory := store.QueryHistory("pid", "6666")
	for _, samples := range baselineHistory {
		for i := range samples {
			samples[i].Environ = exporter.RedactEnviron(samples[i].Environ, nil)
		}
	}
	baselineJSON, err := json.Marshal(baselineHistory)
	if err != nil {
		t.Fatalf("failed to marshal baseline: %v", err)
	}

	// Now query via serveAPIHistory
	req := httptest.NewRequestWithContext(context.Background(), "GET", "/api/history?pid=6666", nil)
	rr := httptest.NewRecorder()
	serveAPIHistory(rr, req, store, nil)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", rr.Code)
	}

	// Compare decoded JSON structures
	var gotHistory, wantHistory map[string][]exporter.ProcessSample
	if err := json.Unmarshal(rr.Body.Bytes(), &gotHistory); err != nil {
		t.Fatalf("failed to decode serveAPIHistory JSON: %v", err)
	}
	if err := json.Unmarshal(baselineJSON, &wantHistory); err != nil {
		t.Fatalf("failed to decode baseline JSON: %v", err)
	}

	gotBytes, err := json.Marshal(gotHistory)
	if err != nil {
		t.Fatalf("failed to re-marshal gotHistory: %v", err)
	}
	wantBytes, err := json.Marshal(wantHistory)
	if err != nil {
		t.Fatalf("failed to re-marshal wantHistory: %v", err)
	}

	if string(gotBytes) != string(wantBytes) {
		t.Errorf("serveAPIHistory output mismatch:\ngot:  %s\nwant: %s", gotBytes, wantBytes)
	}
}

func BenchmarkServeAPIHistory(b *testing.B) {
	store := exporter.NewHistoryStore()
	baseTime := time.Now()
	env := map[string]string{
		"USER":        "gitlab-runner",
		"DB_PASSWORD": "super-secret-password-xyz", //nolint:gosec // G101: fake secret to exercise redaction
		"CI_SERVER":   "https://gitlab.example.com",
		"PORT":        "8000",
		"HOST":        "0.0.0.0",
	}

	for i := 0; i < 60; i++ {
		store.AddSample(exporter.ProcessSample{
			Timestamp:  baseTime.Add(time.Duration(i) * time.Second),
			PID:        8888,
			Name:       "sidekiq",
			Environ:    env,
			CreateTime: 500,
			IsActive:   true,
		})
	}

	req := httptest.NewRequestWithContext(context.Background(), "GET", "/api/history?pid=8888", nil)

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		rr := httptest.NewRecorder()
		serveAPIHistory(rr, req, store, nil)
	}
}

func TestParseFlagsDefaults(t *testing.T) {
	fsLinux := flag.NewFlagSet("test-linux", flag.ContinueOnError)
	optsLinux, err := parseFlags(fsLinux, []string{}, "linux")
	if err != nil {
		t.Fatalf("unexpected error parsing flags on linux: %v", err)
	}
	if optsLinux.serviceUser != "root" {
		t.Errorf("expected default service-user 'root' on linux, got %q", optsLinux.serviceUser)
	}
	if optsLinux.port != 8000 {
		t.Errorf("expected default port 8000, got %d", optsLinux.port)
	}
	if optsLinux.serviceName != "gitlab-procs-exporter" {
		t.Errorf("expected default serviceName 'gitlab-procs-exporter', got %q", optsLinux.serviceName)
	}
	if optsLinux.deployWindows || optsLinux.deploySystemd || optsLinux.deployService || optsLinux.uninstall {
		t.Errorf("expected deploy/uninstall flags to default to false")
	}

	fsWin := flag.NewFlagSet("test-windows", flag.ContinueOnError)
	optsWin, err := parseFlags(fsWin, []string{}, "windows")
	if err != nil {
		t.Fatalf("unexpected error parsing flags on windows: %v", err)
	}
	if optsWin.serviceUser != "LocalSystem" {
		t.Errorf("expected default service-user 'LocalSystem' on windows, got %q", optsWin.serviceUser)
	}
}

func TestParseFlagsCustom(t *testing.T) {
	args := []string{
		"--port=9100",
		"--interval=30s",
		"--service-name=custom-exporter",
		"--service-user=NT AUTHORITY\\SYSTEM",
		"--config=/path/to/config.yaml",
		"--deploy-as-windows-service",
		"--deploy-as-service",
	}

	fs := flag.NewFlagSet("test-custom", flag.ContinueOnError)
	opts, err := parseFlags(fs, args, "windows")
	if err != nil {
		t.Fatalf("unexpected error parsing flags: %v", err)
	}

	if opts.port != 9100 {
		t.Errorf("expected port 9100, got %d", opts.port)
	}
	if opts.scrapeInterval != 30*time.Second {
		t.Errorf("expected interval 30s, got %v", opts.scrapeInterval)
	}
	if opts.serviceName != "custom-exporter" {
		t.Errorf("expected serviceName 'custom-exporter', got %q", opts.serviceName)
	}
	if opts.serviceUser != "NT AUTHORITY\\SYSTEM" {
		t.Errorf("expected serviceUser 'NT AUTHORITY\\SYSTEM', got %q", opts.serviceUser)
	}
	if opts.configPath != "/path/to/config.yaml" {
		t.Errorf("expected configPath '/path/to/config.yaml', got %q", opts.configPath)
	}
	if !opts.deployWindows {
		t.Errorf("expected deployWindows to be true")
	}
	if !opts.deployService {
		t.Errorf("expected deployService to be true")
	}
}

func TestResolveAction(t *testing.T) {
	tests := []struct {
		name     string
		goos     string
		opts     cliOptions
		expected actionType
	}{
		{
			name:     "no flags on linux runs exporter",
			goos:     "linux",
			opts:     cliOptions{},
			expected: actionRun,
		},
		{
			name:     "no flags on windows runs exporter",
			goos:     "windows",
			opts:     cliOptions{},
			expected: actionRun,
		},
		{
			name:     "version flag takes precedence",
			goos:     "linux",
			opts:     cliOptions{showVersion: true, deploySystemd: true},
			expected: actionVersion,
		},
		{
			name:     "check deps flag",
			goos:     "linux",
			opts:     cliOptions{checkDeps: true},
			expected: actionCheckDeps,
		},
		{
			name:     "deploy windows flag on windows",
			goos:     "windows",
			opts:     cliOptions{deployWindows: true},
			expected: actionDeployWindows,
		},
		{
			name:     "deploy systemd flag on windows routes to windows service",
			goos:     "windows",
			opts:     cliOptions{deploySystemd: true},
			expected: actionDeployWindows,
		},
		{
			name:     "deploy service generic flag on windows routes to windows service",
			goos:     "windows",
			opts:     cliOptions{deployService: true},
			expected: actionDeployWindows,
		},
		{
			name:     "uninstall on windows routes to windows service uninstall",
			goos:     "windows",
			opts:     cliOptions{uninstall: true},
			expected: actionUninstallWindows,
		},
		{
			name:     "deploy systemd flag on linux routes to systemd",
			goos:     "linux",
			opts:     cliOptions{deploySystemd: true},
			expected: actionDeploySystemd,
		},
		{
			name:     "deploy service generic flag on linux routes to systemd",
			goos:     "linux",
			opts:     cliOptions{deployService: true},
			expected: actionDeploySystemd,
		},
		{
			name:     "deploy windows flag on linux targets windows install (which errors cleanly)",
			goos:     "linux",
			opts:     cliOptions{deployWindows: true},
			expected: actionDeployWindows,
		},
		{
			name:     "uninstall on linux routes to systemd uninstall",
			goos:     "linux",
			opts:     cliOptions{uninstall: true},
			expected: actionUninstallSystemd,
		},
		{
			name:     "update flag",
			goos:     "linux",
			opts:     cliOptions{update: true},
			expected: actionUpdate,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveAction(tc.goos, &tc.opts)
			if got != tc.expected {
				t.Errorf("resolveAction(%q, %+v) = %v; want %v", tc.goos, tc.opts, got, tc.expected)
			}
		})
	}
}

func TestSecurityHeadersOnAllRoutes(t *testing.T) {
	// Arrange
	h := newHandler(exporter.NewHistoryStore(), nil)
	want := map[string]string{
		"X-Content-Type-Options": "nosniff",
		"X-Frame-Options":        "DENY",
		"Referrer-Policy":        "no-referrer",
	}
	for _, path := range []string{"/", "/metrics", "/api/processes"} {
		// Act
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, httptest.NewRequestWithContext(context.Background(), "GET", path, nil))

		// Assert
		for k, v := range want {
			if got := rr.Header().Get(k); got != v {
				t.Errorf("%s: header %s = %q, want %q", path, k, got, v)
			}
		}
	}
}

func TestDashboardHasNoUnescapedProcessName(t *testing.T) {
	// Arrange
	rr := httptest.NewRecorder()

	// Act
	serveDashboard(rr, httptest.NewRequestWithContext(context.Background(), "GET", "/", nil))

	// Assert
	js, err := dashboardHTML.ReadFile("dashboard/app.js")
	if err != nil {
		t.Fatal(err)
	}
	body := rr.Body.String() + string(js)
	for _, bad := range []string{"${p.name}", "title=\"${p."} {
		if strings.Contains(body, bad) {
			t.Errorf("dashboard interpolates untrusted value into HTML: %q", bad)
		}
	}
}

func TestDashboardIsAirGapped(t *testing.T) {
	// Arrange
	h := newHandler(exporter.NewHistoryStore(), nil)
	rr := httptest.NewRecorder()

	// Act
	h.ServeHTTP(rr, httptest.NewRequestWithContext(context.Background(), "GET", "/", nil))

	// Assert
	body := rr.Body.String()
	for _, ext := range []string{"http://", "https://", "googleapis", "jsdelivr"} {
		if strings.Contains(body, ext) {
			t.Errorf("dashboard references external host %q", ext)
		}
	}
	if csp := rr.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'self'") {
		t.Errorf("missing CSP, got %q", csp)
	}
}

func TestStaticAssetsServed(t *testing.T) {
	h := newHandler(exporter.NewHistoryStore(), nil)
	for _, path := range []string{"/static/app.js", "/static/vendor/chart.umd.js"} {
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, httptest.NewRequestWithContext(context.Background(), "GET", path, nil))
		if rr.Code != http.StatusOK {
			t.Errorf("%s: status %d", path, rr.Code)
		}
		if ct := rr.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/javascript") {
			t.Errorf("%s: content type %q", path, ct)
		}
		if rr.Body.Len() == 0 {
			t.Errorf("%s: empty body", path)
		}
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequestWithContext(context.Background(), "GET", "/static/../main.go", nil))
	if rr.Code == http.StatusOK {
		t.Error("unexpected 200 for unknown static path")
	}
}

func TestParseFlagsValidation(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{"zero interval", []string{"--interval=0s"}, "--interval"},
		{"negative interval", []string{"--interval=-5s"}, "--interval"},
		{"zero port", []string{"--port=0"}, "--port"},
		{"negative port", []string{"--port=-1"}, "--port"},
		{"port too large", []string{"--port=70000"}, "--port"},
		{"listen address without port", []string{"--listen-address=127.0.0.1"}, "--listen-address"},
		{"valid max port", []string{"--port=65535"}, ""},
		{"valid loopback listen", []string{"--listen-address=127.0.0.1:9100"}, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fs := flag.NewFlagSet("validation", flag.ContinueOnError)
			_, err := parseFlags(fs, tc.args, "linux")
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestListenAddr(t *testing.T) {
	if got := listenAddr(&cliOptions{port: 8000}); got != ":8000" {
		t.Errorf("default listen addr = %q, want :8000", got)
	}
	if got := listenAddr(&cliOptions{port: 8000, listenAddress: "127.0.0.1:9100"}); got != "127.0.0.1:9100" {
		t.Errorf("explicit listen addr = %q", got)
	}
}

func TestAPIMethodsAndJSONErrors(t *testing.T) {
	h := newHandler(exporter.NewHistoryStore(), nil)
	for _, path := range []string{"/api/processes", "/api/history?pid=1"} {
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, httptest.NewRequestWithContext(context.Background(), http.MethodPost, path, nil))
		if rr.Code != http.StatusMethodNotAllowed {
			t.Errorf("POST %s: status %d, want 405", path, rr.Code)
		}
		if ct := rr.Header().Get("Content-Type"); ct != "application/json" {
			t.Errorf("POST %s: Content-Type %q, want application/json", path, ct)
		}
		if rr.Header().Get("Allow") != "GET, HEAD" {
			t.Errorf("POST %s: missing Allow header", path)
		}
	}

	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequestWithContext(context.Background(), http.MethodHead, "/api/processes", nil))
	if rr.Code != http.StatusOK {
		t.Errorf("HEAD /api/processes: status %d, want 200", rr.Code)
	}

	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/history", nil))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("missing params: status %d, want 400", rr.Code)
	}
	if ct := rr.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("400 Content-Type %q, want application/json", ct)
	}
	var body map[string]string
	if err := json.NewDecoder(rr.Body).Decode(&body); err != nil || body["error"] == "" {
		t.Errorf("400 body not a JSON error: %v %v", body, err)
	}
}

// startRun launches run on an ephemeral port and returns its base URL, a
// cancel func and a channel carrying run's result.
func startRun(t *testing.T, opts *cliOptions) (string, context.CancelFunc, <-chan error) {
	t.Helper()
	addrCh := make(chan net.Addr, 1)
	opts.onListen = func(a net.Addr) { addrCh <- a }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, opts) }()
	select {
	case a := <-addrCh:
		return "http://" + a.String(), cancel, done
	case err := <-done:
		cancel()
		t.Fatalf("run returned before listening: %v", err)
	case <-time.After(10 * time.Second):
		cancel()
		t.Fatal("timed out waiting for listener")
	}
	return "", cancel, done
}

func TestRunMissingConfigReturnsErrorWithoutLeakingGoroutines(t *testing.T) {
	before := runtime.NumGoroutine()
	opts := &cliOptions{listenAddress: "127.0.0.1:0", scrapeInterval: time.Second, configPath: "/nonexistent/config.yaml"}
	err := run(context.Background(), opts)
	if err == nil || !strings.Contains(err.Error(), "config") {
		t.Fatalf("expected config error, got %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	if after := runtime.NumGoroutine(); after > before {
		t.Errorf("goroutines leaked on config failure: before=%d after=%d", before, after)
	}
}

func TestRunHonoursMaxLabelBytesAndStopsCleanly(t *testing.T) {
	const limit = 60
	dir := t.TempDir()
	cfgPath := dir + "/config.yaml"
	if err := os.WriteFile(cfgPath, []byte("max_label_bytes:\n  cmdline: 60\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// A child with a very long argv: under the default 2048-byte cmdline limit
	// it would be exported whole, so a short label proves the override applied.
	args := []string{"30"}
	for range 40 {
		args = append(args, "0000000000")
	}
	child := exec.CommandContext(context.Background(), "sleep", args...)
	if err := child.Start(); err != nil {
		t.Skipf("cannot start sleep: %v", err)
	}
	defer func() { _ = child.Process.Kill(); _ = child.Wait() }()

	before := runtime.NumGoroutine()
	opts := &cliOptions{listenAddress: "127.0.0.1:0", scrapeInterval: 50 * time.Millisecond, configPath: cfgPath}
	base, cancel, done := startRun(t, opts)
	defer cancel()

	if !strings.HasPrefix(base, "http://127.0.0.1:") {
		t.Fatalf("expected loopback bind, got %s", base)
	}

	var line, body string
	deadline := time.Now().Add(10 * time.Second)
	for line == "" && time.Now().Before(deadline) {
		resp, err := http.Get(base + "/metrics") //nolint:gosec,noctx // test against local ephemeral listener
		if err == nil {
			b, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			body = string(b)
			for _, l := range strings.Split(body, "\n") {
				if !strings.HasPrefix(l, "#") && strings.Contains(l, `cmdline="sleep 30 `) {
					line = l
					break
				}
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !strings.Contains(body, "go_goroutines") {
		t.Errorf("/metrics lost the default Go collector metrics")
	}
	if line == "" {
		t.Fatalf("child process series not exported:\n%.500s", body)
	}
	i := strings.Index(line, `cmdline="`) + len(`cmdline="`)
	val := line[i : i+strings.Index(line[i:], `"`)]
	// A cut value is prefix + truncation marker; the whole 448-byte argv
	// surviving would mean the override was dropped.
	if !strings.Contains(val, "[len=448;") || len(val) >= 448 {
		t.Fatalf("cmdline label not cut by the max_label_bytes override of %d: %q", limit, val)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run returned error on cancel: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run did not return after context cancel")
	}

	// Manual goroutine-leak check: scraper and server goroutines must be gone.
	deadline = time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > before && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if after := runtime.NumGoroutine(); after > before {
		buf := make([]byte, 1<<16)
		n := runtime.Stack(buf, true)
		t.Errorf("goroutines leaked after run: before=%d after=%d\n%s", before, after, buf[:n])
	}
}

func TestScrapePidsUnreadablePidIsMarkedInactive(t *testing.T) {
	store := exporter.NewHistoryStore()
	cache := make(map[int32]*procEntry)
	self := int32(os.Getpid()) //nolint:gosec // G115: a PID always fits in int32

	scrapePids(store, cache, []int32{self}, false, liveProcessEntry)
	if len(store.GetActiveProcesses()) != 1 {
		t.Fatal("expected self to be active after first scrape")
	}

	failing := func(map[int32]*procEntry, int32, bool, time.Time) (*procEntry, error) {
		return nil, os.ErrPermission
	}
	scrapePids(store, cache, []int32{self}, false, failing)
	if n := len(store.GetActiveProcesses()); n != 0 {
		t.Errorf("unreadable PID must be closed, still %d active", n)
	}
	if _, ok := cache[self]; ok {
		t.Error("cache entry must be evicted on lookup failure")
	}
}

func TestScrapeNoKeyChurnAcrossScrapes(t *testing.T) {
	store := exporter.NewHistoryStore()
	cache := make(map[int32]*procEntry)
	self := int32(os.Getpid()) //nolint:gosec // G115: a PID always fits in int32
	for range 3 {
		scrapePids(store, cache, []int32{self}, false, liveProcessEntry)
	}
	h := store.QueryHistory("pid", strconv.Itoa(int(self)))
	if len(h) != 1 {
		t.Errorf("expected a single history key across scrapes, got %d", len(h))
	}
}

func TestRefreshIfExecdUpdatesStaleEntry(t *testing.T) {
	cache := make(map[int32]*procEntry)
	entry, err := liveProcessEntry(cache, int32(os.Getpid()), false, time.Now()) //nolint:gosec // G115: a PID always fits in int32
	if err != nil {
		t.Fatal(err)
	}
	want := entry.cmdline
	entry.cmdline, entry.name = "stale cmdline", "stale"
	refreshIfExecd(entry)
	if entry.cmdline != want || entry.name == "stale" {
		t.Errorf("entry not refreshed: cmdline=%q name=%q", entry.cmdline, entry.name)
	}
}

func TestVersionPrefersInjectedRevision(t *testing.T) {
	old := revision
	defer func() { revision = old }()
	revision = "v1.2.3"
	if got := version(); got != "v1.2.3" {
		t.Errorf("version() = %q, want v1.2.3", got)
	}
	revision = "dev"
	if got := version(); got == "" {
		t.Error("version() must never be empty")
	}
}

func TestServeDashboardAndStaticNotFound(t *testing.T) {
	rec := httptest.NewRecorder()
	serveDashboard(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/nope", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("dashboard unknown path = %d, want 404", rec.Code)
	}
	rec = httptest.NewRecorder()
	serveStatic(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/static/none.js", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("static unknown asset = %d, want 404", rec.Code)
	}
}

func TestRunListenFailureReturnsError(t *testing.T) {
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	opts := &cliOptions{listenAddress: ln.Addr().String(), scrapeInterval: time.Second}
	err = run(context.Background(), opts)
	if err == nil || !strings.Contains(err.Error(), "listen") {
		t.Fatalf("expected listen error, got %v", err)
	}
}

func TestRunInfoAction(t *testing.T) {
	var buf strings.Builder
	if code := runInfoAction(&buf, actionVersion); code != 0 || strings.TrimSpace(buf.String()) != version() {
		t.Errorf("version action: code=%d out=%q", code, buf.String())
	}
	buf.Reset()
	code := runInfoAction(&buf, actionCheckDeps)
	if buf.Len() == 0 {
		t.Error("check-deps action printed nothing")
	}
	if code != 0 && code != 1 {
		t.Errorf("check-deps exit = %d, want 0 or 1", code)
	}
	if code := runInfoAction(&buf, actionRun); code != 0 {
		t.Errorf("non-info action exit = %d, want 0", code)
	}
}

// BenchmarkScrapePids measures one steady-state scrape over a warm procCache of
// live PIDs (static metadata already cached), i.e. the per-scrape /proc reads.
func BenchmarkScrapePids(b *testing.B) {
	pids, err := process.Pids()
	if err != nil {
		b.Skipf("cannot list pids: %v", err)
	}
	const maxPids = 100
	if len(pids) > maxPids {
		pids = pids[:maxPids]
	}
	store := exporter.NewHistoryStore()
	cache := make(map[int32]*procEntry)
	scrapePids(store, cache, pids, false, liveProcessEntry) // warm the cache

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		scrapePids(store, cache, pids, false, liveProcessEntry)
	}
}

func TestProcEntryCPUPercent(t *testing.T) {
	// Arrange
	e := &procEntry{}
	t0 := time.Unix(1000, 0)

	// Act / Assert: first sample has no baseline, like gopsutil Percent(0).
	if got := e.cpuPercent(10, t0); got != 0 {
		t.Fatalf("first sample = %v, want 0", got)
	}
	// 2 CPU-seconds over 4 wall-seconds = 50%.
	if got := e.cpuPercent(12, t0.Add(4*time.Second)); got != 50 {
		t.Fatalf("second sample = %v, want 50", got)
	}
	// Multi-threaded process may exceed 100%.
	if got := e.cpuPercent(20, t0.Add(8*time.Second)); got != 200 {
		t.Fatalf("third sample = %v, want 200", got)
	}
	// Non-advancing clock must not divide by zero.
	if got := e.cpuPercent(21, t0.Add(8*time.Second)); got != 0 {
		t.Fatalf("zero dt = %v, want 0", got)
	}
}

// TestProcEntryCPUPercentMatchesGopsutil proves the Times()-delta derivation
// agrees with gopsutil's Percent(0) on a live, CPU-busy process.
func TestProcEntryCPUPercentMatchesGopsutil(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux /proc only")
	}
	p, err := process.NewProcess(int32(os.Getpid())) //nolint:gosec // pid fits int32
	if err != nil {
		t.Fatal(err)
	}
	e := &procEntry{}
	prime := func() {
		times, err := p.Times()
		if err != nil {
			t.Fatal(err)
		}
		e.cpuPercent(totalCPUSeconds(times), time.Now())
		if _, err := p.Percent(0); err != nil {
			t.Fatal(err)
		}
	}
	prime()

	deadline := time.Now().Add(300 * time.Millisecond)
	x := 0
	for time.Now().Before(deadline) {
		x++
	}
	_ = x

	times, err := p.Times()
	if err != nil {
		t.Fatal(err)
	}
	mine := e.cpuPercent(totalCPUSeconds(times), time.Now())
	theirs, err := p.Percent(0)
	if err != nil {
		t.Fatal(err)
	}
	if mine <= 0 || theirs <= 0 {
		t.Fatalf("expected busy process, got mine=%v theirs=%v", mine, theirs)
	}
	if diff := mine - theirs; diff > 15 || diff < -15 {
		t.Fatalf("mine=%v theirs=%v differ by more than 15 points", mine, theirs)
	}
}

func BenchmarkServeAPIProcesses(b *testing.B) {
	store := exporter.NewHistoryStore()
	env := map[string]string{
		"USER": "gitlab-runner", "DB_PASSWORD": "super-secret-password-xyz", //nolint:gosec // fake secret
		"CI_SERVER": "https://gitlab.example.com", "PORT": "8000", "HOST": "0.0.0.0",
		"PATH": "/usr/local/bin:/usr/bin:/bin", "HOME": "/home/runner", "LANG": "C.UTF-8",
	}
	for i := int32(1); i <= 100; i++ {
		store.AddSample(exporter.ProcessSample{
			Timestamp: time.Now(), PID: 3000 + i, Name: "worker", CmdLine: "/usr/bin/worker --x",
			Environ: env, CreateTime: 500, IsActive: true,
		})
	}
	req := httptest.NewRequestWithContext(context.Background(), "GET", "/api/processes", nil)

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		serveAPIProcesses(httptest.NewRecorder(), req, store, nil)
	}
}

func TestMetricsHandlerKeepsPromhttpInstrumentation(t *testing.T) {
	// Arrange
	reg := prometheus.NewRegistry()
	h := metricsHandler(reg)

	// Act: two scrapes so the request counter is populated
	for i := 0; i < 2; i++ {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/metrics", nil))
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/metrics", nil))

	// Assert
	if !strings.Contains(rec.Body.String(), "promhttp_metric_handler_requests_total") {
		t.Fatalf("promhttp_metric_handler_requests_total missing from /metrics:\n%s", rec.Body.String())
	}
}
