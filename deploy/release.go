package deploy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"runtime"
	"strings"
	"time"
)

// goarch is the host architecture; a variable so tests can pick an asset.
var goarch = runtime.GOARCH

// releaseAPIURL returns the GitHub "latest release" API endpoint for the repo.
func releaseAPIURL() string {
	repo := strings.TrimPrefix(Module, "github.com/")
	return "https://api.github.com/repos/" + repo + "/releases/latest"
}

// ghRelease is the subset of the GitHub release API we consume.
type ghRelease struct {
	TagName string    `json:"tag_name"`
	Assets  []ghAsset `json:"assets"`
}

type ghAsset struct {
	Name        string `json:"name"`
	DownloadURL string `json:"browser_download_url"`
}

// httpGet performs the release-API GET; it is a package variable so tests can
// stub it without touching the network.
var httpGet = func(url string) (*http.Response, error) {
	client := &http.Client{Timeout: 15 * time.Second}
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	return client.Do(req)
}

// latestRelease fetches and decodes the latest release metadata.
func latestRelease() (ghRelease, error) {
	resp, err := httpGet(releaseAPIURL())
	if err != nil {
		return ghRelease{}, fmt.Errorf("querying GitHub releases: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ghRelease{}, fmt.Errorf("GitHub releases API returned %s", resp.Status)
	}
	var rel ghRelease
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil {
		return ghRelease{}, fmt.Errorf("decoding release JSON: %w", err)
	}
	if rel.TagName == "" {
		return ghRelease{}, fmt.Errorf("release JSON had empty tag_name")
	}
	return rel, nil
}

// debArch maps a Go GOARCH value to the Debian package architecture used in
// the release asset names.
func debArch(goarch string) (string, error) {
	switch goarch {
	case "amd64":
		return "amd64", nil
	case "arm64":
		return "arm64", nil
	default:
		return "", fmt.Errorf("no .deb asset for architecture %q", goarch)
	}
}

// pickDebAsset selects the .deb asset matching the host architecture. It
// matches by prefix and suffix to avoid depending on the version segment (the
// tag is "v0.0.4" while the asset embeds "0.0.4").
func pickDebAsset(rel ghRelease, goarch string) (ghAsset, error) {
	arch, err := debArch(goarch)
	if err != nil {
		return ghAsset{}, err
	}
	prefix := binaryName + "_"
	suffix := "_linux_" + arch + ".deb"
	for _, a := range rel.Assets {
		if strings.HasPrefix(a.Name, prefix) && strings.HasSuffix(a.Name, suffix) {
			return a, nil
		}
	}
	return ghAsset{}, fmt.Errorf("no asset matching %s*%s in release %s", prefix, suffix, rel.TagName)
}

// Release-asset trust policy. Package variables so tests can point them at an
// httptest TLS server.
var (
	// allowedAssetHost is the only host assets may be downloaded from.
	allowedAssetHost = "github.com"
	// allowedAssetPathPrefix restricts downloads to this repo's release assets.
	allowedAssetPathPrefix = "/" + strings.TrimPrefix(Module, "github.com/") + "/releases/download/"
	// downloadClient fetches release assets (HTTPS only; see validateAssetURL).
	downloadClient = &http.Client{Timeout: 5 * time.Minute}
)

const (
	maxDebBytes       = 256 << 20
	maxChecksumsBytes = 1 << 20
)

// validateAssetURL accepts only HTTPS URLs on the release-asset path of this
// repository, so a tampered API response cannot redirect root's dpkg at an
// arbitrary host.
func validateAssetURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid asset URL %q: %w", raw, err)
	}
	if u.Scheme != "https" {
		return fmt.Errorf("refusing asset URL %q: scheme must be https", raw)
	}
	if u.User != nil {
		return fmt.Errorf("refusing asset URL %q: userinfo not allowed", raw)
	}
	if u.Host != allowedAssetHost {
		return fmt.Errorf("refusing asset URL %q: host must be %s", raw, allowedAssetHost)
	}
	if !strings.HasPrefix(path.Clean(u.Path)+"/", allowedAssetPathPrefix) {
		return fmt.Errorf("refusing asset URL %q: path must be under %s", raw, allowedAssetPathPrefix)
	}
	return nil
}

// pickChecksumsAsset selects the goreleaser checksums file of the release.
func pickChecksumsAsset(rel ghRelease) (ghAsset, error) {
	for _, a := range rel.Assets {
		if strings.HasPrefix(a.Name, binaryName+"_") && strings.HasSuffix(a.Name, "_checksums.txt") {
			return a, nil
		}
	}
	return ghAsset{}, fmt.Errorf("release %s has no checksums file; refusing to install unverified package", rel.TagName)
}

// fetch downloads a validated URL into dst, failing when it exceeds limit.
func fetch(rawURL string, dst io.Writer, limit int64) error {
	if err := validateAssetURL(rawURL); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, rawURL, nil)
	if err != nil {
		return fmt.Errorf("building request for %s: %w", rawURL, err)
	}
	resp, err := downloadClient.Do(req)
	if err != nil {
		return fmt.Errorf("downloading %s: %w", rawURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("downloading %s: %s", rawURL, resp.Status)
	}
	n, err := io.Copy(dst, io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return fmt.Errorf("downloading %s: %w", rawURL, err)
	}
	if n > limit {
		return fmt.Errorf("downloading %s: exceeds %d bytes", rawURL, limit)
	}
	return nil
}

// parseChecksum finds the SHA256 for name in a "sha256sum"-style listing.
func parseChecksum(listing, name string) (string, error) {
	for _, line := range strings.Split(listing, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && strings.TrimPrefix(fields[1], "*") == name {
			return strings.ToLower(fields[0]), nil
		}
	}
	return "", fmt.Errorf("no checksum entry for %s", name)
}

// downloadVerified fetches the .deb into a new temp file and verifies its
// SHA256 against the release checksums file. The caller removes the file; on
// any failure no file is left behind.
func downloadVerified(rel ghRelease, asset ghAsset) (string, error) {
	sums, err := pickChecksumsAsset(rel)
	if err != nil {
		return "", err
	}
	var sumBuf bytes.Buffer
	if err := fetch(sums.DownloadURL, &sumBuf, maxChecksumsBytes); err != nil {
		return "", err
	}
	want, err := parseChecksum(sumBuf.String(), asset.Name)
	if err != nil {
		return "", err
	}

	f, err := os.CreateTemp("", binaryName+"-*.deb")
	if err != nil {
		return "", fmt.Errorf("creating temp file: %w", err)
	}
	name := f.Name()
	fail := func(err error) (string, error) {
		_ = f.Close()
		_ = os.Remove(name)
		return "", err
	}
	h := sha256.New()
	if err := fetch(asset.DownloadURL, io.MultiWriter(f, h), maxDebBytes); err != nil {
		return fail(err)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		return fail(fmt.Errorf("checksum mismatch for %s: got %s, want %s", asset.Name, got, want))
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(name)
		return "", err
	}
	return name, nil
}

// UpdateService updates the exporter to the latest GitHub release: it
// downloads the matching .deb, verifies its SHA256 against the release
// checksums, installs it with dpkg (replacing the dpkg-managed binary in
// /usr/bin), and restarts the systemd service so the new binary takes effect.
// Requires Linux and root. Signature verification is a follow-up.
func UpdateService(w io.Writer, cfg ServiceConfig) error {
	cfg.setDefaults()
	logf := func(format string, a ...any) { fmt.Fprintf(w, "==> "+format+"\n", a...) }

	if goos != "linux" {
		return fmt.Errorf("update is only supported on Linux (this host is %s)", goos)
	}
	if !identRe.MatchString(cfg.ServiceName) {
		return fmt.Errorf("invalid service name %q: must match %s", cfg.ServiceName, identRe)
	}
	if geteuid() != 0 {
		return fmt.Errorf("must run as root (try: sudo %s --update)", binaryName)
	}
	dpkg, err := runner.LookPath("dpkg")
	if err != nil {
		return fmt.Errorf("dpkg not found; this targets Debian-based systems: %w", err)
	}
	systemctl, err := runner.LookPath("systemctl")
	if err != nil {
		return fmt.Errorf("systemctl not found; this targets systemd-based systems: %w", err)
	}

	logf("querying latest release")
	rel, err := latestRelease()
	if err != nil {
		return err
	}
	asset, err := pickDebAsset(rel, goarch)
	if err != nil {
		return err
	}
	logf("latest release is %s; asset %s", rel.TagName, asset.Name)

	deb, err := downloadVerified(rel, asset)
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(deb) }()
	logf("checksum verified")

	logf("installing %s with dpkg", asset.Name)
	if err := runCmd(w, dpkg, "-i", deb); err != nil {
		return fmt.Errorf("dpkg -i failed: %w", err)
	}

	logf("restarting %s", cfg.ServiceName)
	if err := runCmd(w, systemctl, "restart", cfg.ServiceName+".service"); err != nil {
		return fmt.Errorf("systemctl restart: %w", err)
	}
	_ = runCmd(w, systemctl, "--no-pager", "--full", "status", cfg.ServiceName+".service")

	fmt.Fprintf(w, "\nDone. %s updated to %s (%s) and restarted.\n",
		cfg.ServiceName, rel.TagName, binaryVersion("/usr/bin/"+binaryName))
	return nil
}

// dpkgInstalled reports whether pkg is currently installed (Status "install
// ok installed"), as opposed to absent or in the config-files state left
// behind by a prior removal.
func dpkgInstalled(dpkg, pkg string) bool {
	out, err := runner.Output(dpkg, "-s", pkg)
	if err != nil {
		return false
	}
	return parseDpkgInstalled(string(out))
}

// parseDpkgInstalled checks `dpkg -s` output for the installed status line.
func parseDpkgInstalled(statusOutput string) bool {
	return strings.Contains(statusOutput, "Status: install ok installed")
}

// binaryVersion reports the --version output of the binary at path, or
// "unknown" if it cannot be run.
func binaryVersion(path string) string {
	out, err := runner.Output(path, "--version")
	if err != nil {
		return "unknown"
	}
	return strings.TrimSpace(string(out))
}
