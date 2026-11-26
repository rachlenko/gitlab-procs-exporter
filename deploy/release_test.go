package deploy

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestDebArch(t *testing.T) {
	cases := map[string]struct {
		want    string
		wantErr bool
	}{
		"amd64": {"amd64", false},
		"arm64": {"arm64", false},
		"386":   {"", true},
		"ppc64": {"", true},
	}
	for in, c := range cases {
		got, err := debArch(in)
		if c.wantErr {
			if err == nil {
				t.Errorf("debArch(%q): expected error", in)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("debArch(%q) = %q,%v; want %q,nil", in, got, err, c.want)
		}
	}
}

func TestPickDebAsset(t *testing.T) {
	rel := ghRelease{
		TagName: "v0.0.4",
		Assets: []ghAsset{
			{Name: "gitlab-procs-exporter_0.0.4_linux_amd64.deb", DownloadURL: "https://x/amd64.deb"},
			{Name: "gitlab-procs-exporter_0.0.4_linux_arm64.deb", DownloadURL: "https://x/arm64.deb"},
			{Name: "gitlab-procs-exporter_0.0.4_linux_amd64.rpm", DownloadURL: "https://x/amd64.rpm"},
			{Name: "gitlab-procs-exporter_0.0.4_checksums.txt", DownloadURL: "https://x/sums"},
		},
	}
	a, err := pickDebAsset(rel, "amd64")
	if err != nil {
		t.Fatalf("pickDebAsset amd64: %v", err)
	}
	if a.DownloadURL != "https://x/amd64.deb" {
		t.Errorf("amd64 picked %q", a.DownloadURL)
	}
	if _, err := pickDebAsset(rel, "386"); err == nil {
		t.Error("expected error for unsupported arch")
	}
	empty := ghRelease{TagName: "v9", Assets: []ghAsset{{Name: "other_linux_amd64.deb"}}}
	if _, err := pickDebAsset(empty, "amd64"); err == nil {
		t.Error("expected error when no matching asset prefix")
	}
}

func TestParseDpkgInstalled(t *testing.T) {
	installed := "Package: gitlab-procs-exporter\nStatus: install ok installed\nVersion: 0.0.5\n"
	configFiles := "Package: gitlab-procs-exporter\nStatus: deinstall ok config-files\n"
	if !parseDpkgInstalled(installed) {
		t.Error("expected true for 'install ok installed'")
	}
	if parseDpkgInstalled(configFiles) {
		t.Error("expected false for config-files state")
	}
	if parseDpkgInstalled("") {
		t.Error("expected false for empty output")
	}
}

func TestLatestRelease(t *testing.T) {
	orig := httpGet
	t.Cleanup(func() { httpGet = orig })
	const body = `{"tag_name":"v1.2.3","assets":[{"name":"gitlab-procs-exporter_1.2.3_linux_amd64.deb","browser_download_url":"https://x/a.deb"}]}`
	httpGet = func(url string) (*http.Response, error) {
		return &http.Response{
			StatusCode: 200,
			Status:     "200 OK",
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	}
	rel, err := latestRelease()
	if err != nil {
		t.Fatalf("latestRelease: %v", err)
	}
	if rel.TagName != "v1.2.3" || len(rel.Assets) != 1 {
		t.Errorf("decoded unexpectedly: %+v", rel)
	}
}

func TestValidateAssetURL(t *testing.T) {
	good := "https://github.com/" + strings.TrimPrefix(Module, "github.com/") + "/releases/download/v1/x.deb"
	if err := validateAssetURL(good); err != nil {
		t.Errorf("good url rejected: %v", err)
	}
	prefix := "/" + strings.TrimPrefix(Module, "github.com/") + "/releases/download/v1/x.deb"
	bad := []string{
		"http://github.com" + prefix,
		"https://evil.example" + prefix,
		"https://github.com.evil.example" + prefix,
		"https://user:pw@github.com" + prefix,
		"https://github.com/other/repo/releases/download/v1/x.deb",
		"https://github.com" + "/" + strings.TrimPrefix(Module, "github.com/") + "/releases/download/../../../evil/x.deb",
		"ftp://github.com" + prefix,
		"://bad",
	}
	for _, u := range bad {
		if err := validateAssetURL(u); err == nil {
			t.Errorf("expected rejection of %q", u)
		}
	}
}

func TestParseChecksum(t *testing.T) {
	listing := "AAbb  a.deb\n\ncc11 *b.deb\nbad line\n"
	if got, err := parseChecksum(listing, "a.deb"); err != nil || got != "aabb" {
		t.Errorf("a.deb: %q %v", got, err)
	}
	if got, err := parseChecksum(listing, "b.deb"); err != nil || got != "cc11" {
		t.Errorf("b.deb: %q %v", got, err)
	}
	if _, err := parseChecksum(listing, "c.deb"); err == nil {
		t.Error("expected missing entry error")
	}
}

// updateFixture serves a release over TLS and points the trust policy at it.
type updateFixture struct {
	rel       ghRelease
	debBody   []byte
	sumsBody  string
	debStatus int
}

func newUpdateFixture(t *testing.T, corrupt bool) *updateFixture {
	t.Helper()
	fx := &updateFixture{debBody: []byte("fake-deb-content"), debStatus: 200}
	sum := sha256.Sum256(fx.debBody)
	debName := binaryName + "_1.0.0_linux_amd64.deb"
	got := hex.EncodeToString(sum[:])
	if corrupt {
		got = strings.Repeat("0", 64)
	}
	fx.sumsBody = got + "  " + debName + "\n"

	mux := http.NewServeMux()
	mux.HandleFunc("/o/r/releases/download/v1.0.0/"+debName, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(fx.debStatus)
		_, _ = w.Write(fx.debBody)
	})
	mux.HandleFunc("/o/r/releases/download/v1.0.0/"+binaryName+"_1.0.0_checksums.txt", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(fx.sumsBody))
	})
	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)

	oHost, oPrefix, oClient, oGet, oArch := allowedAssetHost, allowedAssetPathPrefix, downloadClient, httpGet, goarch
	t.Cleanup(func() {
		allowedAssetHost, allowedAssetPathPrefix, downloadClient, httpGet, goarch = oHost, oPrefix, oClient, oGet, oArch
	})
	u, _ := url.Parse(srv.URL)
	allowedAssetHost = u.Host
	allowedAssetPathPrefix = "/o/r/releases/download/"
	downloadClient = srv.Client()
	goarch = "amd64"

	fx.rel = ghRelease{TagName: "v1.0.0", Assets: []ghAsset{
		{Name: debName, DownloadURL: srv.URL + "/o/r/releases/download/v1.0.0/" + debName},
		{Name: binaryName + "_1.0.0_checksums.txt", DownloadURL: srv.URL + "/o/r/releases/download/v1.0.0/" + binaryName + "_1.0.0_checksums.txt"},
	}}
	relJSON, _ := json.Marshal(fx.rel)
	httpGet = func(string) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Status: "200 OK", Body: io.NopCloser(bytes.NewReader(relJSON))}, nil
	}
	return fx
}

func TestUpdateServiceVerifiesChecksumAndInstalls(t *testing.T) {
	newUpdateFixture(t, false)
	r := &fakeRunner{}
	useFakeHost(t, r)
	var buf bytes.Buffer
	if err := UpdateService(&buf, ServiceConfig{ServiceName: "gpe"}); err != nil {
		t.Fatalf("UpdateService: %v\n%s", err, buf.String())
	}
	if !r.called("dpkg -i") || !r.called("restart gpe.service") {
		t.Errorf("calls=%v", r.calls)
	}
	if !strings.Contains(buf.String(), "checksum verified") {
		t.Errorf("out=%s", buf.String())
	}
}

func TestUpdateServiceRefusesChecksumMismatch(t *testing.T) {
	newUpdateFixture(t, true)
	r := &fakeRunner{}
	useFakeHost(t, r)
	err := UpdateService(io.Discard, ServiceConfig{})
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("got %v", err)
	}
	if r.called("dpkg -i") {
		t.Error("dpkg must not run on mismatch")
	}
}

func TestUpdateServiceRefusesMissingChecksumsAndBadHost(t *testing.T) {
	fx := newUpdateFixture(t, false)
	useFakeHost(t, &fakeRunner{})

	// No checksums asset.
	noSums := ghRelease{TagName: fx.rel.TagName, Assets: fx.rel.Assets[:1]}
	if _, err := downloadVerified(noSums, noSums.Assets[0]); err == nil || !strings.Contains(err.Error(), "no checksums") {
		t.Errorf("got %v", err)
	}
	// Asset on a disallowed host.
	evil := ghAsset{Name: fx.rel.Assets[0].Name, DownloadURL: "https://evil.example/o/r/releases/download/v1.0.0/x.deb"}
	if _, err := downloadVerified(ghRelease{TagName: "v1", Assets: []ghAsset{evil, fx.rel.Assets[1]}}, evil); err == nil || !strings.Contains(err.Error(), "refusing") {
		t.Errorf("got %v", err)
	}
	// Download HTTP failure.
	fx.debStatus = 500
	if _, err := downloadVerified(fx.rel, fx.rel.Assets[0]); err == nil {
		t.Error("expected download failure")
	}
}

func TestUpdateServiceGuards(t *testing.T) {
	t.Run("not root", func(t *testing.T) {
		useFakeHost(t, &fakeRunner{})
		geteuid = func() int { return 3 }
		if err := UpdateService(io.Discard, ServiceConfig{}); err == nil {
			t.Error("expected error")
		}
	})
	t.Run("bad service name", func(t *testing.T) {
		useFakeHost(t, &fakeRunner{})
		if err := UpdateService(io.Discard, ServiceConfig{ServiceName: "a/b"}); err == nil {
			t.Error("expected error")
		}
	})
	t.Run("no dpkg", func(t *testing.T) {
		useFakeHost(t, &fakeRunner{missing: map[string]bool{"dpkg": true}})
		if err := UpdateService(io.Discard, ServiceConfig{}); err == nil {
			t.Error("expected error")
		}
	})
	t.Run("no systemctl", func(t *testing.T) {
		useFakeHost(t, &fakeRunner{missing: map[string]bool{"systemctl": true}})
		if err := UpdateService(io.Discard, ServiceConfig{}); err == nil {
			t.Error("expected error")
		}
	})
	t.Run("dpkg -i fails", func(t *testing.T) {
		newUpdateFixture(t, false)
		useFakeHost(t, &fakeRunner{failOn: map[string]error{"dpkg -i": errBoom}})
		if err := UpdateService(io.Discard, ServiceConfig{}); err == nil || !strings.Contains(err.Error(), "dpkg -i") {
			t.Errorf("got %v", err)
		}
	})
	t.Run("restart fails", func(t *testing.T) {
		newUpdateFixture(t, false)
		useFakeHost(t, &fakeRunner{failOn: map[string]error{"restart": errBoom}})
		if err := UpdateService(io.Discard, ServiceConfig{}); err == nil || !strings.Contains(err.Error(), "restart") {
			t.Errorf("got %v", err)
		}
	})
	t.Run("release lookup fails", func(t *testing.T) {
		newUpdateFixture(t, false)
		httpGet = func(string) (*http.Response, error) { return nil, errBoom }
		useFakeHost(t, &fakeRunner{})
		if err := UpdateService(io.Discard, ServiceConfig{}); err == nil {
			t.Error("expected error")
		}
	})
	t.Run("unsupported arch", func(t *testing.T) {
		newUpdateFixture(t, false)
		goarch = "386"
		useFakeHost(t, &fakeRunner{})
		if err := UpdateService(io.Discard, ServiceConfig{}); err == nil {
			t.Error("expected error")
		}
	})
}

func TestBinaryVersionAndDpkgInstalled(t *testing.T) {
	r := &fakeRunner{
		outputs:   map[string]string{"/x --version": " v9 \n", "dpkg -s p": "Status: install ok installed"},
		outputErr: map[string]error{"/bad --version": errBoom, "dpkg -s q": errBoom},
	}
	useFakeHost(t, r)
	if got := binaryVersion("/x"); got != "v9" {
		t.Errorf("got %q", got)
	}
	if got := binaryVersion("/bad"); got != "unknown" {
		t.Errorf("got %q", got)
	}
	if !dpkgInstalled("dpkg", "p") || dpkgInstalled("dpkg", "q") {
		t.Error("dpkgInstalled mismatch")
	}
}

func TestFetchSizeLimit(t *testing.T) {
	fx := newUpdateFixture(t, false)
	var buf bytes.Buffer
	if err := fetch(fx.rel.Assets[0].DownloadURL, &buf, 4); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Errorf("got %v", err)
	}
}
