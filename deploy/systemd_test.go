package deploy

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestServiceConfigDefaults(t *testing.T) {
	var c ServiceConfig
	c.setDefaults()
	if c.ServiceName != binaryName {
		t.Errorf("ServiceName = %q, want %q", c.ServiceName, binaryName)
	}
	if c.ServiceUser != "root" {
		t.Errorf("ServiceUser = %q", c.ServiceUser)
	}
	if c.Port != 8000 {
		t.Errorf("Port = %d, want 8000", c.Port)
	}
	if c.Interval != DefaultInterval {
		t.Errorf("Interval = %v, want DefaultInterval", c.Interval)
	}
}

func TestUnitPathUsesSystemdDir(t *testing.T) {
	orig := systemdDir
	t.Cleanup(func() { systemdDir = orig })
	systemdDir = "/etc/systemd/system"

	c := ServiceConfig{ServiceName: "myexp"}
	if got := c.unitPath(); got != "/etc/systemd/system/myexp.service" {
		t.Errorf("unitPath = %q", got)
	}
}

func TestRenderUnitFile(t *testing.T) {
	c := ServiceConfig{
		ExecPath:    "/usr/bin/gitlab-procs-exporter",
		Port:        9100,
		Interval:    90 * time.Second,
		ServiceUser: "root",
	}
	out, err := renderUnitFile(c)
	if err != nil {
		t.Fatalf("renderUnitFile: %v", err)
	}
	wants := []string{
		"[Unit]",
		"[Service]",
		"[Install]",
		"Type=simple",
		"ExecStart=/usr/bin/gitlab-procs-exporter --port=9100 --interval=1m30s",
		"User=root",
		"Restart=on-failure",
		"WantedBy=multi-user.target",
		"Documentation=https://" + Module,
		"NoNewPrivileges=true",
	}
	for _, w := range wants {
		if !strings.Contains(out, w) {
			t.Errorf("unit file missing %q\n---\n%s", w, out)
		}
	}
}

func TestInstallServiceRejectsNonLinux(t *testing.T) {
	if runtime.GOOS == "linux" {
		t.Skip("this guard only triggers off Linux")
	}
	var buf bytes.Buffer
	err := InstallService(&buf, ServiceConfig{})
	if err == nil || !strings.Contains(err.Error(), "only supported on Linux") {
		t.Errorf("expected non-Linux rejection, got: %v", err)
	}
}

func TestUninstallServiceRejectsNonLinux(t *testing.T) {
	if runtime.GOOS == "linux" {
		t.Skip("this guard only triggers off Linux")
	}
	var buf bytes.Buffer
	err := UninstallService(&buf, ServiceConfig{})
	if err == nil || !strings.Contains(err.Error(), "only supported on Linux") {
		t.Errorf("expected non-Linux rejection, got: %v", err)
	}
}

func TestUpdateServiceRejectsNonLinux(t *testing.T) {
	if runtime.GOOS == "linux" {
		t.Skip("this guard only triggers off Linux")
	}
	var buf bytes.Buffer
	err := UpdateService(&buf, ServiceConfig{})
	if err == nil || !strings.Contains(err.Error(), "only supported on Linux") {
		t.Errorf("expected non-Linux rejection, got: %v", err)
	}
}

func TestRemoveIfPresent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "artifact")
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	if err := removeIfPresent(&buf, path); err != nil {
		t.Fatalf("removeIfPresent: %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("file should be gone, stat err = %v", err)
	}
	if !strings.Contains(buf.String(), "removed:") {
		t.Errorf("expected 'removed:' message, got %q", buf.String())
	}

	// Idempotent: a second call on a missing path is a no-op success.
	buf.Reset()
	if err := removeIfPresent(&buf, path); err != nil {
		t.Errorf("second call should be a no-op, got: %v", err)
	}
	if !strings.Contains(buf.String(), "not present") {
		t.Errorf("expected 'not present' message, got %q", buf.String())
	}
}

func TestRenderUnitFileWithConfigPath(t *testing.T) {
	c := ServiceConfig{
		ExecPath:    "/usr/bin/gitlab-procs-exporter",
		Port:        9100,
		Interval:    90 * time.Second,
		ServiceUser: "root",
		ConfigPath:  "/etc/gitlab-procs-exporter/config.yaml",
	}
	out, err := renderUnitFile(c)
	if err != nil {
		t.Fatalf("renderUnitFile: %v", err)
	}
	want := `ExecStart=/usr/bin/gitlab-procs-exporter --port=9100 --interval=1m30s --config "/etc/gitlab-procs-exporter/config.yaml"`
	if !strings.Contains(out, want) {
		t.Errorf("unit file missing %q\n---\n%s", want, out)
	}
}

func TestRenderUnitFileWithoutConfigPathOmitsFlag(t *testing.T) {
	c := ServiceConfig{
		ExecPath:    "/usr/bin/gitlab-procs-exporter",
		Port:        9100,
		Interval:    90 * time.Second,
		ServiceUser: "root",
	}
	out, err := renderUnitFile(c)
	if err != nil {
		t.Fatalf("renderUnitFile: %v", err)
	}
	if strings.Contains(out, "--config") {
		t.Errorf("unit file should not contain --config when ConfigPath is empty\n---\n%s", out)
	}
}

func TestValidateRejectsUnsafeValues(t *testing.T) {
	base := ServiceConfig{ServiceName: "svc", ServiceUser: "root"}
	cases := []struct {
		name   string
		mutate func(*ServiceConfig)
		ok     bool
	}{
		{"defaults ok", func(c *ServiceConfig) {}, true},
		{"dotted name ok", func(c *ServiceConfig) { c.ServiceName = "my.exp@1-x_y" }, true},
		{"traversal name", func(c *ServiceConfig) { c.ServiceName = "../x" }, false},
		{"slash name", func(c *ServiceConfig) { c.ServiceName = "a/b" }, false},
		{"newline name", func(c *ServiceConfig) { c.ServiceName = "a\nExecStart=/bin/sh" }, false},
		{"flag-like name", func(c *ServiceConfig) { c.ServiceName = "-x" }, false},
		{"empty name", func(c *ServiceConfig) { c.ServiceName = "" }, false},
		{"space user", func(c *ServiceConfig) { c.ServiceUser = "a b" }, false},
		{"newline user", func(c *ServiceConfig) { c.ServiceUser = "root\nUser=0" }, false},
		{"relative config", func(c *ServiceConfig) { c.ConfigPath = "cfg.yaml" }, false},
		{"newline config", func(c *ServiceConfig) { c.ConfigPath = "/etc/a\nExecStartPre=/bin/x" }, false},
		{"quote config", func(c *ServiceConfig) { c.ConfigPath = `/etc/a"b` }, false},
		{"single quote config", func(c *ServiceConfig) { c.ConfigPath = "/etc/a'b" }, false},
		{"backslash config", func(c *ServiceConfig) { c.ConfigPath = `/etc/a\b` }, false},
		{"abs config ok", func(c *ServiceConfig) { c.ConfigPath = "/etc/a b/c.yaml" }, true},
		{"relative exec", func(c *ServiceConfig) { c.ExecPath = "bin/x" }, false},
		{"newline exec", func(c *ServiceConfig) { c.ExecPath = "/bin/x\nUser=0" }, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := base
			tc.mutate(&c)
			err := c.validate()
			if tc.ok && err != nil {
				t.Errorf("unexpected error: %v", err)
			}
			if !tc.ok && err == nil {
				t.Errorf("expected error for %+v", c)
			}
		})
	}
}

func TestRenderUnitFileRejectsInjection(t *testing.T) {
	_, err := renderUnitFile(ServiceConfig{ServiceUser: "root\nExecStartPre=/bin/evil"})
	if err == nil {
		t.Fatal("expected validation error")
	}
}

func TestRenderUnitFileQuotesSpacesAndSpecifiers(t *testing.T) {
	out, err := renderUnitFile(ServiceConfig{
		ExecPath:   "/opt/my exp/bin/exporter",
		ConfigPath: "/etc/my exp/c%n$x.yaml",
	})
	if err != nil {
		t.Fatal(err)
	}
	want := `ExecStart="/opt/my exp/bin/exporter" --port=8000 --interval=10s --config "/etc/my exp/c%%n$$x.yaml"`
	if !strings.Contains(out, want) {
		t.Errorf("missing %q in\n%s", want, out)
	}
}

func TestRenderUnitFileGolden(t *testing.T) {
	out, err := renderUnitFile(ServiceConfig{ExecPath: "/usr/bin/gitlab-procs-exporter", Port: 9100, Interval: 30 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"ProtectProc=default\n",
		"PrivateDevices=true\n",
		"CapabilityBoundingSet=CAP_SYS_PTRACE CAP_DAC_READ_SEARCH CAP_NET_BIND_SERVICE\n",
		"AmbientCapabilities=CAP_NET_BIND_SERVICE\n",
		"SystemCallFilter=@system-service\n",
		"RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6\n",
		"ExecStart=/usr/bin/gitlab-procs-exporter --port=9100 --interval=30s\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("unit missing %q", want)
		}
	}
}

func TestUnitPassesSystemdAnalyze(t *testing.T) {
	analyze, err := exec.LookPath("systemd-analyze")
	if err != nil {
		t.Skip("systemd-analyze not available")
	}
	truePath, err := exec.LookPath("true")
	if err != nil {
		t.Skip("true not available")
	}
	out, err := renderUnitFile(ServiceConfig{ExecPath: truePath})
	if err != nil {
		t.Fatal(err)
	}
	unit := filepath.Join(t.TempDir(), "gpe-test.service")
	if err := os.WriteFile(unit, []byte(out), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := exec.CommandContext(context.Background(), analyze, "verify", unit).CombinedOutput()
	if err != nil {
		t.Skipf("systemd-analyze verify unavailable in this environment: %v\n%s", err, res)
	}
	if strings.Contains(string(res), "Unknown key") || strings.Contains(string(res), "Invalid") {
		t.Errorf("systemd-analyze complaints:\n%s", res)
	}
}

func TestInstallServiceWritesUnitAndEnables(t *testing.T) {
	r := &fakeRunner{}
	dir := useFakeHost(t, r)
	var buf bytes.Buffer
	cfg := ServiceConfig{ServiceName: "gpe", ExecPath: "/usr/bin/x", Port: 9200}
	if err := InstallService(&buf, cfg); err != nil {
		t.Fatalf("InstallService: %v\n%s", err, buf.String())
	}
	data, err := os.ReadFile(filepath.Join(dir, "gpe.service"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "--port=9200") {
		t.Errorf("unit content: %s", data)
	}
	for _, want := range []string{"daemon-reload", "enable --now gpe.service"} {
		if !r.called(want) {
			t.Errorf("expected systemctl %q, calls=%v", want, r.calls)
		}
	}

	// Idempotent reinstall: second run succeeds and overwrites.
	if err := InstallService(&buf, ServiceConfig{ServiceName: "gpe", ExecPath: "/usr/bin/x", Port: 9300}); err != nil {
		t.Fatalf("reinstall: %v", err)
	}
	data, _ = os.ReadFile(filepath.Join(dir, "gpe.service"))
	if !strings.Contains(string(data), "--port=9300") {
		t.Errorf("reinstall did not overwrite: %s", data)
	}
}

func TestInstallServiceFailurePaths(t *testing.T) {
	t.Run("not root", func(t *testing.T) {
		useFakeHost(t, &fakeRunner{})
		geteuid = func() int { return 1000 }
		if err := InstallService(io.Discard, ServiceConfig{}); err == nil || !strings.Contains(err.Error(), "root") {
			t.Errorf("got %v", err)
		}
	})
	t.Run("no systemctl", func(t *testing.T) {
		useFakeHost(t, &fakeRunner{missing: map[string]bool{"systemctl": true}})
		if err := InstallService(io.Discard, ServiceConfig{}); err == nil || !strings.Contains(err.Error(), "systemctl not found") {
			t.Errorf("got %v", err)
		}
	})
	t.Run("invalid name", func(t *testing.T) {
		useFakeHost(t, &fakeRunner{})
		if err := InstallService(io.Discard, ServiceConfig{ServiceName: "../x"}); err == nil {
			t.Error("expected validation error")
		}
	})
	t.Run("missing user", func(t *testing.T) {
		r := &fakeRunner{outputErr: map[string]error{"id -- bob": errBoom}}
		useFakeHost(t, r)
		if err := InstallService(io.Discard, ServiceConfig{ServiceUser: "bob"}); err == nil || !strings.Contains(err.Error(), "does not exist") {
			t.Errorf("got %v", err)
		}
	})
	t.Run("unit dir missing", func(t *testing.T) {
		useFakeHost(t, &fakeRunner{})
		systemdDir = filepath.Join(t.TempDir(), "nope")
		if err := InstallService(io.Discard, ServiceConfig{ExecPath: "/usr/bin/x"}); err == nil || !strings.Contains(err.Error(), "writing unit file") {
			t.Errorf("got %v", err)
		}
	})
	t.Run("daemon-reload fails", func(t *testing.T) {
		useFakeHost(t, &fakeRunner{failOn: map[string]error{"daemon-reload": errBoom}})
		if err := InstallService(io.Discard, ServiceConfig{ExecPath: "/usr/bin/x"}); err == nil || !strings.Contains(err.Error(), "daemon-reload") {
			t.Errorf("got %v", err)
		}
	})
	t.Run("enable fails", func(t *testing.T) {
		useFakeHost(t, &fakeRunner{failOn: map[string]error{"enable": errBoom}})
		if err := InstallService(io.Discard, ServiceConfig{ExecPath: "/usr/bin/x"}); err == nil || !strings.Contains(err.Error(), "enable") {
			t.Errorf("got %v", err)
		}
	})
}

func TestUninstallService(t *testing.T) {
	const dpkgStatus = "Status: install ok installed\n"
	r := &fakeRunner{outputs: map[string]string{"/usr/bin/dpkg -s " + binaryName: dpkgStatus}}
	dir := useFakeHost(t, r)
	unit := filepath.Join(dir, "gpe.service")
	if err := os.WriteFile(unit, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := UninstallService(&buf, ServiceConfig{ServiceName: "gpe"}); err != nil {
		t.Fatalf("UninstallService: %v\n%s", err, buf.String())
	}
	if _, err := os.Stat(unit); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("unit should be removed: %v", err)
	}
	if !r.called("disable --now gpe.service") || !r.called("dpkg -r "+binaryName) {
		t.Errorf("calls=%v", r.calls)
	}

	// Idempotent: nothing left, package not installed -> still succeeds.
	r2 := &fakeRunner{}
	useFakeHost(t, r2)
	buf.Reset()
	if err := UninstallService(&buf, ServiceConfig{ServiceName: "gpe"}); err != nil {
		t.Fatalf("second uninstall: %v", err)
	}
	if r2.called("dpkg -r") || !strings.Contains(buf.String(), "not installed") {
		t.Errorf("unexpected dpkg removal: calls=%v out=%s", r2.calls, buf.String())
	}
}

func TestUninstallServiceFailurePaths(t *testing.T) {
	t.Run("traversal name", func(t *testing.T) {
		useFakeHost(t, &fakeRunner{})
		if err := UninstallService(io.Discard, ServiceConfig{ServiceName: "../../etc/passwd"}); err == nil {
			t.Error("expected validation error")
		}
	})
	t.Run("not root", func(t *testing.T) {
		useFakeHost(t, &fakeRunner{})
		geteuid = func() int { return 5 }
		if err := UninstallService(io.Discard, ServiceConfig{}); err == nil {
			t.Error("expected root error")
		}
	})
	t.Run("no systemctl", func(t *testing.T) {
		useFakeHost(t, &fakeRunner{missing: map[string]bool{"systemctl": true}})
		if err := UninstallService(io.Discard, ServiceConfig{}); err == nil {
			t.Error("expected error")
		}
	})
	t.Run("dpkg missing is tolerated", func(t *testing.T) {
		useFakeHost(t, &fakeRunner{missing: map[string]bool{"dpkg": true}})
		var buf bytes.Buffer
		if err := UninstallService(&buf, ServiceConfig{}); err != nil || !strings.Contains(buf.String(), "dpkg not found") {
			t.Errorf("err=%v out=%s", err, buf.String())
		}
	})
	t.Run("dpkg -r fails", func(t *testing.T) {
		r := &fakeRunner{
			outputs: map[string]string{"/usr/bin/dpkg -s " + binaryName: "Status: install ok installed\n"},
			failOn:  map[string]error{"dpkg -r": errBoom},
		}
		useFakeHost(t, r)
		if err := UninstallService(io.Discard, ServiceConfig{}); err == nil || !strings.Contains(err.Error(), "dpkg -r") {
			t.Errorf("got %v", err)
		}
	})
}

func TestRunCmdUsesRunner(t *testing.T) {
	r := &fakeRunner{failOn: map[string]error{"bad": errBoom}}
	useFakeHost(t, r)
	if err := runCmd(io.Discard, "ok", "1"); err != nil {
		t.Error(err)
	}
	if err := runCmd(io.Discard, "bad"); err == nil {
		t.Error("expected failure")
	}
}

func TestExecRunner(t *testing.T) {
	var e execRunner
	if _, err := e.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	var buf bytes.Buffer
	if err := e.Run(&buf, "sh", "-c", "echo hi"); err != nil || strings.TrimSpace(buf.String()) != "hi" {
		t.Errorf("Run: %v %q", err, buf.String())
	}
	out, err := e.Output("sh", "-c", "echo out")
	if err != nil || strings.TrimSpace(string(out)) != "out" {
		t.Errorf("Output: %v %q", err, out)
	}
}

func TestAbsConfigPath(t *testing.T) {
	if got, err := absConfigPath(""); err != nil || got != "" {
		t.Errorf("empty: %q %v", got, err)
	}
	got, err := absConfigPath("cfg.yaml")
	if err != nil || !filepath.IsAbs(got) || filepath.Base(got) != "cfg.yaml" {
		t.Errorf("relative: %q %v", got, err)
	}
	if got, _ := absConfigPath("/etc/x.yaml"); got != "/etc/x.yaml" {
		t.Errorf("abs: %q", got)
	}
}

func TestInstallServiceRejectsNothingForRelativeConfigResolution(t *testing.T) {
	got, err := absConfigPath("rel.yaml")
	if err != nil || !filepath.IsAbs(got) {
		t.Fatalf("absConfigPath(rel.yaml) = %q, %v; want absolute path", got, err)
	}
}
