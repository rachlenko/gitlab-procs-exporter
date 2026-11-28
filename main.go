package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"syscall"
	"time"
	"unique"

	"github.com/rachlenko/gitlab-procs-exporter/deploy"
	"github.com/rachlenko/gitlab-procs-exporter/exporter"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/shirou/gopsutil/v3/cpu"
	"github.com/shirou/gopsutil/v3/process"
)

//go:embed dashboard/index.html dashboard/app.js dashboard/vendor/chart.umd.js
var dashboardHTML embed.FS

// dashboardCSP confines the dashboard to same-origin assets: no external hosts,
// no inline script. Inline styles are still allowed by the dashboard CSS.
const dashboardCSP = "default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:"

// staticAssets maps URL paths under /static/ to embedded files and content types.
var staticAssets = map[string]struct{ file, contentType string }{
	"/static/app.js":              {"dashboard/app.js", "text/javascript; charset=utf-8"},
	"/static/vendor/chart.umd.js": {"dashboard/vendor/chart.umd.js", "text/javascript; charset=utf-8"},
}

func init() {
	process.EnableBootTimeCache(true)
}

// revision is injected at build time via -ldflags "-X main.revision=...".
// When the binary is produced by `go install module@version`, it stays "dev"
// here and the real version is recovered from the embedded build info instead.
var revision = "dev"

// HTTP server limits. WriteTimeout is generous because /api/history can return
// a large JSON document for a broad name query.
const (
	serverReadTimeout       = 30 * time.Second
	serverReadHeaderTimeout = 10 * time.Second
	serverWriteTimeout      = 2 * time.Minute
	serverIdleTimeout       = 2 * time.Minute
	serverMaxHeaderBytes    = 64 << 10
	shutdownTimeout         = 5 * time.Second
	maxPort                 = 65535
)

type cliOptions struct {
	port            int
	listenAddress   string
	onListen        func(net.Addr) // test hook: called with the bound address
	scrapeInterval  time.Duration
	showVersion     bool
	checkDeps       bool
	deploySystemd   bool
	deployWindows   bool
	deployService   bool
	uninstall       bool
	update          bool
	serviceName     string
	serviceUser     string
	kubeletInsecure bool
	kubeletCAFile   string
	configPath      string
}

type actionType int

const (
	actionRun actionType = iota
	actionVersion
	actionCheckDeps
	actionDeploySystemd
	actionDeployWindows
	actionUninstallSystemd
	actionUninstallWindows
	actionUpdate
)

func defaultServiceUser(goos string) string {
	if goos == "windows" {
		return "LocalSystem"
	}
	return "root"
}

func parseFlags(fs *flag.FlagSet, args []string, goos string) (*cliOptions, error) {
	opts := &cliOptions{}
	fs.IntVar(&opts.port, "port", 8000, "Port to run the exporter on")
	fs.StringVar(&opts.listenAddress, "listen-address", "",
		"Full host:port to listen on (e.g. 127.0.0.1:8000); empty means all interfaces on --port")
	fs.DurationVar(&opts.scrapeInterval, "interval", deploy.DefaultInterval, "Scrape interval (must be > 0)")
	fs.BoolVar(&opts.showVersion, "version", false, "Print version information and exit")

	fs.BoolVar(&opts.checkDeps, "check-dependencies", false,
		"Verify prerequisites (curl or wget) for --update, then exit")
	fs.BoolVar(&opts.deploySystemd, "deploy-as-systemd-service", false,
		"Install the exporter as a systemd service (Linux, requires root), then exit")
	fs.BoolVar(&opts.deployWindows, "deploy-as-windows-service", false,
		"Install the exporter as a Windows service (Windows, requires Administrator), then exit")
	fs.BoolVar(&opts.deployService, "deploy-as-service", false,
		"Install the exporter as a system service (systemd on Linux, Windows service on Windows), then exit")
	fs.BoolVar(&opts.uninstall, "uninstall", false,
		"Stop/disable and remove the system service (Linux, requires root; Windows, requires Administrator), then exit")
	fs.BoolVar(&opts.update, "update", false,
		"Update to the latest release .deb via dpkg and restart the service (Linux, requires root), then exit")
	fs.StringVar(&opts.serviceName, "service-name", "gitlab-procs-exporter",
		"Service name (systemd unit name on Linux, service name on Windows)")
	fs.StringVar(&opts.serviceUser, "service-user", defaultServiceUser(goos),
		"User the service runs as (root on Linux, LocalSystem on Windows)")
	fs.BoolVar(&opts.kubeletInsecure, "kubelet-insecure", true,
		"Skip TLS verification when querying the node-local kubelet (in-cluster only)")
	fs.StringVar(&opts.kubeletCAFile, "kubelet-ca-file", "",
		"PEM CA bundle used to verify the kubelet serving certificate; when set, TLS is verified regardless of --kubelet-insecure (in-cluster only)")
	fs.StringVar(&opts.configPath, "config", "",
		"Path to a YAML config file with extra environ redaction rules and per-label size limits (max_label_bytes); an unreadable file or an invalid entry aborts startup (also baked into the service definition when deployed)")

	if err := fs.Parse(args); err != nil {
		return opts, err
	}
	if err := validateOptions(opts); err != nil {
		return opts, err
	}
	return opts, nil
}

// validateOptions rejects values that would otherwise panic (a non-positive
// ticker interval) or fail late (an unusable port or listen address).
func validateOptions(opts *cliOptions) error {
	if opts.scrapeInterval <= 0 {
		return fmt.Errorf("invalid --interval %s: must be greater than 0", opts.scrapeInterval)
	}
	if opts.port <= 0 || opts.port > maxPort {
		return fmt.Errorf("invalid --port %d: must be between 1 and %d", opts.port, maxPort)
	}
	if opts.listenAddress != "" {
		if _, _, err := net.SplitHostPort(opts.listenAddress); err != nil {
			return fmt.Errorf("invalid --listen-address %q: %w", opts.listenAddress, err)
		}
	}
	return nil
}

// listenAddr returns the address the HTTP server binds: --listen-address when
// set, otherwise all interfaces on --port (the historical behaviour).
func listenAddr(opts *cliOptions) string {
	if opts.listenAddress != "" {
		return opts.listenAddress
	}
	return fmt.Sprintf(":%d", opts.port)
}

func resolveAction(goos string, opts *cliOptions) actionType {
	if opts.showVersion {
		return actionVersion
	}
	if opts.checkDeps {
		return actionCheckDeps
	}
	if opts.deployWindows {
		return actionDeployWindows
	}
	if opts.deploySystemd {
		if goos == "windows" {
			return actionDeployWindows
		}
		return actionDeploySystemd
	}
	if opts.deployService {
		if goos == "windows" {
			return actionDeployWindows
		}
		return actionDeploySystemd
	}
	if opts.uninstall {
		if goos == "windows" {
			return actionUninstallWindows
		}
		return actionUninstallSystemd
	}
	if opts.update {
		return actionUpdate
	}
	return actionRun
}

// runInfoAction runs the side-effect-free actions (version, dependency check)
// and returns the process exit code.
func runInfoAction(w io.Writer, a actionType) int {
	switch a {
	case actionVersion:
		_, _ = fmt.Fprintln(w, version())
	case actionCheckDeps:
		results := deploy.CheckDependencies()
		deploy.PrintResults(w, results)
		if !deploy.AllPassed(results) {
			return 1
		}
	}
	return 0
}

func main() {
	opts, err := parseFlags(flag.CommandLine, os.Args[1:], runtime.GOOS)
	if err != nil {
		log.Fatalf("flag parse error: %v", err)
	}

	action := resolveAction(runtime.GOOS, opts)
	switch action {
	case actionVersion, actionCheckDeps:
		if code := runInfoAction(os.Stdout, action); code != 0 {
			os.Exit(code)
		}
		return
	case actionDeployWindows:
		err := deploy.InstallWindowsService(os.Stdout, deploy.ServiceConfig{
			ServiceName: opts.serviceName,
			ServiceUser: opts.serviceUser,
			Port:        opts.port,
			Interval:    opts.scrapeInterval,
			ConfigPath:  opts.configPath,
		})
		if err != nil {
			log.Fatalf("deploy failed: %v", err)
		}
		return
	case actionDeploySystemd:
		err := deploy.InstallService(os.Stdout, deploy.ServiceConfig{
			ServiceName: opts.serviceName,
			ServiceUser: opts.serviceUser,
			Port:        opts.port,
			Interval:    opts.scrapeInterval,
			ConfigPath:  opts.configPath,
		})
		if err != nil {
			log.Fatalf("deploy failed: %v", err)
		}
		return
	case actionUninstallWindows:
		err := deploy.UninstallWindowsService(os.Stdout, deploy.ServiceConfig{
			ServiceName: opts.serviceName,
		})
		if err != nil {
			log.Fatalf("uninstall failed: %v", err)
		}
		return
	case actionUninstallSystemd:
		err := deploy.UninstallService(os.Stdout, deploy.ServiceConfig{
			ServiceName: opts.serviceName,
		})
		if err != nil {
			log.Fatalf("uninstall failed: %v", err)
		}
		return
	case actionUpdate:
		err := deploy.UpdateService(os.Stdout, deploy.ServiceConfig{
			ServiceName: opts.serviceName,
		})
		if err != nil {
			log.Fatalf("update failed: %v", err)
		}
		return
	case actionRun:
		// continue to server startup below
	}

	if deploy.IsWindowsService() {
		err := deploy.RunWindowsService(opts.serviceName, func(ctx context.Context) error {
			return run(ctx, opts)
		})
		if err != nil {
			log.Fatalf("service execution failed: %v", err)
		}
		return
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	if err := run(ctx, opts); err != nil {
		log.Fatalf("Error starting HTTP server: %v", err)
	}
}

func run(ctx context.Context, opts *cliOptions) error {
	// Load optional config for extra environ redaction rules and label-size
	// overrides (fail-fast: a rejected override must not start silently, and
	// no scraper goroutine may be left running when it does).
	var cfg *exporter.Config
	var redactKeySubstrings []string
	if opts.configPath != "" {
		loaded, err := exporter.LoadConfig(opts.configPath)
		if err != nil {
			return fmt.Errorf("config: %w", err)
		}
		cfg = loaded
		redactKeySubstrings = cfg.RedactKeySubstrings
	}

	if os.Getenv("GOGC") == "" {
		debug.SetGCPercent(50)
	}

	store := exporter.NewHistoryStore()
	inCluster := exporter.InCluster()

	// A private registry keeps run re-entrant; the Go and process collectors
	// the default registry ships with are registered to keep /metrics identical.
	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	collector := exporter.NewProcessCollectorWithConfig(store, cfg)
	reg.MustRegister(collector)

	var wg sync.WaitGroup
	defer wg.Wait()
	scrapeCtx, stopScrapers := context.WithCancel(ctx)
	defer stopScrapers()

	wg.Add(1)
	go func() {
		defer wg.Done()
		startScraper(scrapeCtx, store, opts.scrapeInterval, inCluster)
	}()

	// When running inside Kubernetes, also export per-job pod resource requests.
	if inCluster {
		kubeStore := exporter.NewKubeStore()
		if opts.kubeletInsecure && opts.kubeletCAFile == "" {
			log.Printf("kube: WARNING: kubelet TLS verification is disabled (--kubelet-insecure=true); set --kubelet-ca-file or --kubelet-insecure=false to verify")
		}
		client, err := exporter.NewKubeletClient(opts.kubeletInsecure, opts.kubeletCAFile)
		if err != nil {
			log.Printf("kube: disabled (kubelet client init failed: %v)", err)
		} else {
			wg.Add(1)
			go func() {
				defer wg.Done()
				startKubeScraper(scrapeCtx, kubeStore, client, opts.scrapeInterval)
			}()
			reg.MustRegister(exporter.NewKubeCollectorWithConfig(store, kubeStore, cfg, collector))
			log.Printf("kube: enabled, polling kubelet at %s", client.BaseURL()) //nolint:gosec // G706: BaseURL is a fixed in-cluster address
		}
	}

	srv := &http.Server{
		Addr:              listenAddr(opts),
		Handler:           newHandlerWithGatherer(store, redactKeySubstrings, reg),
		ReadTimeout:       serverReadTimeout,
		ReadHeaderTimeout: serverReadHeaderTimeout,
		WriteTimeout:      serverWriteTimeout,
		IdleTimeout:       serverIdleTimeout,
		MaxHeaderBytes:    serverMaxHeaderBytes,
	}

	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", srv.Addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", srv.Addr, err)
	}
	if opts.onListen != nil {
		opts.onListen(ln.Addr())
	}

	log.Printf("Starting GitLab Process History Exporter %s on %s", version(), ln.Addr()) //nolint:gosec // G706: address is an operator-supplied flag
	log.Printf("Embedded web dashboard available at http://%s/", ln.Addr())               //nolint:gosec // G706: address is an operator-supplied flag
	log.Printf("Prometheus metrics endpoint available at http://%s/metrics", ln.Addr())   //nolint:gosec // G706: address is an operator-supplied flag

	serverErr := make(chan error, 1)
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- err
		}
		close(serverErr)
	}()

	select {
	case <-ctx.Done():
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer shutdownCancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			log.Printf("HTTP server shutdown: %v", err)
		}
		return nil
	case err := <-serverErr:
		if err != nil {
			return fmt.Errorf("HTTP server error: %w", err)
		}
		return nil
	}
}

// version reports the build revision. It prefers the ldflags-injected value
// and otherwise falls back to the module version recorded by `go install`.
func version() string {
	if revision != "dev" {
		return revision
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	return revision
}

// newHandler builds the HTTP routes wrapped in the security headers middleware.
func newHandler(store *exporter.HistoryStore, redactKeySubstrings []string) http.Handler {
	return newHandlerWithGatherer(store, redactKeySubstrings, prometheus.DefaultGatherer)
}

// metricsHandler serves gatherer and, when it is also a Registerer, keeps the
// promhttp_metric_handler_requests_* series that promhttp.Handler() exposed.
func metricsHandler(gatherer prometheus.Gatherer) http.Handler {
	h := promhttp.HandlerFor(gatherer, promhttp.HandlerOpts{})
	if reg, ok := gatherer.(prometheus.Registerer); ok {
		return promhttp.InstrumentMetricHandler(reg, h)
	}
	return h
}

// newHandlerWithGatherer is newHandler with an explicit /metrics gatherer.
func newHandlerWithGatherer(store *exporter.HistoryStore, redactKeySubstrings []string, gatherer prometheus.Gatherer) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", serveDashboard)
	mux.HandleFunc("/static/", serveStatic)
	mux.Handle("/metrics", metricsHandler(gatherer))
	mux.HandleFunc("/api/processes", func(w http.ResponseWriter, r *http.Request) {
		serveAPIProcesses(w, r, store, redactKeySubstrings)
	})
	mux.HandleFunc("/api/history", func(w http.ResponseWriter, r *http.Request) {
		serveAPIHistory(w, r, store, redactKeySubstrings)
	})
	return securityHeaders(mux)
}

// securityHeaders sets baseline hardening headers on every response.
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}

func serveDashboard(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	htmlBytes, err := dashboardHTML.ReadFile("dashboard/index.html")
	if err != nil {
		http.Error(w, "Dashboard file not found", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", dashboardCSP)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(htmlBytes)
}

// serveStatic serves the embedded dashboard script and vendored Chart.js.
func serveStatic(w http.ResponseWriter, r *http.Request) {
	asset, ok := staticAssets[r.URL.Path]
	if !ok {
		http.NotFound(w, r)
		return
	}
	data, err := dashboardHTML.ReadFile(asset.file)
	if err != nil {
		http.Error(w, "asset not found", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", asset.contentType)
	w.Header().Set("Content-Security-Policy", dashboardCSP)
	_, _ = w.Write(data)
}

// apiMethodAllowed enforces GET/HEAD on the JSON APIs; otherwise it writes a
// JSON 405 and reports false.
func apiMethodAllowed(w http.ResponseWriter, r *http.Request) bool {
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		return true
	}
	w.Header().Set("Allow", "GET, HEAD")
	writeJSONError(w, http.StatusMethodNotAllowed, "Method not allowed")
	return false
}

// writeJSONError replies with a JSON error body and a matching Content-Type.
func writeJSONError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func serveAPIProcesses(w http.ResponseWriter, r *http.Request, store *exporter.HistoryStore, redactKeySubstrings []string) {
	if !apiMethodAllowed(w, r) {
		return
	}
	w.Header().Set("Content-Type", "application/json")
	active := store.GetActiveProcesses()
	for i := range active {
		active[i].Environ = exporter.RedactEnviron(active[i].Environ, redactKeySubstrings)
		active[i].CmdLine = exporter.RedactCmdline(active[i].CmdLine, redactKeySubstrings)
	}
	_ = json.NewEncoder(w).Encode(active)
}

func serveAPIHistory(w http.ResponseWriter, r *http.Request, store *exporter.HistoryStore, redactKeySubstrings []string) {
	if !apiMethodAllowed(w, r) {
		return
	}
	w.Header().Set("Content-Type", "application/json")

	pidStr := r.URL.Query().Get("pid")
	nameStr := r.URL.Query().Get("name")

	var history map[string][]exporter.ProcessSample
	if pidStr != "" {
		history = store.QueryHistory("pid", pidStr)
	} else if nameStr != "" {
		history = store.QueryHistory("name", nameStr)
	} else {
		writeJSONError(w, http.StatusBadRequest, "Missing 'pid' or 'name' query parameter")
		return
	}

	// Redact each timeline's environ in place. QueryHistory already returns
	// fresh copies of the sample slices (see exporter.HistoryStore.QueryHistory),
	// so mutating them here never touches the store's own samples.
	// Redact once per matched process timeline from the latest sample and
	// assign the shared redacted map to all samples in that timeline.
	for _, samples := range history {
		if len(samples) == 0 {
			continue
		}
		redacted := exporter.RedactEnviron(samples[len(samples)-1].Environ, redactKeySubstrings)
		cmdline := exporter.RedactCmdline(samples[len(samples)-1].CmdLine, redactKeySubstrings)
		for i := range samples {
			samples[i].Environ = redacted
			samples[i].CmdLine = cmdline
		}
	}

	_ = json.NewEncoder(w).Encode(history)
}

func intern(s string) string {
	return unique.Make(s).Value()
}

// Background scraper with process object reuse for CPU calculation accuracy
func startScraper(ctx context.Context, store *exporter.HistoryStore, interval time.Duration, inCluster bool) {
	procCache := make(map[int32]*procEntry)

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	scrape(store, procCache, inCluster)

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			scrape(store, procCache, inCluster)
		}
	}
}

// startKubeScraper polls the kubelet for node-local pod resource requests.
func startKubeScraper(ctx context.Context, kubeStore *exporter.KubeStore, client *exporter.KubeletClient, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	update := func() {
		pods, err := client.Pods(ctx)
		if err != nil {
			log.Printf("kube: scrape error: %v", err)
			if kubeStore.RecordFailure() {
				log.Printf("kube: snapshot dropped after repeated failures")
			}
			return
		}
		kubeStore.Replace(pods)
	}

	update()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			update()
		}
	}
}

type procEntry struct {
	proc       *process.Process
	name       string
	cmdline    string
	environ    map[string]string
	podUID     string
	createTime int64

	// Previous cumulative CPU time and its wall-clock instant, so the CPU
	// percent is derived from the Times() read the scrape already does instead
	// of a second /proc/<pid>/stat read inside Percent(0).
	lastCPUTotal float64
	lastCPUAt    time.Time
}

// cpuPercent returns the CPU percent since the previous call (0 on the first),
// matching gopsutil's Percent(0): delta CPU seconds / delta wall seconds * 100.
// total is totalCPUSeconds(times), the same quantity Percent(0) differences.
func (e *procEntry) cpuPercent(total float64, now time.Time) float64 {
	prevTotal, prevAt := e.lastCPUTotal, e.lastCPUAt
	e.lastCPUTotal, e.lastCPUAt = total, now
	if prevAt.IsZero() {
		return 0
	}
	dt := now.Sub(prevAt).Seconds()
	if dt <= 0 {
		return 0
	}
	return (total - prevTotal) / dt * 100
}

// liveProcessEntry returns the cached *procEntry for pid, evicting the entry
// when the PID now belongs to a different process (the kernel reuses PIDs;
// gopsutil's IsRunning compares create times). When the process is first observed
// or when a PID reuse is detected, static process metadata (name, cmdline, environ,
// podUID, createTime) is queried once and cached in the procEntry.
//
// A CreateTime failure is returned as an error: substituting the wall clock would
// give the process a different key on every scrape and fragment its history.
func liveProcessEntry(procCache map[int32]*procEntry, pid int32, inCluster bool, _ time.Time) (*procEntry, error) {
	if entry, ok := procCache[pid]; ok {
		if running, err := entry.proc.IsRunning(); err == nil && running {
			return entry, nil
		}
		delete(procCache, pid)
	}
	p, err := process.NewProcess(pid)
	if err != nil {
		return nil, err
	}
	name, err := p.Name()
	if err != nil {
		return nil, err
	}
	createTime, err := p.CreateTime()
	if err != nil {
		return nil, fmt.Errorf("create time for pid %d: %w", pid, err)
	}
	cmdline, environMap := readCmdlineEnviron(p)
	podUID := ""
	if inCluster {
		podUID = intern(exporter.ProcessPodUID(pid))
	}
	entry := &procEntry{
		proc:       p,
		name:       intern(name),
		cmdline:    cmdline,
		environ:    environMap,
		podUID:     podUID,
		createTime: createTime,
	}
	procCache[pid] = entry
	return entry, nil
}

// readCmdlineEnviron reads the mutable process metadata (cmdline, environ).
func readCmdlineEnviron(p *process.Process) (string, map[string]string) {
	cmdline, err := p.Cmdline()
	if err != nil {
		cmdline = ""
	}
	environSlice, err := p.Environ()
	if err != nil {
		return cmdline, make(map[string]string)
	}
	environMap := make(map[string]string, len(environSlice))
	for _, env := range environSlice {
		if k, v, ok := strings.Cut(env, "="); ok {
			environMap[intern(k)] = intern(v)
		}
	}
	return cmdline, environMap
}

// refreshIfExecd detects exec(2): the PID and create time stay the same but the
// process image changes. A cheap cmdline re-read is compared with the cached
// one; on change name, cmdline and environ are refreshed. The collector label
// cache notices the change through the sample's Name/CmdLine.
func refreshIfExecd(entry *procEntry) {
	cmdline, err := entry.proc.Cmdline()
	if err != nil || cmdline == entry.cmdline {
		return
	}
	if name, err := entry.proc.Name(); err == nil {
		entry.name = intern(name)
	}
	entry.cmdline, entry.environ = readCmdlineEnviron(entry.proc)
}

// selfIOErrOnce limits the unexpected-SelfIO-error log line to one per process.
var selfIOErrOnce sync.Once

type entryLookup func(procCache map[int32]*procEntry, pid int32, inCluster bool, now time.Time) (*procEntry, error)

func scrape(store *exporter.HistoryStore, procCache map[int32]*procEntry, inCluster bool) {
	pids, err := process.Pids()
	if err != nil {
		log.Printf("Error getting PIDs: %v", err)
		return
	}
	scrapePids(store, procCache, pids, inCluster, liveProcessEntry)
}

// scrapePids samples pids. A PID is reported active only after a sample was
// recorded for it, so an unreadable (e.g. reused) PID has its old series closed
// by MarkInactive instead of lingering.
func scrapePids(store *exporter.HistoryStore, procCache map[int32]*procEntry, pids []int32, inCluster bool, lookup entryLookup) {
	activePids := make(map[int32]bool, len(pids))
	now := time.Now()

	for _, pid := range pids {
		entry, err := lookup(procCache, pid, inCluster, now)
		if err != nil {
			delete(procCache, pid)
			continue // Process exited or inaccessible
		}
		refreshIfExecd(entry)
		p := entry.proc

		// Cumulative CPU seconds (user+system) feed the _total counter; the
		// same Times() read yields the CPU percent from the delta since the
		// previous scrape.
		var cpuSeconds, cpuUsage float64
		if times, err := p.Times(); err == nil && times != nil {
			cpuSeconds = times.User + times.System
			cpuUsage = entry.cpuPercent(totalCPUSeconds(times), now)
		}

		// Memory RSS and VMS
		var rss, vms uint64
		memInfo, err := p.MemoryInfo()
		if err == nil && memInfo != nil {
			rss = memInfo.RSS
			vms = memInfo.VMS
		}

		// I/O Counters. IOCounters reads /proc/<pid>/io, which also carries the
		// accounting of every child this process has reaped; SelfIO sums the
		// per-thread files instead and so credits only the issuing process.
		// Both are exported — neither is the whole truth on its own.
		var ioRead, ioWrite, ioReadSyscalls, ioWriteSyscalls uint64
		ioCounters, err := p.IOCounters()
		if err == nil && ioCounters != nil {
			ioRead = ioCounters.ReadBytes
			ioWrite = ioCounters.WriteBytes
			ioReadSyscalls = ioCounters.ReadCount   // /proc syscr
			ioWriteSyscalls = ioCounters.WriteCount // /proc syscw
		}

		var self exporter.IOStats
		if st, err := exporter.SelfIO("/proc", pid); err == nil {
			self = st
		} else if !errors.Is(err, exporter.ErrNoLiveTask) && !errors.Is(err, os.ErrNotExist) {
			// Unexpected (typically EACCES when not root): the series reads 0.
			// Counted inside SelfIO; logged once so it is not a per-PID,
			// per-scrape flood.
			selfIOErrOnce.Do(func() {
				log.Printf("self-IO unreadable for pid %d (further errors counted, not logged): %v", pid, err)
			})
		}

		// Add sample to HistoryStore
		store.AddSample(exporter.ProcessSample{
			Timestamp:           now,
			PID:                 pid,
			Name:                entry.name,
			PodUID:              entry.podUID,
			CmdLine:             entry.cmdline,
			Environ:             entry.environ,
			CPUUsage:            cpuUsage,
			CPUSeconds:          cpuSeconds,
			MemoryRSS:           rss,
			MemoryVMS:           vms,
			IORead:              ioRead,
			IOWrite:             ioWrite,
			IOReadSyscalls:      ioReadSyscalls,
			IOWriteSyscalls:     ioWriteSyscalls,
			IOReadSelf:          self.ReadBytes,
			IOWriteSelf:         self.WriteBytes,
			IOReadSyscallsSelf:  self.ReadSyscalls,
			IOWriteSyscallsSelf: self.WriteSyscalls,
			CreateTime:          entry.createTime,
			IsActive:            true,
		})
		activePids[pid] = true
	}

	// Mark inactive and purge from persistent cache
	store.MarkInactive(activePids)
	for pid := range procCache {
		if !activePids[pid] {
			delete(procCache, pid)
		}
	}
}

// totalCPUSeconds sums every field of a TimesStat. It replicates the
// deprecated cpu.TimesStat.Total(), which is what gopsutil's Percent(0)
// differences, so the computed CPU percent stays numerically equivalent.
func totalCPUSeconds(t *cpu.TimesStat) float64 {
	return t.User + t.System + t.Idle + t.Nice + t.Iowait + t.Irq +
		t.Softirq + t.Steal + t.Guest + t.GuestNice
}
