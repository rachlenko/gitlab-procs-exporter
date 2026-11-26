package main

import "testing"

func TestRunDelegatesExitCodes(t *testing.T) {
	if code := run([]string{"-h"}); code != 0 {
		t.Errorf("help exit = %d, want 0", code)
	}
	if code := run([]string{"-nosuchflag"}); code != 2 {
		t.Errorf("bad flag exit = %d, want 2", code)
	}
}
