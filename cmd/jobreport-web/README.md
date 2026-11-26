# jobreport-web

A tiny web UI, shipped alongside **gitlab-procs-exporter**, that runs
[`jobreport`](../jobreport/README.md) from the browser: pick a Prometheus URL,
type a job id, optionally choose a UTC time window, hit **Report**, and see the
raw report output rendered in place.

The frontend is [htmx](https://htmx.org) — small forms that POST and swap HTML
fragments, so there is no JavaScript build step and no SPA framework.

## Single self-contained binary

Everything ships in **one** binary:

* The HTML templates, `htmx.min.js`, and CSS are compiled in via Go's `embed`
  directive — there are no external assets to deploy.
* The report itself is produced by the **same** binary re-exec'ing itself
  (self-exec). When the first argument is `report`, the process behaves exactly
  as the `jobreport` CLI; otherwise it starts the web server. So a single file on
  disk is both the server and the report engine — there is nothing else to
  install next to it.

```bash
# Build it (also produced by `make build` → .bin/jobreport-web)
go build -o jobreport-web ./cmd/jobreport-web

# Run the server
./jobreport-web -addr 127.0.0.1:8088

# The exact same binary, invoked as `report`, IS jobreport:
./jobreport-web report -h
```

## Install with `go install`

Because it is a self-contained `package main` (assets embedded via `go:embed`),
`go install` builds and installs it straight to `$GOBIN` (or `$GOPATH/bin`):

```bash
# Pinned to the main branch (use this until a release tag includes jobreport-web):
go install github.com/rachlenko/gitlab-procs-exporter/cmd/jobreport-web@main

# Once a tag >= the first release containing this package exists, @latest works too:
go install github.com/rachlenko/gitlab-procs-exporter/cmd/jobreport-web@latest

# Then run it (ensure $GOBIN / $(go env GOPATH)/bin is on your PATH):
jobreport-web -addr 127.0.0.1:8088
```

Note: `@latest` resolves to the newest **semver tag**. The latest tag (`v0.0.10`)
predates this package, so `@latest` currently fails with "found (v0.0.10), but
does not contain package …/cmd/jobreport-web" — use `@main` (or `@<commit>`) until
a newer tag is cut. From a checkout, `go install ./cmd/jobreport-web` always works.

## Flags & environment

| Flag     | Env var               | Default                       | Meaning                                            |
|----------|-----------------------|-------------------------------|----------------------------------------------------|
| `-addr`  | `JOBREPORT_WEB_ADDR`  | `127.0.0.1:8088`              | HTTP listen address (loopback by default).         |
| `-allowed-hosts` | `JOBREPORT_WEB_ALLOWED_HOSTS` | (none) | Extra Host names accepted when serving on a non-loopback address (comma-separated). |
| `-store` | `JOBREPORT_WEB_STORE` | `./jobreport-web-urls.json`   | Path to the Prometheus URL store (JSON) file.      |

The Prometheus URLs you add through the **Add URL** button are persisted to the
store file (written atomically) and reloaded into the dropdown on the next page
load.

## Routes

| Method & path     | Purpose                                                              |
|-------------------|---------------------------------------------------------------------|
| `GET /`           | The main page: Prometheus dropdown, job-id input, UTC window inputs. |
| `GET /static/...` | Embedded static assets (`htmx.min.js`, CSS).                         |
| `POST /prometheus`| Add a Prometheus URL to the store; returns the refreshed dropdown.   |
| `POST /report`    | Build the optional UTC window, run the report, return a `<pre>`.     |

Validation problems (bad URL, malformed window, bad job id) come back as a
visible error fragment with HTTP 200 so htmx shows the message in place rather
than a blank 500.

## Security caveat — internal tool only

> [!WARNING]
> **Do not expose jobreport-web on the public internet.** The server takes a
> user-supplied Prometheus URL and makes the backend connect to it — that is a
> server-side request forgery (SSRF) primitive by design. There is no
> authentication, and the report runs an exec of this binary on the host.

Built-in controls (they reduce, not remove, the risk):

* Binds to `127.0.0.1:8088` by default; set `-addr` / `JOBREPORT_WEB_ADDR`
  explicitly to listen elsewhere.
* `/report` only accepts a Prometheus URL that is already in the stored list,
  so a request cannot point the backend at an arbitrary host. Adding a URL is
  the trust decision; URLs with embedded credentials (`user:pw@`) are rejected,
  and the store holds at most 50 URLs.
* State-changing requests (POST) are rejected with 403 when `Sec-Fetch-Site` is
  not `same-origin`/`none` or when `Origin` does not match `Host` (CSRF).
* The `Host` header must be `localhost`, an IP literal, or the configured
  listen host (DNS-rebinding defence).
* At most 2 report child processes run at once; further requests get HTTP 429.
  Form bodies are capped at 64 KiB.
* The server has read/write/idle timeouts. Upstream responses are bounded
  (16 MiB Prometheus, 64 MiB job logs) and upstream error bodies are truncated.

There is still no authentication. Run it on a trusted, access-controlled
network (VPN, authenticating reverse proxy, or localhost) and only let
operators you trust reach it.
