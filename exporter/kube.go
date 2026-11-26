package exporter

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ParseCPUQuantity parses a Kubernetes CPU quantity into cores.
// "500m" -> 0.5, "2" -> 2. Empty string -> 0.
func ParseCPUQuantity(s string) (float64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, nil
	}
	if strings.HasSuffix(s, "m") {
		milli, err := strconv.ParseFloat(strings.TrimSuffix(s, "m"), 64)
		if err != nil {
			return 0, fmt.Errorf("cpu quantity %q: %w", s, err)
		}
		return milli / 1000, nil
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, fmt.Errorf("cpu quantity %q: %w", s, err)
	}
	return v, nil
}

var memSuffixes = []struct {
	suffix string
	mult   float64
}{
	{"Ei", 1 << 60}, {"Pi", 1 << 50}, {"Ti", 1 << 40}, {"Gi", 1 << 30},
	{"Mi", 1 << 20}, {"Ki", 1 << 10},
	{"E", 1e18}, {"P", 1e15}, {"T", 1e12}, {"G", 1e9}, {"M", 1e6}, {"k", 1e3},
	{"m", 1e-3},
}

// ParseMemoryQuantity parses a Kubernetes memory quantity into bytes.
// "512Mi" -> 536870912, "128M" -> 128000000, "500m" -> 0.5. Empty string -> 0.
func ParseMemoryQuantity(s string) (float64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, nil
	}
	for _, ms := range memSuffixes {
		if strings.HasSuffix(s, ms.suffix) {
			num, err := strconv.ParseFloat(strings.TrimSuffix(s, ms.suffix), 64)
			if err != nil {
				return 0, fmt.Errorf("memory quantity %q: %w", s, err)
			}
			return num * ms.mult, nil
		}
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, fmt.Errorf("memory quantity %q: %w", s, err)
	}
	return v, nil
}

// podUIDRe matches the pod UID embedded in a cgroup path, in either cgroupfs
// ("pod<uuid>") or systemd ("pod<uuid>.slice") form. UID separators may be
// dashes or underscores.
var podUIDRe = regexp.MustCompile(`pod([0-9a-fA-F]{8}[-_][0-9a-fA-F]{4}[-_][0-9a-fA-F]{4}[-_][0-9a-fA-F]{4}[-_][0-9a-fA-F]{12})`)

// PodUIDFromCgroup extracts the Kubernetes pod UID from /proc/<pid>/cgroup
// content, returning the canonical dashed UUID, or "" if none is present.
func PodUIDFromCgroup(content string) string {
	m := podUIDRe.FindStringSubmatch(content)
	if m == nil {
		return ""
	}
	return strings.ReplaceAll(m[1], "_", "-")
}

// saTokenPath is the in-cluster service account token path; var (not const)
// so tests can override it.
var saTokenPath = "/var/run/secrets/kubernetes.io/serviceaccount/token" //nolint:gosec // G101: filesystem path to the SA token, not a hardcoded credential

// InCluster reports whether the process is running inside a Kubernetes cluster.
func InCluster() bool {
	if os.Getenv("KUBERNETES_SERVICE_HOST") == "" {
		return false
	}
	if _, err := os.Stat(saTokenPath); err != nil {
		return false
	}
	return true
}

// KubePodInfo holds the summed resource requests for one pod.
type KubePodInfo struct {
	UID        string
	CPURequest float64 // cores
	MemRequest float64 // bytes
}

type podList struct {
	Items []struct {
		Metadata struct {
			UID string `json:"uid"`
		} `json:"metadata"`
		Spec struct {
			Containers podContainers `json:"containers"`
		} `json:"spec"`
	} `json:"items"`
}

// parsePodList parses a kubelet /pods response into per-pod summed requests.
// A pod with a malformed quantity is skipped and logged rather than aborting
// the whole snapshot, so one bad pod cannot blank every kuber_* series.
func parsePodList(data []byte) ([]KubePodInfo, error) {
	var pl podList
	if err := json.Unmarshal(data, &pl); err != nil {
		return nil, fmt.Errorf("parse pod list: %w", err)
	}
	out := make([]KubePodInfo, 0, len(pl.Items))
	for _, item := range pl.Items {
		info, err := podInfoFromItem(item.Metadata.UID, item.Spec.Containers)
		if err != nil {
			log.Printf("kube: skipping pod %q: %v", item.Metadata.UID, err)
			continue
		}
		out = append(out, info)
	}
	return out, nil
}

type podContainers = []struct {
	Resources struct {
		Requests struct {
			CPU    string `json:"cpu"`
			Memory string `json:"memory"`
		} `json:"requests"`
	} `json:"resources"`
}

func podInfoFromItem(uid string, ctrs podContainers) (KubePodInfo, error) {
	info := KubePodInfo{UID: uid}
	for _, ctr := range ctrs {
		cpu, err := ParseCPUQuantity(ctr.Resources.Requests.CPU)
		if err != nil {
			return KubePodInfo{}, err
		}
		mem, err := ParseMemoryQuantity(ctr.Resources.Requests.Memory)
		if err != nil {
			return KubePodInfo{}, err
		}
		info.CPURequest += cpu
		info.MemRequest += mem
	}
	return info, nil
}

// maxPodsBodyBytes caps the kubelet /pods response body.
const maxPodsBodyBytes = 32 << 20

// kubeletTimeout bounds one kubelet request.
const kubeletTimeout = 5 * time.Second

// KubeletClient queries the node-local kubelet read-only API.
type KubeletClient struct {
	baseURL   string
	tokenPath string // re-read on every Pods() call; projected tokens rotate
	token     string // static fallback used only when tokenPath is empty
	http      *http.Client
}

// kubeletAddr resolves the kubelet host: HOST_IP, then NODE_NAME, then loopback.
func kubeletAddr() string {
	if v := os.Getenv("HOST_IP"); v != "" {
		return v
	}
	if v := os.Getenv("NODE_NAME"); v != "" {
		return v
	}
	return "127.0.0.1"
}

// kubeletTLSConfig builds the client TLS config. Verification is enabled
// whenever a CA file is given or insecure is false; only insecure=true with
// no CA file skips verification.
func kubeletTLSConfig(insecure bool, caFile string) (*tls.Config, error) {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if caFile != "" {
		pem, err := os.ReadFile(caFile) //nolint:gosec // G304: operator-supplied CA path
		if err != nil {
			return nil, fmt.Errorf("read kubelet CA file: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("kubelet CA file %q: no valid PEM certificates", caFile)
		}
		cfg.RootCAs = pool
		return cfg, nil
	}
	cfg.InsecureSkipVerify = insecure //nolint:gosec // node-local kubelet self-signed cert; opt-out via --kubelet-insecure=false
	return cfg, nil
}

// NewKubeletClient builds a client using the in-cluster SA token. TLS is
// verified when caFile is set or insecure is false.
func NewKubeletClient(insecure bool, caFile string) (*KubeletClient, error) {
	if _, err := os.ReadFile(saTokenPath); err != nil {
		return nil, fmt.Errorf("read SA token: %w", err)
	}
	tlsCfg, err := kubeletTLSConfig(insecure, caFile)
	if err != nil {
		return nil, err
	}
	tr := &http.Transport{TLSClientConfig: tlsCfg}
	return &KubeletClient{
		baseURL:   fmt.Sprintf("https://%s:10250", kubeletAddr()),
		tokenPath: saTokenPath,
		http:      &http.Client{Timeout: kubeletTimeout, Transport: tr},
	}, nil
}

// BaseURL returns the kubelet base URL (for logging).
func (c *KubeletClient) BaseURL() string { return c.baseURL }

func (c *KubeletClient) bearer() (string, error) {
	if c.tokenPath == "" {
		return c.token, nil
	}
	tok, err := os.ReadFile(c.tokenPath)
	if err != nil {
		return "", fmt.Errorf("read SA token: %w", err)
	}
	return strings.TrimSpace(string(tok)), nil
}

// Pods fetches and parses the node's pod list from the kubelet.
func (c *KubeletClient) Pods(ctx context.Context) ([]KubePodInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, kubeletTimeout)
	defer cancel()
	tok, err := c.bearer()
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/pods", nil)
	if err != nil {
		return nil, fmt.Errorf("build kubelet request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("kubelet /pods: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("kubelet /pods: status %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxPodsBodyBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read kubelet /pods body: %w", err)
	}
	if len(data) > maxPodsBodyBytes {
		return nil, fmt.Errorf("kubelet /pods: body exceeds %d bytes", maxPodsBodyBytes)
	}
	return parsePodList(data)
}

// kubeStaleAfterFailures is how many consecutive failed polls make the store
// drop its snapshot, so stale kuber_* series are not served forever.
const kubeStaleAfterFailures = 3

// KubeStore holds the latest snapshot of pod UID -> resource requests.
type KubeStore struct {
	mu       sync.RWMutex
	pods     map[string]KubePodInfo
	failures int
}

// NewKubeStore creates an empty KubeStore.
func NewKubeStore() *KubeStore {
	return &KubeStore{pods: make(map[string]KubePodInfo)}
}

// Replace atomically swaps the whole snapshot and clears the failure streak.
func (ks *KubeStore) Replace(pods []KubePodInfo) {
	next := make(map[string]KubePodInfo, len(pods))
	for _, p := range pods {
		next[p.UID] = p
	}
	ks.mu.Lock()
	ks.pods = next
	ks.failures = 0
	ks.mu.Unlock()
}

// RecordFailure notes a failed poll. After kubeStaleAfterFailures consecutive
// failures the snapshot is dropped; it reports whether that just happened.
func (ks *KubeStore) RecordFailure() bool {
	ks.mu.Lock()
	defer ks.mu.Unlock()
	ks.failures++
	if ks.failures == kubeStaleAfterFailures {
		ks.pods = make(map[string]KubePodInfo)
		return true
	}
	return false
}

// Get returns the pod info for a UID.
func (ks *KubeStore) Get(uid string) (KubePodInfo, bool) {
	ks.mu.RLock()
	defer ks.mu.RUnlock()
	p, ok := ks.pods[uid]
	return p, ok
}
