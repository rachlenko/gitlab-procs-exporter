# Kubernetes deploy templates

Example/template manifests that run `gitlab-procs-exporter` as a **DaemonSet**
(one pod per Linux node) and emit the in-cluster `kuber_cpu_request` /
`kuber_memory_request` metrics. See the project README sections
[Kubernetes job-resource metrics](../../README.md#kubernetes-job-resource-metrics),
[Adding sensitive-data filters](../../README.md#adding-sensitive-data-filters)
and [Label size contract](../../README.md#label-size-contract).

## Files

| File | Purpose |
|------|---------|
| `namespace.yaml` | `monitoring` namespace. |
| `serviceaccount.yaml` | ServiceAccount the pods run as. |
| `rbac.yaml` | ClusterRole + binding granting `get nodes/proxy` (kubelet `/pods` authz). |
| `configmap.yaml` | `config.yaml` with `redact_key_substrings` (the redaction filters) and `max_label_bytes` (per-label size limits). |
| `daemonset.yaml` | The DaemonSet itself. |
| `service.yaml` | ClusterIP Service fronting the pods on the `metrics` port. |
| `servicemonitor.yaml` | Prometheus Operator ServiceMonitor scraping that Service. |
| `networkpolicy.yaml` | Ingress to the `metrics` port only from the `monitoring` namespace (change the `kubernetes.io/metadata.name` value if Prometheus runs elsewhere). |
| `kustomization.yaml` | Ties them together for `kubectl apply -k`. |

## Apply

```bash
kubectl apply -k deploy/k8s/

# Verify on one pod:
kubectl -n monitoring exec ds/gitlab-procs-exporter -- \
  sh -c 'wget -qO- localhost:8000/metrics | grep kuber_'
```

## Key parameters (and why)

- **`hostPID: true`** — shares the host PID namespace so `/proc` inside the
  container reflects the **node's** processes. This is how the exporter reads the
  host process table — there is **no bind-mount of `/proc`**.
- **`securityContext.runAsUser: 0`** — root is required to read every process's
  `/proc/<pid>/environ` and I/O counters.
- **Hardened container context** — `allowPrivilegeEscalation: false`,
  `readOnlyRootFilesystem: true`, `seccompProfile: RuntimeDefault`, and
  `capabilities` drop `ALL` then add back only `SYS_PTRACE` (ptrace access
  check the kernel applies to another uid's `environ`/`io`) and
  `DAC_READ_SEARCH` (bypass the `0400` file mode). With `hostPID` the targets
  share the PID namespace, so nothing else is needed. If `environ` or I/O
  metrics go empty on your kernel/LSM, test by temporarily removing the
  `capabilities` block before widening anything else.
- **Probes** — readiness and liveness `httpGet /metrics` on the `metrics` port.
- **`networkpolicy.yaml`** — only the `monitoring` namespace may reach port 8000.
- **`nodeSelector: kubernetes.io/os: linux`** + **`tolerations: [{operator: Exists}]`**
  — run one pod on every Linux node, including tainted / control-plane nodes.
- **`env.HOST_IP` (Downward API `status.hostIP`)** — the node IP used to reach
  *this* node's kubelet at `https://$HOST_IP:10250/pods`.
- **`rbac.yaml` (`get nodes/proxy`)** — lets the kubelet authorize the SA token
  for that request; without it the kube metrics stay empty.

## Validate the manifests

```bash
kubectl kustomize deploy/k8s/ > /dev/null          # renders offline, no cluster needed
kubectl apply --dry-run=client -f deploy/k8s/      # needs a reachable cluster for API discovery
python3 -c "import yaml,glob;[list(yaml.safe_load_all(open(f))) for f in glob.glob('deploy/k8s/*.yaml')]"
```

The `ServiceMonitor` needs the Prometheus Operator CRD to apply to a real cluster.

## Customize the config (redaction filters, label limits)

Edit `configmap.yaml`:

- `redact_key_substrings` — case-insensitive substrings of the
  environment-variable **name**; any match renders that variable as
  `NAME=[REDACTED]`.
- `max_label_bytes` — raises or lowers individual entries of the
  [label size contract](../../README.md#label-size-contract).

Then re-apply and restart so the change is picked up (config is read once at
startup, fail-fast):

```bash
kubectl apply -k deploy/k8s/
kubectl -n monitoring rollout restart ds/gitlab-procs-exporter
```

⚠️ **Fail-fast means CrashLoopBackOff.** A missing or malformed file, an unknown
label name under `max_label_bytes`, or a limit below 49 bytes aborts startup.
After editing this ConfigMap, check `kubectl -n monitoring logs ds/gitlab-procs-exporter`
— the error names the offending key.

## Prometheus scraping

Two options are included:

- **Prometheus Operator (recommended):** `service.yaml` + `servicemonitor.yaml`
  are applied by this kustomization. The ServiceMonitor scrapes the Service's
  endpoints on the `metrics` port every 30s. It needs the Operator's CRDs — see
  [`deploy/argocd/kube-prometheus-stack.yaml`](../argocd/kube-prometheus-stack.yaml),
  an ArgoCD Application that installs `kube-prometheus-stack` (with
  `serviceMonitorSelectorNilUsesHelmValues: false` so this ServiceMonitor is
  discovered). Apply the stack **before** the ServiceMonitor so the CRD exists.
- **Plain Prometheus:** the DaemonSet pods also carry `prometheus.io/scrape`
  annotations for `kubernetes_sd_configs` relabeling, if you don't run the
  Operator.

> Without the Prometheus Operator CRDs installed, `kubectl apply -k` fails on the
> `ServiceMonitor` kind. Either install the stack first, or temporarily drop
> `servicemonitor.yaml` from `kustomization.yaml`.

## TLS

The node-local kubelet uses a self-signed cert, so TLS verification is skipped
by default. Add `--kubelet-insecure=false` to the container `args` only if your
kubelet presents a CA-trusted certificate.
