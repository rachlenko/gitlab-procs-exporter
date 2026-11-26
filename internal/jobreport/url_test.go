package jobreport

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHumanDur(t *testing.T) {
	cases := map[int64]string{-5: "0s", 0: "0s", 7: "7s", 60: "1m00s", 125: "2m05s"}
	for in, want := range cases {
		if got := humanDur(in); got != want {
			t.Errorf("humanDur(%d) = %q, want %q", in, got, want)
		}
	}
}

func TestFirstNonEmptyAndIndent(t *testing.T) {
	if firstNonEmpty("a", "b") != "a" || firstNonEmpty("", "b") != "b" {
		t.Error("firstNonEmpty wrong")
	}
	if got := indent("x\ny\n", "  "); got != "  x\n  y\n" {
		t.Errorf("indent = %q", got)
	}
}

func TestPrintJobSectionFull(t *testing.T) {
	j := JobInfo{
		JobID: "42", JobSlug: "build-slug", Pipeline: "7", Project: "proj",
		Runner: "runner", Shard: "glrtr-x", SystemID: "r_1", Executor: "kubernetes",
		Namespace: "ns", Pod: "pod-1",
		StartEpoch: 1000, EndEpoch: 1125,
		Failed: true, FailMsg: "exit code 1",
		Phases:      []Phase{{Name: "step_script", Start: 1000, End: 1100}},
		CrashKill:   true,
		KilledNames: []string{"ds1"}, KillPIDs: []string{"99"},
		CoreCmdline: "ds --run", CrashFrames: []string{"#0 main"},
		Artifacts: map[string]string{"a.zip": "https://x/a.zip"},
	}
	out := captureStdout(t, func() { printJobSection(j) })
	for _, want := range []string{
		"Parsed from job.log", "42", "build-slug", "runner glrtr-x", "ns/pod-1",
		"2m05s", "FAILED  (exit code 1)", "Phase timings", "step_script", "1m40s",
		"Crash / kill analysis", "force-killed", "killed: ds1", "kill pids: 99",
		"core dump from: ds --run", "#0 main", "Artifacts", "a.zip",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

func TestPrintJobSectionOK(t *testing.T) {
	out := captureStdout(t, func() {
		printJobSection(JobInfo{JobName: "n", StartEpoch: 1, EndEpoch: 2})
	})
	if !strings.Contains(out, "ok / no failure marker") {
		t.Errorf("want ok result:\n%s", out)
	}
	if strings.Contains(out, "Phase timings") || strings.Contains(out, "Crash") {
		t.Errorf("unexpected optional sections:\n%s", out)
	}
}

func TestRunURLLocalLog(t *testing.T) {
	srv := fakeProm(t, []string{"10.0.0.1"}, false)
	var err error
	out := captureStdout(t, func() { err = runURL(srv.URL, "testdata/job.log", 3) })
	if err != nil {
		t.Fatalf("runURL: %v", err)
	}
	for _, want := range []string{"Parsed from job.log", "Prometheus top-3 process report", "By CPU"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

func TestRunURLFleetFallbackAndMultiNode(t *testing.T) {
	cases := []struct {
		name  string
		nodes []string
		want  string
	}{
		{"fallback", nil, "FLEET-WIDE FALLBACK"},
		{"multi", []string{"a", "b"}, "seen on multiple nodes"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := fakeProm(t, c.nodes, false)
			var err error
			out := captureStdout(t, func() { err = runURL(srv.URL, "testdata/job.log", 2) })
			if err != nil {
				t.Fatalf("runURL: %v", err)
			}
			if !strings.Contains(out, c.want) {
				t.Errorf("missing %q in:\n%s", c.want, out)
			}
		})
	}
}

func TestRunURLNoWindow(t *testing.T) {
	logSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("nothing useful here\n"))
	}))
	defer logSrv.Close()
	var err error
	out := captureStdout(t, func() { err = runURL("http://127.0.0.1:1", logSrv.URL+"/x/job.log", 3) })
	if err != nil {
		t.Fatalf("runURL: %v", err)
	}
	if !strings.Contains(out, "could not determine the job window") {
		t.Errorf("want no-window message:\n%s", out)
	}
}

func TestRunURLFetchError(t *testing.T) {
	if err := runURL("http://127.0.0.1:1", "testdata/does-not-exist.log", 3); err == nil {
		t.Fatal("want error for missing log")
	}
}
