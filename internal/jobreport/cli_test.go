package jobreport

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestParseFlagsPositionalAndFlagOrder(t *testing.T) {
	// Flags must apply whether they come before or after the positional job-log
	// source — Go's flag package alone stops at the first positional.
	cases := []struct {
		name string
		argv []string
	}{
		{"flags before url", []string{"-prom", "https://p.example/", "-top", "9", "https://h/job.log"}},
		{"flags after url", []string{"https://h/job.log", "-prom", "https://p.example/", "-top", "9"}},
		{"flags around url", []string{"-prom", "https://p.example/", "https://h/job.log", "-top", "9"}},
		{"equals form", []string{"https://h/job.log", "-prom=https://p.example/", "-top=9"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg, err := parseFlags(c.argv)
			if err != nil {
				t.Fatalf("parseFlags: %v", err)
			}
			if cfg.jobURL != "https://h/job.log" {
				t.Errorf("jobURL = %q, want https://h/job.log", cfg.jobURL)
			}
			if cfg.promURL != "https://p.example/" {
				t.Errorf("promURL = %q, want https://p.example/", cfg.promURL)
			}
			if cfg.topN != 9 {
				t.Errorf("topN = %d, want 9", cfg.topN)
			}
		})
	}
}

func TestParseWindowArg(t *testing.T) {
	t.Run("relative", func(t *testing.T) {
		s, e, err := parseWindow("10m")
		if err != nil {
			t.Fatalf("parseWindow: %v", err)
		}
		if e-s != 600 {
			t.Errorf("span = %ds, want 600", e-s)
		}
	})
	t.Run("absolute ok", func(t *testing.T) {
		s, e, err := parseWindow("100..200")
		if err != nil {
			t.Fatalf("parseWindow: %v", err)
		}
		if s != 100 || e != 200 {
			t.Errorf("got %d..%d, want 100..200", s, e)
		}
	})
	t.Run("absolute reversed rejected", func(t *testing.T) {
		if _, _, err := parseWindow("200..100"); err == nil {
			t.Error("parseWindow(200..100): want error, got nil")
		}
	})
	t.Run("absolute equal rejected", func(t *testing.T) {
		if _, _, err := parseWindow("100..100"); err == nil {
			t.Error("parseWindow(100..100): want error, got nil")
		}
	})
}

func TestParseFlagsLocalFilePositional(t *testing.T) {
	cfg, err := parseFlags([]string{"testdata/job.log", "-top", "3"})
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}
	if cfg.jobURL != "testdata/job.log" {
		t.Errorf("jobURL = %q, want testdata/job.log", cfg.jobURL)
	}
	if cfg.topN != 3 {
		t.Errorf("topN = %d, want 3", cfg.topN)
	}
}

// captureStdout runs fn with os.Stdout redirected and returns what it printed.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	os.Stdout = w
	done := make(chan string)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()
	defer func() { os.Stdout = old }()
	fn()
	_ = w.Close()
	os.Stdout = old
	return <-done
}

// fakeProm serves just enough of the Prometheus HTTP API for report/run.
// nodes controls the resolveNodeByJobID answer; empty=true yields NO DATA.
func fakeProm(t *testing.T, nodes []string, empty bool) *httptest.Server {
	t.Helper()
	ok := func(w http.ResponseWriter, result string) {
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":` + result + `}}`))
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("query")
		switch {
		case strings.HasPrefix(q, "count(gitlab_process_resident_memory_bytes"):
			if empty {
				ok(w, `[]`)
				return
			}
			ok(w, `[{"metric":{},"value":[1,"3"]}]`)
		case strings.HasPrefix(q, "count by (node_ip)"):
			var parts []string
			for _, n := range nodes {
				parts = append(parts, `{"metric":{"node_ip":"`+n+`"},"values":[[1,"1"]]}`)
			}
			ok(w, "["+strings.Join(parts, ",")+"]")
		case strings.HasPrefix(q, "gitlab_process_info"):
			ok(w, `[{"metric":{"node_ip":"10.0.0.1","pid":"11","cmdline":"/builds/glrtr-x/3/p/run.sh JOB_ID=42","environ":"CI_JOB_NAME=build,CI_PIPELINE_ID=7"},"values":[[1,"1"]]}]`)
		case strings.HasPrefix(q, "topk("):
			ok(w, `[{"metric":{"name":"gcc","pid":"11","node_ip":"10.0.0.1"},"value":[1,"2097152"]},`+
				`{"metric":{"name":"ld","pid":"12","node_ip":"10.0.0.1"},"value":[1,"4194304"]},`+
				`{"metric":{"name":"bad","pid":"13","node_ip":"10.0.0.1"},"value":[1]}]`)
		default:
			http.Error(w, "unexpected query "+q, http.StatusBadRequest)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestStepFor(t *testing.T) {
	cases := []struct{ start, end, want int64 }{
		{0, 60, 15},    // floor
		{0, 900, 30},   // 900/30
		{0, 3600, 120}, // scales with window
	}
	for _, c := range cases {
		if got := stepFor(c.start, c.end); got != c.want {
			t.Errorf("stepFor(%d,%d) = %d, want %d", c.start, c.end, got, c.want)
		}
	}
}

func TestFdate(t *testing.T) {
	if got := fdate(0); got != "1970-01-01 00:00:00" {
		t.Errorf("fdate(0) = %q", got)
	}
}

func TestRenderRows(t *testing.T) {
	rows := []topRow{
		{Name: "gcc", PID: "11", Val: 2, Meta: ProcMeta{JobName: "build", Cmdline: "gcc -c x.c"}},
		{Name: "ld", PID: "12", Val: 4, Meta: ProcMeta{Cmdline: "/usr/bin/ld -o out"}},
	}
	out := renderRows(rows, "job", func(r topRow) string { return num(r.Val, 1) + " u" }, "metric", 60)
	for _, want := range []string{"#", "proc", "pid", "metric", "job", "gcc", "ld", "2 u", "4 u", "build"} {
		if !strings.Contains(out, want) {
			t.Errorf("renderRows output missing %q:\n%s", want, out)
		}
	}
}

func TestEnvOrAndEnvInt(t *testing.T) {
	t.Setenv("JR_TEST_STR", "")
	if got := envOr("JR_TEST_STR", "def"); got != "def" {
		t.Errorf("envOr empty = %q, want def", got)
	}
	t.Setenv("JR_TEST_STR", "val")
	if got := envOr("JR_TEST_STR", "def"); got != "val" {
		t.Errorf("envOr set = %q, want val", got)
	}
	t.Setenv("JR_TEST_INT", "")
	if got := envInt("JR_TEST_INT", 5); got != 5 {
		t.Errorf("envInt unset = %d, want 5", got)
	}
	t.Setenv("JR_TEST_INT", "9")
	if got := envInt("JR_TEST_INT", 5); got != 9 {
		t.Errorf("envInt valid = %d, want 9", got)
	}
	t.Setenv("JR_TEST_INT", "nope")
	if got := envInt("JR_TEST_INT", 5); got != 5 {
		t.Errorf("envInt invalid = %d, want fallback 5", got)
	}
}

func TestParseWindowErrors(t *testing.T) {
	for _, w := range []string{"x", "..", "a..5", "5..b", "xm", "10q", ""} {
		if _, _, err := parseWindow(w); err == nil {
			t.Errorf("parseWindow(%q): want error", w)
		}
	}
	for _, w := range []string{"30s", "2h", "1d"} {
		if _, _, err := parseWindow(w); err != nil {
			t.Errorf("parseWindow(%q): %v", w, err)
		}
	}
}

func TestIsLocalFile(t *testing.T) {
	if !isLocalFile("testdata/job.log") {
		t.Error("existing file not detected")
	}
	if !isLocalFile("file://testdata/job.log") {
		t.Error("file:// prefix not handled")
	}
	if isLocalFile("testdata") {
		t.Error("directory must not count as a file")
	}
	if isLocalFile("testdata/missing.log") {
		t.Error("missing file must not count")
	}
}

func TestReportGolden(t *testing.T) {
	srv := fakeProm(t, nil, false)
	c := newPromClient(srv.URL)
	var err error
	out := captureStdout(t, func() { err = report(c, "all", "all", 1000, 1600, 5) })
	if err != nil {
		t.Fatalf("report: %v", err)
	}
	for _, want := range []string{
		"By CPU (cpu-seconds consumed):",
		"By memory (peak RSS):",
		"By I/O (total read+write, excluding reaped children):",
		"gcc", "ld",
		"2 MiB", "4 MiB",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("report output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "bad") {
		t.Errorf("row with malformed value must be skipped:\n%s", out)
	}
	// ld (4 MiB) outranks gcc (2 MiB) in the memory table.
	mem := out[strings.Index(out, "By memory"):]
	if strings.Index(mem, "ld") > strings.Index(mem, "gcc") {
		t.Errorf("rows not sorted by value desc:\n%s", mem)
	}
}

func TestReportNoData(t *testing.T) {
	srv := fakeProm(t, nil, true)
	var err error
	out := captureStdout(t, func() { err = report(newPromClient(srv.URL), "all", "all", 0, 600, 5) })
	if err != nil {
		t.Fatalf("report: %v", err)
	}
	if !strings.Contains(out, "NO DATA") {
		t.Errorf("want NO DATA message, got %q", out)
	}
}

func TestReportUpstreamError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusBadRequest)
	}))
	defer srv.Close()
	if err := report(newPromClient(srv.URL), "all", "all", 0, 600, 5); err == nil {
		t.Fatal("want error from failing upstream")
	}
}

func TestRunNodeResolution(t *testing.T) {
	cases := []struct {
		name  string
		nodes []string
		want  string
	}{
		{"single node resolved", []string{"10.0.0.1"}, "resolved from CI_JOB_ID"},
		{"multiple nodes", []string{"10.0.0.1", "10.0.0.2"}, "seen on multiple nodes"},
		{"not found", nil, "not found in gitlab_process_info"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := fakeProm(t, c.nodes, false)
			var err error
			out := captureStdout(t, func() {
				err = run(config{promURL: srv.URL, proc: "all", node: "all", window: "10m", topN: 3, jobID: "42"})
			})
			if err != nil {
				t.Fatalf("run: %v", err)
			}
			if !strings.Contains(out, c.want) {
				t.Errorf("output missing %q:\n%s", c.want, out)
			}
			if !strings.Contains(out, "job=42") {
				t.Errorf("scope line missing job id:\n%s", out)
			}
		})
	}
}

func TestRunBadWindow(t *testing.T) {
	if err := run(config{promURL: "http://127.0.0.1:1", proc: "all", node: "all", window: "zz", topN: 3}); err == nil {
		t.Fatal("want error for bad window")
	}
}

func TestMainExitCodes(t *testing.T) {
	srv := fakeProm(t, nil, false)
	t.Setenv("PROMETHEUS_URL", "")
	t.Setenv("JOBREPORT_URL", "")
	t.Setenv("CI_JOB_ID", "")
	t.Setenv("JOBREPORT_WINDOW", "")
	t.Setenv("JOBREPORT_PROC", "")
	t.Setenv("JOBREPORT_NODE", "")
	t.Setenv("JOBREPORT_TOP", "")

	if code := Main([]string{"-h"}); code != 0 {
		t.Errorf("help exit = %d, want 0", code)
	}
	if code := Main([]string{"-nosuchflag"}); code != 2 {
		t.Errorf("bad flag exit = %d, want 2", code)
	}
	var code int
	captureStdout(t, func() { code = Main([]string{"-prom", srv.URL, "-top", "2"}) })
	if code != 0 {
		t.Errorf("success exit = %d, want 0", code)
	}
	captureStdout(t, func() { code = Main([]string{"-prom", srv.URL, "-window", "bogus"}) })
	if code != 1 {
		t.Errorf("runtime error exit = %d, want 1", code)
	}
}
