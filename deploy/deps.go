// Package deploy implements the host-side operations exposed by the
// gitlab-procs-exporter binary through its --check-dependencies,
// --deploy-as-systemd-service, --update, and --uninstall flags: verifying
// prerequisites, installing the exporter as a systemd service, updating it
// from the latest GitHub release .deb, and removing the service.
package deploy

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"time"
)

// Module is the canonical repository path (used to build the GitHub API URL).
const Module = "github.com/rachlenko/gitlab-procs-exporter"

// binaryName is the installed binary / systemd unit base name and the .deb
// asset-name prefix.
const binaryName = "gitlab-procs-exporter"

// DefaultInterval is the scrape interval used when none is given. It is the
// single source of truth shared by the exporter's --interval flag default and
// the service installers, so a deployed service scrapes at the same rate as
// an interactive run.
const DefaultInterval = 10 * time.Second

// Test seams: host facts and process execution are routed through these so the
// root-privileged install/uninstall/update paths run against temp dirs and a
// fake runner.
var (
	goos                  = runtime.GOOS
	geteuid               = os.Geteuid
	runner  commandRunner = execRunner{}
)

// commandRunner abstracts external command execution.
type commandRunner interface {
	// LookPath resolves an executable on PATH.
	LookPath(name string) (string, error)
	// Run executes the command streaming stdout/stderr to w.
	Run(w io.Writer, name string, args ...string) error
	// Output executes the command and returns its stdout.
	Output(name string, args ...string) ([]byte, error)
}

type execRunner struct{}

func (execRunner) LookPath(name string) (string, error) { return exec.LookPath(name) }

func (execRunner) Run(w io.Writer, name string, args ...string) error {
	cmd := exec.CommandContext(context.Background(), name, args...)
	cmd.Stdout, cmd.Stderr = w, w
	return cmd.Run()
}

func (execRunner) Output(name string, args ...string) ([]byte, error) {
	return exec.CommandContext(context.Background(), name, args...).Output()
}

// absConfigPath makes a --config path absolute. A Windows service starts with
// System32 as its working directory, so a relative path would silently point
// at the wrong place.
func absConfigPath(p string) (string, error) {
	if p == "" {
		return "", nil
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", fmt.Errorf("resolving config path %q: %w", p, err)
	}
	return abs, nil
}

// Status is the outcome of a single dependency check.
type Status int

const (
	// StatusOK means the requirement is satisfied.
	StatusOK Status = iota
	// StatusWarn means the requirement is non-fatal but worth attention.
	StatusWarn
	// StatusFail means a required dependency is missing or unusable.
	StatusFail
)

func (s Status) String() string {
	switch s {
	case StatusOK:
		return "OK"
	case StatusWarn:
		return "WARN"
	default:
		return "FAIL"
	}
}

func (s Status) mark() string {
	switch s {
	case StatusOK:
		return "✓"
	case StatusWarn:
		return "!"
	default:
		return "✗"
	}
}

// CheckResult records the outcome of one prerequisite check.
type CheckResult struct {
	Name   string
	Status Status
	Detail string
}

// CheckDependencies verifies the prerequisites for the dpkg-based lifecycle.
// On a Debian/systemd host, dpkg and systemd are part of the base system and
// root is enforced when an operation runs, so the only non-guaranteed
// dependency is a downloader (curl or wget) used by --update to fetch the
// release .deb.
func CheckDependencies() []CheckResult {
	if _, err := runner.LookPath("curl"); err == nil {
		return []CheckResult{{Name: "downloader", Status: StatusOK, Detail: "curl found"}}
	}
	if _, err := runner.LookPath("wget"); err == nil {
		return []CheckResult{{Name: "downloader", Status: StatusOK, Detail: "wget found"}}
	}
	return []CheckResult{{
		Name:   "downloader",
		Status: StatusFail,
		Detail: "need curl or wget for --update; install with: apt-get install -y curl",
	}}
}

// AllPassed reports whether no result is StatusFail (warnings are allowed).
func AllPassed(results []CheckResult) bool {
	for _, r := range results {
		if r.Status == StatusFail {
			return false
		}
	}
	return true
}

// PrintResults writes a human-readable report and summary to w.
func PrintResults(w io.Writer, results []CheckResult) {
	bw := bufio.NewWriter(w)
	defer func() { _ = bw.Flush() }()

	fmt.Fprintf(bw, "Checking prerequisites for %s\n\n", binaryName)
	for _, r := range results {
		fmt.Fprintf(bw, "  %s %-20s %s\n", r.Status.mark(), r.Name, r.Detail)
	}
	_, _ = fmt.Fprintln(bw)
	if AllPassed(results) {
		_, _ = fmt.Fprintln(bw, "All required dependencies satisfied.")
	} else {
		_, _ = fmt.Fprintln(bw, "Missing required dependencies — resolve the ✗ items above.")
	}
}
