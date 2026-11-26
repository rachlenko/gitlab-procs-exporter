package exporter

import (
	"context"
	"crypto/tls"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestParseCPUQuantity(t *testing.T) {
	cases := map[string]float64{
		"500m": 0.5, "250m": 0.25, "1": 1, "2": 2, "1500m": 1.5, "": 0,
	}
	for in, want := range cases {
		got, err := ParseCPUQuantity(in)
		if err != nil {
			t.Errorf("ParseCPUQuantity(%q) error: %v", in, err)
			continue
		}
		if got != want {
			t.Errorf("ParseCPUQuantity(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestParseMemoryQuantity(t *testing.T) {
	cases := map[string]float64{
		"512Mi": 536870912, "1Gi": 1073741824, "128M": 128000000,
		"1000": 1000, "2Ki": 2048, "": 0, "500m": 0.5,
	}
	for in, want := range cases {
		got, err := ParseMemoryQuantity(in)
		if err != nil {
			t.Errorf("ParseMemoryQuantity(%q) error: %v", in, err)
			continue
		}
		if got != want {
			t.Errorf("ParseMemoryQuantity(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestPodUIDFromCgroup(t *testing.T) {
	cgroupfs := "12:cpuset:/kubepods/besteffort/pod1234abcd-12ab-34cd-56ef-1234567890ab/abc123def456\n"
	systemd := "0::/kubepods.slice/kubepods-burstable.slice/" +
		"kubepods-burstable-pod1234abcd_12ab_34cd_56ef_1234567890ab.slice/cri-containerd-xyz.scope\n"
	want := "1234abcd-12ab-34cd-56ef-1234567890ab"

	if got := PodUIDFromCgroup(cgroupfs); got != want {
		t.Errorf("cgroupfs: got %q, want %q", got, want)
	}
	if got := PodUIDFromCgroup(systemd); got != want {
		t.Errorf("systemd: got %q, want %q", got, want)
	}
	if got := PodUIDFromCgroup("0::/system.slice/sshd.service\n"); got != "" {
		t.Errorf("non-k8s: got %q, want empty", got)
	}
}

func TestInCluster(t *testing.T) {
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "token")
	if err := os.WriteFile(tokenFile, []byte("tok"), 0o600); err != nil {
		t.Fatal(err)
	}
	orig := saTokenPath
	saTokenPath = tokenFile
	defer func() { saTokenPath = orig }()

	t.Setenv("KUBERNETES_SERVICE_HOST", "10.0.0.1")
	if !InCluster() {
		t.Error("expected InCluster() true when env + token present")
	}

	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	if InCluster() {
		t.Error("expected InCluster() false when env unset")
	}

	t.Setenv("KUBERNETES_SERVICE_HOST", "10.0.0.1")
	saTokenPath = filepath.Join(dir, "missing")
	if InCluster() {
		t.Error("expected InCluster() false when token missing")
	}
}

const samplePodList = `{
  "items": [
    {"metadata": {"uid": "pod-aaa"},
     "spec": {"containers": [
       {"resources": {"requests": {"cpu": "500m", "memory": "512Mi"}}},
       {"resources": {"requests": {"cpu": "250m", "memory": "256Mi"}}}
     ]}},
    {"metadata": {"uid": "pod-bbb"},
     "spec": {"containers": [
       {"resources": {"requests": {"cpu": "1", "memory": "1Gi"}}}
     ]}}
  ]
}`

func TestParsePodList(t *testing.T) {
	pods, err := parsePodList([]byte(samplePodList))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]KubePodInfo{}
	for _, p := range pods {
		got[p.UID] = p
	}
	if got["pod-aaa"].CPURequest != 0.75 {
		t.Errorf("pod-aaa CPU = %v, want 0.75", got["pod-aaa"].CPURequest)
	}
	if got["pod-aaa"].MemRequest != 805306368 { // 512Mi + 256Mi
		t.Errorf("pod-aaa Mem = %v, want 805306368", got["pod-aaa"].MemRequest)
	}
	if got["pod-bbb"].CPURequest != 1 {
		t.Errorf("pod-bbb CPU = %v, want 1", got["pod-bbb"].CPURequest)
	}
}

func TestParsePodListMissingRequests(t *testing.T) {
	// Container with no resources/requests field must produce zero values, not an error.
	raw := []byte(`{"items":[{"metadata":{"uid":"pod-noreq"},"spec":{"containers":[{"name":"c"}]}}]}`)
	pods, err := parsePodList(raw)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(pods) != 1 {
		t.Fatalf("expected 1 pod, got %d", len(pods))
	}
	p := pods[0]
	if p.CPURequest != 0 {
		t.Errorf("CPURequest = %v, want 0", p.CPURequest)
	}
	if p.MemRequest != 0 {
		t.Errorf("MemRequest = %v, want 0", p.MemRequest)
	}
}

func TestKubeletClientPods(t *testing.T) {
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/pods" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(samplePodList))
	}))
	defer ts.Close()

	c := &KubeletClient{baseURL: ts.URL, token: "tok", http: ts.Client()}
	pods, err := c.Pods(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(pods) != 2 {
		t.Fatalf("expected 2 pods, got %d", len(pods))
	}
}

func TestKubeStoreReplaceGet(t *testing.T) {
	ks := NewKubeStore()
	if _, ok := ks.Get("pod-aaa"); ok {
		t.Error("expected miss on empty store")
	}
	ks.Replace([]KubePodInfo{{UID: "pod-aaa", CPURequest: 0.5, MemRequest: 1024}})
	got, ok := ks.Get("pod-aaa")
	if !ok || got.CPURequest != 0.5 || got.MemRequest != 1024 {
		t.Errorf("unexpected Get result: %+v ok=%v", got, ok)
	}
	// Replace fully swaps the snapshot.
	ks.Replace([]KubePodInfo{{UID: "pod-bbb", CPURequest: 1}})
	if _, ok := ks.Get("pod-aaa"); ok {
		t.Error("expected pod-aaa gone after Replace")
	}
}

func writeTemp(t *testing.T, name, content string) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestKubeletClientRereadsToken(t *testing.T) {
	var last atomic.Value
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		last.Store(r.Header.Get("Authorization"))
		_, _ = w.Write([]byte(`{"items":[]}`))
	}))
	defer ts.Close()

	tokPath := writeTemp(t, "token", "one\n")
	c := &KubeletClient{baseURL: ts.URL, tokenPath: tokPath, http: ts.Client()}
	if _, err := c.Pods(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := last.Load(); got != "Bearer one" {
		t.Errorf("first auth = %v, want Bearer one", got)
	}
	if err := os.WriteFile(tokPath, []byte("two"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Pods(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := last.Load(); got != "Bearer two" {
		t.Errorf("rotated auth = %v, want Bearer two", got)
	}
}

func TestNewKubeletClientTLS(t *testing.T) {
	ts := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer ts.Close()
	caPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ts.Certificate().Raw}))
	caPath := writeTemp(t, "ca.crt", caPEM)
	badCA := writeTemp(t, "bad.crt", "not pem")
	tokPath := writeTemp(t, "token", "tok")
	orig := saTokenPath
	saTokenPath = tokPath
	defer func() { saTokenPath = orig }()

	tlsOf := func(c *KubeletClient) *tls.Config {
		return c.http.Transport.(*http.Transport).TLSClientConfig
	}

	c, err := NewKubeletClient(true, "")
	if err != nil {
		t.Fatal(err)
	}
	if !tlsOf(c).InsecureSkipVerify {
		t.Error("insecure=true without CA must skip verification")
	}

	c, err = NewKubeletClient(false, "")
	if err != nil {
		t.Fatal(err)
	}
	if tlsOf(c).InsecureSkipVerify {
		t.Error("insecure=false must verify")
	}

	c, err = NewKubeletClient(true, caPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg := tlsOf(c)
	if cfg.InsecureSkipVerify || cfg.RootCAs == nil {
		t.Errorf("CA file must enable verification with RootCAs: %+v", cfg)
	}

	if _, err = NewKubeletClient(true, badCA); err == nil {
		t.Error("expected error for invalid CA PEM")
	}
	if _, err = NewKubeletClient(true, filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Error("expected error for missing CA file")
	}
}

func TestParsePodListSkipsMalformedPod(t *testing.T) {
	raw := []byte(`{"items":[
	 {"metadata":{"uid":"good1"},"spec":{"containers":[{"resources":{"requests":{"cpu":"1","memory":"1Gi"}}}]}},
	 {"metadata":{"uid":"bad"},"spec":{"containers":[{"resources":{"requests":{"cpu":"abc"}}}]}},
	 {"metadata":{"uid":"good2"},"spec":{"containers":[{"resources":{"requests":{"cpu":"250m","memory":"500m"}}}]}}
	]}`)
	pods, err := parsePodList(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(pods) != 2 || pods[0].UID != "good1" || pods[1].UID != "good2" {
		t.Fatalf("unexpected pods: %+v", pods)
	}
	if pods[1].MemRequest != 0.5 {
		t.Errorf("milli memory = %v, want 0.5", pods[1].MemRequest)
	}
}

func TestKubeletClientPodsErrors(t *testing.T) {
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("big") != "" || strings.Contains(r.Header.Get("Authorization"), "big") {
			w.Header().Set("Content-Type", "application/json")
			chunk := strings.Repeat("a", 1<<20)
			for i := 0; i < 33; i++ {
				_, _ = w.Write([]byte(chunk))
			}
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer ts.Close()

	c := &KubeletClient{baseURL: ts.URL, token: "tok", http: ts.Client()}
	if _, err := c.Pods(context.Background()); err == nil || !strings.Contains(err.Error(), "401") {
		t.Errorf("expected 401 error, got %v", err)
	}
	c.token = "big"
	if _, err := c.Pods(context.Background()); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Errorf("expected oversize error, got %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.Pods(ctx); err == nil || !errors.Is(err, context.Canceled) {
		t.Errorf("expected wrapped context.Canceled, got %v", err)
	}
	c.tokenPath = filepath.Join(t.TempDir(), "missing")
	if _, err := c.Pods(context.Background()); err == nil {
		t.Error("expected error when token file missing")
	}
}

func TestKubeStoreStaleAfterFailures(t *testing.T) {
	ks := NewKubeStore()
	ks.Replace([]KubePodInfo{{UID: "pod-a", CPURequest: 1}})
	for i := 1; i < kubeStaleAfterFailures; i++ {
		if ks.RecordFailure() {
			t.Fatalf("dropped too early at failure %d", i)
		}
		if _, ok := ks.Get("pod-a"); !ok {
			t.Fatalf("snapshot lost at failure %d", i)
		}
	}
	if !ks.RecordFailure() {
		t.Error("expected snapshot dropped at threshold")
	}
	if _, ok := ks.Get("pod-a"); ok {
		t.Error("stale pod still served")
	}
	// A success resets the streak.
	ks.Replace([]KubePodInfo{{UID: "pod-b"}})
	if ks.RecordFailure() {
		t.Error("streak must reset after Replace")
	}
}
