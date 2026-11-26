package exporter

import (
	"strings"
	"testing"
)

func TestRedactCmdline(t *testing.T) {
	t.Parallel()
	const jwt = "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.abc"
	tests := []struct {
		name, in, want string
		extra          []string
	}{
		{"plain", "/usr/bin/runner --port 8080 --verbose", "/usr/bin/runner --port 8080 --verbose", nil},
		{"eq flag", "app --token=abc123", "app --token=[REDACTED]", nil},
		{"space flag", "app --password hunter2 --x", "app --password [REDACTED] --x", nil},
		{"space flag before flag", "app --password --x", "app --password --x", nil},
		{"short -p glued", "mysql -phunter2 db", "mysql -p[REDACTED] db", nil},
		{"short -p separate", "mysql -p hunter2 db", "mysql -p [REDACTED] db", nil},
		{"env style", "env API_KEY=abc run", "env API_KEY=[REDACTED] run", nil},
		{"bearer header", "curl -H Authorization: Bearer abc.def http://x", "curl -H Authorization: Bearer [REDACTED] http://x", nil},
		{"basic header", "curl Authorization: Basic dXNlcjpwdw== http://x", "curl Authorization: Basic [REDACTED] http://x", nil},
		{"glued authorization", "curl Authorization:xyz", "curl Authorization:[REDACTED]", nil},
		{"token prefix value", "app glpat-abcdefghij1234567890", "app [REDACTED]", nil},
		{"jwt positional", "app " + jwt, "app [REDACTED]", nil},
		{"value shaped under innocuous key", "app --name=glpat-abcdefghij1234567890", "app --name=[REDACTED]", nil},
		{"operator substring", "app --corp=zzz", "app --corp=[REDACTED]", []string{"corp"}},
		{"empty", "", "", nil},
		{"whitespace collapsed", "a   b\tc", "a b c", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := RedactCmdline(tt.in, tt.extra)
			if got != tt.want {
				t.Errorf("RedactCmdline(%q) = %q, want %q", tt.in, got, tt.want)
			}
			if again := RedactCmdline(got, tt.extra); again != got {
				t.Errorf("not idempotent: %q -> %q", got, again)
			}
		})
	}
}

func TestRedactCmdlineBlobAndBounds(t *testing.T) {
	t.Parallel()
	blob := `{"type":"service_account","private_key":"-----BEGIN"}`
	if got := RedactCmdline("app --cfg="+strings.ReplaceAll(blob, " ", "")+strings.Repeat("x", 300), nil); strings.Contains(got, "service_account") {
		t.Errorf("over-long JSON blob leaked: %q", got)
	}
	long := "app " + strings.Repeat("a", 5000)
	got := RedactCmdline(long, nil)
	if got != "app [TRUNCATED;len=5000]" {
		t.Errorf("over-long token = %q", got)
	}
	many := strings.Repeat("arg ", 5000)
	got = RedactCmdline(many, nil)
	if len(got) > maxEnvironBytes {
		t.Errorf("unbounded output: %d bytes", len(got))
	}
	if !strings.HasSuffix(got, cmdlineTruncSuffix) {
		t.Errorf("missing truncation suffix")
	}
	if again := RedactCmdline(got, nil); again != got {
		t.Errorf("truncated result not idempotent")
	}
}

func TestRedactCmdlineInvalidUTF8(t *testing.T) {
	t.Parallel()
	got := RedactCmdline("app \xff\xfe", nil)
	if !strings.Contains(got, "�") {
		t.Errorf("invalid UTF-8 not sanitized: %q", got)
	}
}

// TestRedactEnvironMatchesScrubEnviron pins that the JSON path and the label
// path cannot disagree on a shared corpus.
func TestRedactEnvironMatchesScrubEnviron(t *testing.T) {
	t.Parallel()
	pc := NewProcessCollector(NewHistoryStore())
	corpus := map[string]string{
		"USER":    "gitlab",
		"API_KEY": "abc",
		"GCP_SA":  `{"type":"service_account","private_key":"` + strings.Repeat("A", 300) + `"}`,
		"PEM":     "-----BEGIN KEY-----\n" + strings.Repeat("Q", 400),
		"TOK":     "glpat-abcdefghij1234567890",
		"SHORT":   "ok",
		"MARKED":  "[REDACTED]",
	}
	label, _ := pc.scrubEnviron(corpus)
	got := RedactEnviron(corpus, nil)
	for k, v := range got {
		if !strings.Contains(label, k+"="+v) {
			t.Errorf("label path disagrees on %s: json=%q label=%q", k, v, label)
		}
	}
	if len(got) != len(corpus) {
		t.Errorf("len = %d, want %d", len(got), len(corpus))
	}
	if strings.Contains(got["GCP_SA"], "service_account") || got["GCP_SA"] != environTruncMarker(corpus["GCP_SA"]) {
		t.Errorf("long value not replaced whole: %q", got["GCP_SA"])
	}
}

func TestRedactEnvironCapsVariableCount(t *testing.T) {
	t.Parallel()
	env := map[string]string{}
	for i := 0; i < maxEnvironVars+50; i++ {
		env["V"+strings.Repeat("0", 3)+string(rune('a'+i%26))+strings.Repeat("z", i/26)] = "x"
	}
	if got := RedactEnviron(env, nil); len(got) != maxEnvironVars {
		t.Errorf("len = %d, want %d", len(got), maxEnvironVars)
	}
	once := RedactEnviron(env, nil)
	twice := RedactEnviron(once, nil)
	if len(twice) != len(once) {
		t.Errorf("not idempotent")
	}
}
