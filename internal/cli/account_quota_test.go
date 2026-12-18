package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Mr-JoE1/cwm/internal/accounts"
	"github.com/Mr-JoE1/cwm/internal/config"
	"github.com/Mr-JoE1/cwm/internal/quota"
	"github.com/Mr-JoE1/cwm/internal/storage"
)

func quotaCLIEnv(t *testing.T, features func(*config.Config)) (home string, srvURL string) {
	t.Helper()
	home = t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CWM_HOME", filepath.Join(home, ".cwm"))
	l := storage.NewLayoutAt(filepath.Join(home, ".cwm"))
	cfg := config.Default()
	cfg.DefaultAccount = "personal"
	cfg.Accounts = []config.Account{{Name: "personal", Dir: filepath.Join(home, ".cwm", "accounts", "personal")}, {Name: "work", Dir: filepath.Join(home, ".cwm", "accounts", "work")}}
	if features != nil {
		features(cfg)
	}
	if err := config.Save(l.ConfigPath(), cfg); err != nil {
		t.Fatal(err)
	}
	return home, ""
}

func quotaServer(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/oauth/usage":
			// The default account (token "tok-personal") is nearly out.
			if r.Header.Get("Authorization") == "Bearer tok-personal" {
				fmt.Fprint(w, `{"five_hour":{"utilization":92,"resets_at":"2026-12-16T14:14:00Z"},"seven_day":{"utilization":41,"resets_at":"2026-12-20T09:00:00Z"}}`)
				return
			}
			fmt.Fprint(w, `{"five_hour":{"utilization":12,"resets_at":"2026-12-16T14:14:00Z"},"seven_day":{"utilization":20,"resets_at":"2026-12-20T09:00:00Z"},"extra_usage":{"is_enabled":true,"monthly_limit":50,"used_credits":12.4,"currency":"USD"}}`)
		case "/api/oauth/profile":
			fmt.Fprint(w, `{"organization":{"rate_limit_tier":"default_claude_max_5x"}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func writeQuotaCreds(t *testing.T, path, token string) {
	t.Helper()
	blob := fmt.Sprintf(`{"claudeAiOauth":{"accessToken":%q,"refreshToken":"r","expiresAt":%d,"subscriptionType":"max"}}`, token, time.Now().Add(time.Hour).UnixMilli())
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(blob), 0o600); err != nil {
		t.Fatal(err)
	}
}

func runQuota(t *testing.T, args ...string) (string, int) {
	t.Helper()
	var out, errOut bytes.Buffer
	e := &Env{Stdout: &out, Stderr: &errOut, Stdin: strings.NewReader("")}
	code := e.Run(append([]string{"account", "quota"}, args...))
	return out.String() + errOut.String(), code
}

func TestAccountQuotaOutput(t *testing.T) {
	home, _ := quotaCLIEnv(t, nil)
	writeQuotaCreds(t, filepath.Join(home, ".claude", ".credentials.json"), "tok-personal")
	writeQuotaCreds(t, filepath.Join(home, ".cwm", "accounts", "work", ".credentials.json"), "tok-work")

	oldF, oldNow := quotaFetcher, quotaNow
	t.Cleanup(func() { quotaFetcher, quotaNow = oldF, oldNow })
	quotaFetcher = quota.Fetcher{BaseURL: quotaServer(t), Store: accounts.FileStore{}}
	quotaNow = func() time.Time { return time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC) }

	out, code := runQuota(t)
	if code != ExitOK {
		t.Fatalf("exit %d: %s", code, out)
	}
	for _, want := range []string{
		"personal  (Max 5x)  checked ",
		"work  (Max 5x)  checked ",
		"5-hour          [#########-]   92%  resets in 2h 14m (",
		"Weekly          [####------]   41%  resets in 3d 21h (",
		"5-hour          [#---------]   12%",
		"extra usage: 12.40 / 50.00 USD",
		"tip: work has room (12% of 5-hour used) — switch: cwm account use work, or run beside it: cwm run --account work",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "tok-") {
		t.Errorf("output leaks a token:\n%s", out)
	}

	// One account by name.
	out, code = runQuota(t, "work", "--force")
	if code != ExitOK || strings.Contains(out, "personal") || !strings.Contains(out, "work  (Max 5x)") {
		t.Errorf("single: code %d\n%s", code, out)
	}

	// JSON: snake_case keys.
	out, code = runQuota(t, "--json", "--force")
	if code != ExitOK {
		t.Fatalf("json exit %d: %s", code, out)
	}
	var got []map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil || len(got) != 2 {
		t.Fatalf("json = %v, %s", err, out)
	}
	for _, k := range []string{"account", "plan", "status", "hint", "windows", "fetched_at", "retry_after_seconds"} {
		if k == "retry_after_seconds" {
			continue // omitted when zero
		}
		if _, ok := got[0][k]; !ok {
			t.Errorf("json missing key %q: %v", k, got[0])
		}
	}
	w := got[0]["windows"].([]any)[0].(map[string]any)
	for _, k := range []string{"key", "label", "used_percent", "resets_at", "period_hours"} {
		if _, ok := w[k]; !ok {
			t.Errorf("window json missing %q: %v", k, w)
		}
	}

	if _, code := runQuota(t, "ghost"); code != ExitError {
		t.Errorf("unknown account exit = %d", code)
	}
}

func TestAccountQuotaFailureLine(t *testing.T) {
	home, _ := quotaCLIEnv(t, nil)
	_ = home
	oldF := quotaFetcher
	t.Cleanup(func() { quotaFetcher = oldF })
	quotaFetcher = quota.Fetcher{BaseURL: quotaServer(t), Store: accounts.FileStore{}}
	out, code := runQuota(t, "work")
	if code != ExitOK || !strings.Contains(out, "  no_login: log in: cwm account login work") {
		t.Errorf("code %d\n%s", code, out)
	}
}

func TestAccountQuotaOffAndEmpty(t *testing.T) {
	quotaCLIEnv(t, func(c *config.Config) { c.Features.QuotaCheck = config.QuotaCheckOff })
	out, code := runQuota(t)
	if code != ExitOK || !strings.Contains(out, "quota check is off — turn it on: cwm config set features.quota_check manual") {
		t.Errorf("off: code %d\n%s", code, out)
	}
	quotaCLIEnv(t, func(c *config.Config) { c.Accounts, c.DefaultAccount = nil, "" })
	out, code = runQuota(t)
	if code != ExitOK || !strings.Contains(out, "no accounts yet — add one: cwm account add <name>") {
		t.Errorf("empty: code %d\n%s", code, out)
	}
}

func TestQuotaLongLabelKeepsColumn(t *testing.T) {
	now := time.Now()
	for _, label := range []string{"Weekly", "Newfangled window", "A very long window label indeed"} {
		line := windowLine(quota.Window{Label: label, HasPercent: true, UsedPercent: 50}, now)
		if i := len([]rune(line[:strings.Index(line, "[")])); i != 16 {
			t.Errorf("%q: bar starts at column %d, want 16\n%s", label, i, line)
		}
		if !strings.Contains(line, " [") {
			t.Errorf("%q: no gap before the bar\n%s", label, line)
		}
	}
	if line := windowLine(quota.Window{Label: "Newfangled window", HasPercent: true}, now); !strings.HasPrefix(line, "Newfangled win… ") {
		t.Errorf("long label not truncated with an ellipsis: %q", line)
	}
}

func TestQuotaBarAndDuration(t *testing.T) {
	for pct, want := range map[float64]string{0: "[----------]", 48: "[#####-----]", 100: "[##########]", 150: "[##########]", -3: "[----------]"} {
		if got := quotaBar(pct); got != want {
			t.Errorf("bar(%v) = %s, want %s", pct, got, want)
		}
	}
	for d, want := range map[time.Duration]string{-time.Hour: "now", 5 * time.Minute: "5m", 134 * time.Minute: "2h 14m", 99 * time.Hour: "4d 3h"} {
		if got := humanDuration(d); got != want {
			t.Errorf("duration(%v) = %s, want %s", d, got, want)
		}
	}
}
