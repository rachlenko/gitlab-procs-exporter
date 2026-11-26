package deploy

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
)

// fakeRunner records commands and returns scripted results.
type fakeRunner struct {
	calls     []string
	missing   map[string]bool   // binaries LookPath cannot find
	failOn    map[string]error  // "name arg0 arg1" prefix -> error
	outputs   map[string]string // "name arg0 arg1" -> Output result
	outputErr map[string]error
}

func (f *fakeRunner) LookPath(name string) (string, error) {
	if f.missing[name] {
		return "", errors.New("not found: " + name)
	}
	return "/usr/bin/" + name, nil
}

func (f *fakeRunner) Run(_ io.Writer, name string, args ...string) error {
	key := strings.TrimSpace(name + " " + strings.Join(args, " "))
	f.calls = append(f.calls, key)
	for prefix, err := range f.failOn {
		if strings.Contains(key, prefix) {
			return err
		}
	}
	return nil
}

func (f *fakeRunner) Output(name string, args ...string) ([]byte, error) {
	key := strings.TrimSpace(name + " " + strings.Join(args, " "))
	f.calls = append(f.calls, key)
	if err, ok := f.outputErr[key]; ok {
		return nil, err
	}
	return []byte(f.outputs[key]), nil
}

func (f *fakeRunner) called(substr string) bool {
	for _, c := range f.calls {
		if strings.Contains(c, substr) {
			return true
		}
	}
	return false
}

// useFakeHost swaps the host seams for the duration of the test: Linux, root,
// a temp systemd dir, and the given runner.
func useFakeHost(t *testing.T, r commandRunner) string {
	t.Helper()
	oGoos, oEuid, oRunner, oDir := goos, geteuid, runner, systemdDir
	t.Cleanup(func() { goos, geteuid, runner, systemdDir = oGoos, oEuid, oRunner, oDir })
	goos = "linux"
	geteuid = func() int { return 0 }
	runner = r
	systemdDir = t.TempDir()
	return systemdDir
}

var errBoom = fmt.Errorf("boom")
