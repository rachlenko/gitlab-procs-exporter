# Plan: Security Hardening, Reliability and Test Coverage

## Overview

Outcome of a deep multi-reviewer audit (Go correctness/concurrency, security, tests/perf/docs) of
`gitlab-procs-exporter`. Baseline: `go vet`, `make lint`, `go test -race ./...` and
`GOOS=windows go build ./...` are all clean; the findings below are real defects and gaps that
tooling does not catch. Work is ordered by severity: security first, then correctness, then
coverage, then docs/build hygiene.

Baseline coverage: exporter 90.7%, cmd/jobreport-web 69.6%, internal/jobreport 56.9%, main 54.1%,
deploy 30.5%, cmd/jobreport 0%.

## Hard Constraints (read before every iteration)

- Execute tasks top to bottom, ONE task per iteration. Mark `[x]` only when its verification passes.
- Write the failing test first (RED), then the fix (GREEN). Keep one `*_test.go` per implementation file.
- After every task touching Go: `make fmt`, `make lint`, `go test -race ./...`, and `GOOS=windows go build ./...` must pass.
- ZERO breaking changes to exported Prometheus metric names/labels and to the JSON shape of `/api/processes` and `/api/history`.
- Any new flag must keep the CURRENT default behaviour unless the task explicitly says otherwise (see "Decisions").
- No new third-party Go dependencies.
- Follow CLAUDE.md invariants: sanitize -> redact -> bound for labels; `RedactEnviron` and `scrubEnviron` share `isSensitivePair`; salted `fingerprint`; deferred cleanup of temp files in tests.
- Commits: use git-camus per CLAUDE.md, commit prefix per the commit-refs skill; NO Claude/Anthropic attribution anywhere.
- Plain ASCII in commit messages and MR text.
- Final gate: `make test`, `make lint`, `make build-windows` green. Then output the completion signal.

## Decisions (defaults chosen; change before running if you disagree)

- D1: Exporter `--listen-address` is added but defaults to `:<port>` (current behaviour). Loopback default would break existing deployments.
- D2: `--kubelet-insecure` stays default `true` for compatibility; add `--kubelet-ca-file` and verify TLS whenever it is set or insecure=false. Warn once at startup when insecure is in effect.
- D3: `jobreport-web` default bind changes to `127.0.0.1:8088` (internal tool, documented SSRF caveat).
- D4: Cmdline redaction on the JSON APIs is ON by default; `/metrics` cmdline label is NOT changed (label contract).

## Implementation Steps

### Task 1: Fix stored XSS in the dashboard (HIGH)

Finding: `dashboard/index.html` ~688-692 builds list items with `innerHTML` and raw `p.name`
(also in a `title="..."` attribute). Process names come from /proc and are attacker-controlled
on CI hosts.

**Files:**
- Modify: `dashboard/index.html`
- Modify: `main.go` (security headers middleware)
- Modify: `main_test.go`

- [x] 1. Replace the `innerHTML` construction of process list items with DOM node creation using `textContent` / `setAttribute`, or run every interpolated value through the existing `escapeHTML`. Audit every other `innerHTML` use (lines ~670, 699, 804-824) for untrusted interpolation.
- [x] 2. Make `escapeHTML` also escape quotes, and make the env redaction check tolerate non-string values.
- [x] 3. Add a middleware in `main.go` setting `X-Content-Type-Options: nosniff`, `X-Frame-Options: DENY`, `Referrer-Policy: no-referrer` on all routes. Do NOT add a CSP that blocks the CDN scripts until Task 2 vendors them.
- [x] 4. In `main_test.go`, test the headers on `/`, `/metrics`, `/api/processes`; add a test that the served dashboard HTML contains no unescaped `${p.name}` pattern.
- [x] 5. Run: `go test -race ./... && make lint`.

### Task 2: Vendor Chart.js and fonts, add CSP (MEDIUM)

**Files:**
- Create: `dashboard/vendor/` (pinned chart.js, with version noted in a comment/README)
- Modify: `dashboard/index.html`, `main.go`, `main_test.go`, `README.md`

- [x] 1. Download a PINNED chart.js release into `dashboard/vendor/` and serve it through the existing `go:embed`. Remove the unpinned `cdn.jsdelivr.net` reference. Replace Google Fonts with a system font stack.
- [x] 2. Add `Content-Security-Policy: default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:` to the dashboard route.
- [x] 3. Test that `/` references no external host and that the vendored asset is served with a JS content type.
- [x] 4. Document in README that the dashboard works air-gapped. Run: `go test -race ./... && make build`.

### Task 3: Redact secrets in cmdline and long environ values on the JSON APIs (HIGH/MEDIUM)

Findings: `/api/processes` and `/api/history` serialize raw `CmdLine`; `RedactEnviron` lacks the
over-long-value guard that `scrubEnviron` has, contradicting the CLAUDE.md invariant.

**Files:**
- Modify: `exporter/collector.go` (or a new `exporter/redact.go` if it keeps files small)
- Modify: `exporter/collector_test.go`, `main.go`, `main_test.go`

- [x] 1. Add `exporter.RedactCmdline(cmdline string, extraSubstrings []string) string`: redact the value of `--key=value`, `--key value`, `-p<value>`, `-p value` where key matches `IsSecretKey`/operator substrings, and any token for which `IsSecretValue` is true; also `Authorization:`/`Bearer` header arguments. Fail closed.
- [x] 2. In `RedactEnviron`, apply the same over-long-value rule as `scrubEnviron` (replace WHOLE value with `environTruncMarker()`, no prefix, no digest) and cap the variable count consistently. Share constants, do not duplicate them.
- [x] 3. Route `CmdLine` through `RedactCmdline` in both JSON handlers (D4). Do NOT change the `/metrics` cmdline label.
- [x] 4. Table-driven tests: token flags, `-p` forms, JSON/PEM blob under an innocuous key, bounded size, idempotence, and a test asserting `RedactEnviron` and `scrubEnviron` agree on a shared corpus.
- [x] 5. Update CLAUDE.md invariant text accordingly. Run: `go test -race ./exporter/ . && make lint`.

### Task 4: Exporter HTTP server hardening and flag validation (HIGH/MEDIUM)

Findings: server binds all interfaces with only `ReadHeaderTimeout`; `--interval<=0` makes
`time.NewTicker` panic; `--port` unvalidated; SIGTERM not handled; `srv.Shutdown` error dropped;
wrong Content-Type on JSON errors; handlers accept any method.

**Files:**
- Modify: `main.go`, `main_test.go`, `README.md`

- [x] 1. Validate in `parseFlags`: `interval > 0`, `0 < port <= 65535`; return an error (no panic). Tests for 0, negative, 0 port, 70000.
- [x] 2. Add `--listen-address` (default empty = `:<port>`, per D1). Test parsing and that an explicit loopback address binds there.
- [x] 3. Configure `http.Server` with `ReadTimeout`, `WriteTimeout` (generous for large /api/history), `IdleTimeout`, `MaxHeaderBytes`.
- [x] 4. Use `signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)`; log the `Shutdown` error; wait for scraper goroutines (`WaitGroup`) before `run` returns.
- [x] 5. Start scrapers only AFTER `LoadConfig` succeeds. Move `debug.SetGCPercent(50)` out of the goroutine into `run`.
- [x] 6. API handlers: allow only GET/HEAD (405 otherwise), set `Content-Type: application/json` explicitly on errors.
- [x] 7. Add a `run()` test on port 0 with a temp config (deferred cleanup): `/metrics` honours a `max_label_bytes` override (guards the `NewProcessCollectorWithConfig` contract), a missing config returns an error, ctx cancel stops server and goroutines (use `goleak`-style manual check, no new dependency).
- [x] 8. Run: `go test -race -count=3 . && make lint && GOOS=windows go build ./...`.

### Task 5: Scrape-path correctness (HIGH/MEDIUM)

Findings: PID reuse leaves the old sample `is_active`; unreadable reused PID keeps stale series;
`CreateTime` fallback of `now` fragments history; `exec` keeps stale name/cmdline.

**Files:**
- Modify: `exporter/history.go`, `exporter/history_test.go`, `main.go`, `main_test.go`

- [x] 1. RED: `history_test.go` test where PID P is reused with a different `CreateTime` within one interval; assert the old key's last sample becomes `IsActive=false` and only one key is active for P.
- [x] 2. GREEN: in `AddSample`, when replacing `activeKeys[pid]` with a different key, mark the previous key's last sample inactive.
- [x] 3. In `scrape()`, mark a PID active only after a successful sample; on `liveProcessEntry` failure evict the cache entry and let `MarkInactive` close the old series. Test with a fake/failing lookup.
- [x] 4. Remove the `now` fallback for `CreateTime`; return an error and skip the sample. Test no key churn across scrapes.
- [x] 5. Detect `exec`: cheaply re-read cmdline per scrape (or compare comm/exe); on change refresh the `procEntry` and invalidate the collector label cache entry for that key. Test with an entry whose cmdline changes.
- [x] 6. Run: `go test -race ./exporter/ . && make lint`.

### Task 6: Collector lock scope and QueryHistory cost (MEDIUM/LOW)

**Files:**
- Modify: `exporter/collector.go`, `exporter/collector_test.go`, `exporter/history.go`, `exporter/history_test.go`

- [x] 1. In `Collect`, build the metric slice under `labelMu` (with `defer`/scoped unlock) and send to `ch` after unlocking. Metric output must be byte-identical (existing golden tests stay green).
- [x] 2. Add a race test running `Collect` concurrently with `AddSample`/`MarkInactive` under `-race`.
- [x] 3. `QueryHistory`: lowercase the needle once, avoid per-key `ToLower` allocation where possible, and add a documented cap on returned timelines. Benchmark before/after (`go test -bench`), record numbers in the commit body.
- [x] 4. Delete unreachable `shannonEntropyFallback` after confirming no callers. (skipped - it is called by shannonEntropy for non-ASCII input and covered by TestShannonEntropy; only unreachable from IsSecretValue, so deleting would change tested behaviour)
- [x] 5. Run: `go test -race ./exporter/ && make lint`.

### Task 7: Kubelet client robustness and TLS (HIGH/MEDIUM)

Findings: SA token read once and never reloaded (projected tokens rotate -> permanent 401, stale
`kuber_*` data); TLS verification disabled by default; one bad pod quantity drops the whole
snapshot; `Pods()` uses `context.Background()` and unbounded `ReadAll`; milli `m` suffix unsupported.

**Files:**
- Modify: `exporter/kube.go`, `exporter/kube_test.go` (create if absent, one per impl file), `main.go`, `README.md`

- [x] 1. Re-read the token file on each `Pods()` call (or on 401, with a short TTL). Test with a temp token file rewritten between calls (deferred cleanup).
- [x] 2. Add `--kubelet-ca-file`; build `tls.Config` with `RootCAs` when set or when insecure=false (D2). Log a single startup warning when insecure is active. Tests for both flag values on `NewKubeletClient` (inspect the transport config).
- [x] 3. Support the `m` (milli) suffix for memory quantities. Skip and log a malformed pod instead of aborting the whole list. Tests incl. one bad pod among good ones.
- [x] 4. Pass the scraper context into `Pods()`, wrap errors with `%w`, cap the body with `io.LimitReader` (e.g. 32 MiB). After N consecutive failures mark the store stale so stale `kuber_*` series are dropped rather than served forever (test with a fake server returning 401).
- [x] 5. Run: `go test -race ./exporter/ . && make lint`.

### Task 8: jobreport / jobreport-web hardening (HIGH/MEDIUM)

Findings: SSRF with response disclosure, CSRF-able unauthenticated POSTs on all interfaces;
no server timeouts; unbounded `ReadAll`; unbounded child process fan-out; userinfo in URLs stored
and logged; unbounded store growth and request body size.

**Files:**
- Modify: `cmd/jobreport-web/main.go`, `server.go`, `runner.go`, `store.go` and their tests
- Modify: `internal/jobreport/prom.go`, `logparse.go` and tests
- Modify: `cmd/jobreport-web/README.md`

- [x] 1. Default `--addr` to `127.0.0.1:8088` (D3); keep `JOBREPORT_WEB_ADDR` override. Replace `http.ListenAndServe` with an `http.Server` having Read/ReadHeader/Write/Idle timeouts; remove the G114 nolint.
- [x] 2. CSRF/Origin: on POST/DELETE reject when `Sec-Fetch-Site` is present and not `same-origin`/`none`, or when `Origin` host mismatches `Host`. Add a Host allowlist check against DNS rebinding (loopback names + configured addr). Table tests.
- [x] 3. `runReport` must require `prom` to be one of the stored URLs (documented), reject URLs with userinfo in `normalizeURL`, cap store size, wrap form parsing in `http.MaxBytesReader`.
- [x] 4. Add a semaphore limiting concurrent report child processes (e.g. 2) returning 429 when saturated; test with a stub runner.
- [x] 5. In `internal/jobreport`: wrap `io.ReadAll` bodies with `io.LimitReader` (64 MiB logs, 16 MiB Prometheus); do not echo upstream error bodies beyond a short truncated snippet. Tests with an oversized `httptest` response.
- [x] 6. Update the README SSRF caveat to describe the new controls. Run: `go test -race ./cmd/... ./internal/... && make lint && GOOS=windows go build ./...`.

### Task 9: Deploy package hardening and tests (MEDIUM/HIGH test gap)

Findings: `ServiceName`/`ConfigPath`/`ServiceUser` unvalidated in the unit file (path traversal /
directive injection as root); `--update` installs a .deb as root with no integrity check;
`deploy` coverage 30.5% with root-privileged paths at 0%; Windows relative `--config` breaks under
System32; interval default mismatch (10s binary vs 1m deploy).

**Files:**
- Modify: `deploy/systemd.go`, `deploy/release.go`, `deploy/service_windows.go`, `deploy/deps.go` and tests (`systemd_test.go`, `release_test.go`, ...)

- [x] 1. Validate `ServiceName` against `^[A-Za-z0-9_.@-]+$` (no separators), `ServiceUser` likewise, `ConfigPath` absolute with no quotes/control characters; quote/escape `ExecStart` per systemd rules (paths with spaces). Return clear errors. Table tests incl. `../x`, newline, quote.
- [x] 2. Inject a command runner interface and a unit directory so `InstallService`, `writeUnit`, `UninstallService`, `runCmd` are testable with temp dirs and a fake runner (deferred cleanup). Test rendering golden for the unit file, failure paths and idempotent reinstall.
- [x] 3. `--update`: validate the asset URL host/path (GitHub release assets only), download the goreleaser checksums file and verify SHA256 before `dpkg -i`; refuse on mismatch. Tests with `httptest` TLS server and fake runner. (Signature verification is out of scope; note it as follow-up.)
- [x] 4. Tighten the unit: `CapabilityBoundingSet=CAP_SYS_PTRACE CAP_DAC_READ_SEARCH CAP_NET_BIND_SERVICE` (+ ambient NET_BIND_SERVICE for ports < 1024), `ProtectProc=default`, `PrivateDevices=true`, `SystemCallFilter=@system-service`, add `AF_UNIX` to `RestrictAddressFamilies`. Verify with `systemd-analyze verify` when available (skip gracefully otherwise).
- [x] 5. Windows: `filepath.Abs` the config path at install time; make deploy defaults (`Interval`) reuse one shared constant with `main.go` (10s). Windows file only cross-built: `GOOS=windows go vet ./deploy/`.
- [x] 6. Run: `go test -race -cover ./deploy/ && make lint && make build-windows`. Target deploy coverage >= 70% on linux.

### Task 10: Container and Kubernetes manifest hardening (MEDIUM)

**Files:**
- Modify: `Dockerfile.goreleaser`, `deploy/k8s/daemonset.yaml`, `deploy/k8s/` (add `networkpolicy.yaml`), `README.md`

- [x] 1. DaemonSet securityContext: `allowPrivilegeEscalation: false`, `readOnlyRootFilesystem: true`, `capabilities.drop: [ALL]` plus `add: [SYS_PTRACE, DAC_READ_SEARCH]` ONLY if `/proc/*/environ` access still works (validate by reasoning + documenting; keep `runAsUser: 0` and `hostPID`), `seccompProfile: RuntimeDefault`.
- [x] 2. Add a NetworkPolicy allowing ingress to the metrics port only from the monitoring namespace (label configurable, documented).
- [x] 3. Dockerfile: pin the base image by digest (record tag in a comment), document why root is required, no HEALTHCHECK needed in k8s (probes) - add probes to the DaemonSet if missing.
- [x] 4. Validate manifests parse: `kubectl apply --dry-run=client -f deploy/k8s/` if available, else a YAML lint. Document in README. (kubectl cluster unreachable here: verified with kubectl kustomize + PyYAML parse)

### Task 11: Close the coverage gaps in jobreport and main (MEDIUM)

**Files:**
- Modify/Create tests: `internal/jobreport/*_test.go`, `cmd/jobreport/main_test.go`, `cmd/jobreport-web/*_test.go`, `main_test.go`

- [x] 1. `internal/jobreport`: `httptest` servers for Prometheus and the log URL; golden tests for `report`, `renderRows`, `stepFor`, `runURL`, `printJobSection`, `Duration`, `fetchLog`, and `Main`/`run` exit codes.
- [x] 2. `cmd/jobreport-web`: tests for `serve`/`Handler`, `logRequests`, `statusRecorder`, `selfPath`, `envOr`, and `handlePrometheusDelete` (<47% today).
- [x] 3. `cmd/jobreport`: a smoke test that `main` delegates and returns the engine exit code (refactor to `run() int` if needed).
- [x] 4. `exporter/config.go`: cover the non-overridden branch of `labelByteLimit`.
- [x] 5. Add a `-race` concurrent test for `HistoryStore` + `Collect` if not covered in Task 6 (already covered by TestCollectConcurrentWithStoreWrites). Run `go test -race -cover ./...`; targets: exporter >= 90%, main >= 75%, internal/jobreport >= 80%, cmd/jobreport-web >= 80%.

### Task 12: Scrape-path efficiency and SelfIO observability (LOW/MEDIUM)

Measure first; keep only changes that show a win in benchmarks.

**Files:**
- Modify: `main.go`, `exporter/procio_linux.go`, tests/benchmarks

- [x] 1. Add a benchmark of one scrape over N synthetic cached entries; record baseline allocs/op in the commit body. (BenchmarkScrapePids, up to 100 live pids, warm cache: baseline 12.6 ms, 1.31 MB, 9444 allocs/op)
- [x] 2. Derive CPU percent from the already-read `Times()` delta instead of calling `Percent(0)` (saves a /proc/<pid>/stat read per PID). Prove numerical equivalence within tolerance in a test, otherwise drop this item. (done: procEntry.cpuPercent, 7925 allocs/op, ~10 ms; equivalence test vs gopsutil Percent(0))
- [x] 3. `SelfIO`: stop allocating a path per thread (reuse a buffer / `strconv.AppendInt`), and count/log (debug) read errors instead of silently emitting 0. Do NOT change metric names; emit nothing extra to `/metrics` without an explicit decision. (done: unexpected errors counted via exporter.SelfIOErrors and logged once; the path-buffer change showed identical 107 allocs/op, dominated by os.Open, so filepath.Join was kept as simpler)
- [x] 4. Cache the redacted `/api/processes` environ per `(pid, createTime)` only if a benchmark shows >20% gain; otherwise skip and mark `[x] skipped - no measurable win`. (skipped - BenchmarkServeAPIProcesses shows redaction is ~48% of the handler, but a cache keyed by (pid, createTime) would go stale on exec-time environ refresh and risks serving outdated redaction; not worth it for a low-traffic endpoint)
- [x] 5. Run: `go test -race ./... && go test -bench . -benchmem ./exporter/ .`.

### Task 13: Build, packaging, docs and plan hygiene (MEDIUM/LOW)

**Files:**
- Modify: `Makefile`, `.goreleaser.yml`, `e2e_test.sh`, `README.md`, `CLAUDE.md`, `CONTRIBUTING.md`
- Move: stale plans under `docs/superpowers/plans/`

- [x] 1. Makefile: remove the duplicate `race` target; stop `make test` from running `go clean -testcache` every time (add a separate `make test-nocache` if wanted); pin the `tools` versions instead of `@latest`; add `make e2e` building first and running `e2e_test.sh`.
- [x] 2. `e2e_test.sh`: honour a `BINARY` env var (default `.bin/gitlab-procs-exporter`).
- [x] 3. `.goreleaser.yml`: include `jobreport-web` in nfpms deb/rpm `ids`, or state explicitly in README why not. Verify with `goreleaser check` if installed.
- [x] 4. README: fix the Windows service `--interval` default text (code default is 10s); document the new flags (`--listen-address`, `--kubelet-ca-file`), the redaction behaviour, and the root requirement for `/proc/*/environ`.
- [x] 5. CLAUDE.md: add `exporter/kube.go` (KubeletClient, KubeStore, quantity parsing) to the architecture list; note the Windows build for `internal/jobreport` and `cmd/jobreport-web`; add the cmdline-redaction invariant from Task 3.
- [x] 6. Move the five fully-implemented plans in `docs/superpowers/plans/` (dpkg lifecycle, configurable environ filters, kubernetes metrics, systemd config flag, goreleaser docker image) to `docs/superpowers/plans/completed/` after spot-checking each is implemented; consolidate with `docs/plans/completed/` by documenting the single convention in CONTRIBUTING.md.
- [x] 7. Final gate: `make test && make lint && make build-windows`.

## Success criteria

- [x] All tasks above are `[x]` and the final gate (`make test`, `make lint`, `make build-windows`) is green.
- [x] No change to exported metric names/labels or JSON API shape (existing golden/contract tests unchanged).
- [x] `go test -race -cover ./...` shows the coverage targets from Task 11 and deploy >= 70%.
