package quota_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Mr-JoE1/cwm/internal/accounts"
	"github.com/Mr-JoE1/cwm/internal/cli"
	"github.com/Mr-JoE1/cwm/internal/config"
	"github.com/Mr-JoE1/cwm/internal/debugbundle"
	"github.com/Mr-JoE1/cwm/internal/quota"
	"github.com/Mr-JoE1/cwm/internal/storage"
)

const plantedToken = "sk-ant-oat01-PLANTEDTOKEN123"

var t0 = time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)

// env is a temp HOME with accounts "personal" (default, live login) and
// "work" (vault login).
type env struct {
	home string
	l    *storage.Layout
	cfg  *config.Config
}

func setup(t *testing.T) *env {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CWM_HOME", filepath.Join(home, ".cwm"))
	l := storage.NewLayoutAt(filepath.Join(home, ".cwm"))
	cfg := config.Default()
	cfg.DefaultAccount = "personal"
	cfg.Accounts = []config.Account{
		{Name: "personal", Dir: filepath.Join(home, ".cwm", "accounts", "personal")},
		{Name: "work", Dir: filepath.Join(home, ".cwm", "accounts", "work")},
	}
	if err := config.Save(l.ConfigPath(), cfg); err != nil {
		t.Fatal(err)
	}
	return &env{home: home, l: l, cfg: cfg}
}

func writeCreds(t *testing.T, path string, expires time.Time, sub string) {
	t.Helper()
	blob := fmt.Sprintf(`{"claudeAiOauth":{"accessToken":%q,"refreshToken":"sk-ant-ort01-REFRESH","expiresAt":%d,"scopes":["user:inference"],"subscriptionType":%q}}`,
		plantedToken, expires.UnixMilli(), sub)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(blob), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (e *env) login(t *testing.T, expires time.Time) {
	t.Helper()
	writeCreds(t, filepath.Join(e.home, ".claude", ".credentials.json"), expires, "max")
	writeCreds(t, filepath.Join(e.home, ".cwm", "accounts", "work", ".credentials.json"), expires, "pro")
}

const usageBody = `{"five_hour":{"utilization":48,"resets_at":"2026-12-16T14:14:00Z"},"seven_day":{"utilization":21.5,"resets_at":"2026-12-20T09:00:00Z"}}`

type server struct {
	*httptest.Server
	hits    atomic.Int32
	usage   func(w http.ResponseWriter, r *http.Request)
	profile string
}

func newServer(t *testing.T) *server {
	t.Helper()
	s := &server{profile: `{"organization":{"rate_limit_tier":"default_claude_max_5x"},"account":{"has_claude_max":true,"email":"you@example.com"}}`}
	s.usage = func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, usageBody) }
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.hits.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+plantedToken || r.Header.Get("anthropic-beta") != "oauth-2025-04-20" ||
			!strings.HasPrefix(r.Header.Get("User-Agent"), "claude-cli/") {
			http.Error(w, "bad headers", http.StatusBadRequest)
			return
		}
		switch r.URL.Path {
		case "/api/oauth/usage":
			s.usage(w, r)
		case "/api/oauth/profile":
			fmt.Fprint(w, s.profile)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func (e *env) fetcher(s *server) quota.Fetcher {
	return quota.Fetcher{BaseURL: s.URL, Store: accounts.FileStore{}, Now: func() time.Time { return t0 }}
}

// ---- ParseUsage ----

func byKey(ws []quota.Window, key string) (quota.Window, bool) {
	for _, w := range ws {
		if w.Key == key {
			return w, true
		}
	}
	return quota.Window{}, false
}

func TestParseUsageFull(t *testing.T) {
	body := `{
	 "five_hour":{"utilization":48,"resets_at":"2026-12-16T14:00:00Z"},
	 "seven_day":{"utilization":21,"resets_at":"2026-12-20T09:00:00Z"},
	 "seven_day_opus":{"utilization":5,"resets_at":null},
	 "seven_day_sonnet":{"utilization":7,"resets_at":"2026-12-20T09:00:00Z"},
	 "seven_day_oauth_apps":{"utilization":1,"resets_at":null},
	 "seven_day_cowork":{"utilization":2,"resets_at":null},
	 "iguana_necktie":{"utilization":30,"resets_at":"2026-12-17T00:00:00Z","limit_dollars":10,"used_dollars":3,"remaining_dollars":7},
	 "extra_usage":{"is_enabled":true,"monthly_limit":50,"used_credits":12.4,"utilization":24.8,"currency":"USD","disabled_reason":null,"user_disabled":false,"spend_limit_reached":false},
	 "limits":[{"kind":"weekly_scoped","percent":64,"resets_at":"2026-12-20T09:00:00Z","is_active":true,"scope":{"model":{"display_name":"Haiku"}}}],
	 "pool_x":{"limit_dollars":20,"used_dollars":5,"remaining_dollars":15,"utilization":25,"resets_at":"2026-12-30T00:00:00Z"}
	}`
	ws, extra, err := quota.ParseUsage([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"five_hour": "5-hour", "seven_day": "Weekly", "seven_day_opus": "Weekly Opus", "seven_day_sonnet": "Weekly Sonnet",
		"seven_day_oauth_apps": "Weekly OAuth apps", "seven_day_cowork": "Weekly Cowork", "iguana_necktie": "Session credits",
	}
	for k, label := range want {
		w, ok := byKey(ws, k)
		if !ok || w.Label != label {
			t.Errorf("%s: got %+v ok=%v, want label %q", k, w, ok, label)
		}
	}
	if w, _ := byKey(ws, "five_hour"); w.PeriodHours != 5 || w.UsedPercent != 48 || w.ResetsAt.IsZero() {
		t.Errorf("five_hour = %+v", w)
	}
	if w, _ := byKey(ws, "seven_day_opus"); w.PeriodHours != 168 || !w.ResetsAt.IsZero() {
		t.Errorf("opus = %+v", w)
	}
	if w, _ := byKey(ws, "iguana_necktie"); w.Dollars == nil || w.Dollars.Limit != 10 || w.Dollars.Remaining != 7 {
		t.Errorf("iguana dollars = %+v", w.Dollars)
	}
	if w, ok := byKey(ws, "pool_x"); !ok || w.Dollars == nil || w.Dollars.Used != 5 {
		t.Errorf("pool_x = %+v ok=%v", w, ok)
	}
	var haiku bool
	for _, w := range ws {
		if w.Label == "Weekly Haiku" && w.UsedPercent == 64 {
			haiku = true
		}
	}
	if !haiku {
		t.Errorf("limits[] window missing: %+v", ws)
	}
	if extra == nil || !extra.Enabled || extra.UsedCredits != 12.4 || extra.MonthlyLimit != 50 || extra.Currency != "USD" {
		t.Errorf("extra = %+v", extra)
	}
}

func TestParseUsageIguanaWeeklyModel(t *testing.T) {
	ws, _, err := quota.ParseUsage([]byte(`{"iguana_necktie":{"utilization":10,"resets_at":null}}`))
	if err != nil || len(ws) != 1 || ws[0].Label != "Weekly (model)" || ws[0].Dollars != nil {
		t.Fatalf("ws=%+v err=%v", ws, err)
	}
}

func TestParseUsageMinimalAndNulls(t *testing.T) {
	ws, extra, err := quota.ParseUsage([]byte(`{"five_hour":{"utilization":3,"resets_at":"2026-12-16T14:00:00Z"}}`))
	if err != nil || len(ws) != 1 || ws[0].Key != "five_hour" || extra != nil {
		t.Fatalf("minimal: ws=%+v extra=%v err=%v", ws, extra, err)
	}
	ws, extra, err = quota.ParseUsage([]byte(`{"five_hour":null,"seven_day":null,"extra_usage":null,"limits":null}`))
	if err != nil || len(ws) != 0 || extra != nil {
		t.Fatalf("nulls: ws=%+v extra=%v err=%v", ws, extra, err)
	}
	ws, _, err = quota.ParseUsage([]byte(`{"five_hour":{"utilization":null,"resets_at":null}}`))
	if err != nil || len(ws) != 0 {
		t.Fatalf("null utilization: ws=%+v err=%v", ws, err)
	}
}

func TestParseUsageUnknownKey(t *testing.T) {
	ws, _, err := quota.ParseUsage([]byte(`{"seven_day_foo":{"utilization":12,"resets_at":null},"mystery":{"nothing":1},"scalar":5}`))
	if err != nil || len(ws) != 1 {
		t.Fatalf("ws=%+v err=%v", ws, err)
	}
	if ws[0].Key != "seven_day_foo" || ws[0].Label != "Weekly foo" || ws[0].PeriodHours != 168 || ws[0].UsedPercent != 12 {
		t.Errorf("unknown = %+v", ws[0])
	}
}

func TestParseUsageGarbageSkipped(t *testing.T) {
	body := `{"five_hour":{"utilization":"lots","resets_at":"2026-12-16T14:00:00Z"},
	 "seven_day":{"utilization":10,"resets_at":12345},
	 "seven_day_opus":"nope","seven_day_sonnet":[1,2],
	 "extra_usage":"bad","limits":{"not":"an array"}}`
	ws, extra, err := quota.ParseUsage([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if len(ws) != 1 || ws[0].Key != "seven_day" || !ws[0].ResetsAt.IsZero() {
		t.Errorf("ws = %+v", ws)
	}
	if extra != nil {
		t.Errorf("extra = %+v", extra)
	}
}

func TestParseUsageNonObject(t *testing.T) {
	for _, b := range []string{`[]`, `"x"`, `12`, `null`, ``, `{`} {
		if _, _, err := quota.ParseUsage([]byte(b)); err == nil {
			t.Errorf("accepted %q", b)
		}
	}
}

// ---- ParsePlan ----

func TestParsePlan(t *testing.T) {
	for _, tt := range []struct{ name, body, want string }{
		{"team", `{"organization":{"organization_type":"claude_team","subscription_status":"active"},"account":{"has_claude_max":true}}`, "Team"},
		{"team inactive", `{"organization":{"organization_type":"claude_team","subscription_status":"canceled"},"account":{"has_claude_pro":true}}`, "Pro"},
		{"max20x", `{"organization":{"rate_limit_tier":"default_claude_max_20x"},"account":{"has_claude_max":true}}`, "Max 20x"},
		{"max5x", `{"organization":{"rate_limit_tier":"default_claude_max_5x"}}`, "Max 5x"},
		{"max flag", `{"organization":{"rate_limit_tier":"default_raven"},"account":{"has_claude_max":true}}`, "Max"},
		{"pro", `{"account":{"has_claude_max":false,"has_claude_pro":true}}`, "Pro"},
		{"free", `{"account":{"has_claude_max":false,"has_claude_pro":false}}`, "Free"},
		{"unknown", `{"account":{}}`, ""},
		{"only one false", `{"account":{"has_claude_max":false}}`, ""},
		{"garbage", `nope`, ""},
	} {
		if got := quota.ParsePlan([]byte(tt.body)); got != tt.want {
			t.Errorf("%s: got %q, want %q", tt.name, got, tt.want)
		}
	}
}

// ---- Fetch ----

func TestFetchOK(t *testing.T) {
	e := setup(t)
	e.login(t, t0.Add(time.Hour))
	s := newServer(t)
	for _, name := range []string{"personal", "work"} {
		r := e.fetcher(s).Fetch(context.Background(), e.l, e.cfg, name)
		if r.Status != quota.StatusOK || len(r.Windows) != 2 || r.Account != name {
			t.Fatalf("%s: %+v", name, r)
		}
		if r.Plan != "Max 5x" {
			t.Errorf("%s plan = %q", name, r.Plan)
		}
	}
}

func TestFetchPlanFallsBackToSubscriptionType(t *testing.T) {
	e := setup(t)
	e.login(t, t0.Add(time.Hour))
	s := newServer(t)
	s.profile = "" // 200 with an empty body
	r := e.fetcher(s).Fetch(context.Background(), e.l, e.cfg, "work")
	if r.Status != quota.StatusOK || r.Plan != "Pro" {
		t.Errorf("plan = %q status = %s", r.Plan, r.Status)
	}
}

func TestFetchExpiredMakesNoRequest(t *testing.T) {
	e := setup(t)
	e.login(t, t0.Add(-time.Minute))
	s := newServer(t)
	r := e.fetcher(s).Fetch(context.Background(), e.l, e.cfg, "work")
	if r.Status != quota.StatusExpired || !strings.Contains(r.Hint, "cwm run --account work") {
		t.Errorf("r = %+v", r)
	}
	if n := s.hits.Load(); n != 0 {
		t.Errorf("%d requests hit the server", n)
	}
}

func TestFetchAuthRateLimitedOfflineNoLoginError(t *testing.T) {
	e := setup(t)
	s := newServer(t)

	// no_login: no credentials anywhere.
	r := e.fetcher(s).Fetch(context.Background(), e.l, e.cfg, "work")
	if r.Status != quota.StatusNoLogin || r.Hint != "log in: cwm account login work" {
		t.Errorf("no_login: %+v", r)
	}
	if s.hits.Load() != 0 {
		t.Error("no_login hit the network")
	}

	e.login(t, t0.Add(time.Hour))
	f := e.fetcher(s)

	s.usage = func(w http.ResponseWriter, r *http.Request) { http.Error(w, "nope", http.StatusUnauthorized) }
	if r := f.Fetch(context.Background(), e.l, e.cfg, "work"); r.Status != quota.StatusAuth || !strings.Contains(r.Hint, "cwm run --account work") {
		t.Errorf("401: %+v", r)
	}
	s.usage = func(w http.ResponseWriter, r *http.Request) { http.Error(w, "nope", http.StatusForbidden) }
	if r := f.Fetch(context.Background(), e.l, e.cfg, "work"); r.Status != quota.StatusAuth {
		t.Errorf("403: %+v", r)
	}

	s.usage = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "42")
		http.Error(w, "slow down", http.StatusTooManyRequests)
	}
	if r := f.Fetch(context.Background(), e.l, e.cfg, "work"); r.Status != quota.StatusRateLimited || r.RetryAfter != 42*time.Second {
		t.Errorf("429: %+v", r)
	}
	s.usage = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", t0.Add(90*time.Second).UTC().Format(http.TimeFormat))
		http.Error(w, "slow down", http.StatusTooManyRequests)
	}
	if r := f.Fetch(context.Background(), e.l, e.cfg, "work"); r.Status != quota.StatusRateLimited || r.RetryAfter != 90*time.Second {
		t.Errorf("429 date: %+v", r)
	}

	s.usage = func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom "+r.Header.Get("Authorization"), 503)
	}
	r = f.Fetch(context.Background(), e.l, e.cfg, "work")
	if r.Status != quota.StatusError || !strings.Contains(r.Hint, "503") || strings.Contains(r.Hint, "boom") {
		t.Errorf("503: %+v", r)
	}

	s.usage = func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `[1,2]`) }
	if r := f.Fetch(context.Background(), e.l, e.cfg, "work"); r.Status != quota.StatusError {
		t.Errorf("bad payload: %+v", r)
	}

	s.Close()
	if r := f.Fetch(context.Background(), e.l, e.cfg, "work"); r.Status != quota.StatusOffline {
		t.Errorf("offline: %+v", r)
	}
}

func TestFetchTestEnvOverride(t *testing.T) {
	e := setup(t)
	e.login(t, t0.Add(time.Hour))
	s := newServer(t)
	f := quota.Fetcher{BaseURL: "http://127.0.0.1:1", Store: accounts.FileStore{}, Now: func() time.Time { return t0 }}
	t.Setenv("CWM_TEST_QUOTA_BASE_URL", s.URL)
	if r := f.Fetch(context.Background(), e.l, e.cfg, "work"); r.Status != quota.StatusOffline {
		t.Errorf("override without CWM_TEST=1 was honoured: %+v", r)
	}
	t.Setenv("CWM_TEST", "1")
	if r := f.Fetch(context.Background(), e.l, e.cfg, "work"); r.Status != quota.StatusOK {
		t.Errorf("override with CWM_TEST=1 ignored: %+v", r)
	}
}

// ---- 60 s floor ----

func TestRefreshFloor(t *testing.T) {
	e := setup(t)
	e.login(t, t0.Add(time.Hour))
	s := newServer(t)
	now := t0
	f := e.fetcher(s)
	f.Now = func() time.Time { return now }
	names := []string{"work"}

	if _, err := quota.Refresh(context.Background(), f, e.l, e.cfg, names, false); err != nil {
		t.Fatal(err)
	}
	first := s.hits.Load() // usage + profile
	if first != 2 {
		t.Fatalf("first refresh made %d requests", first)
	}
	now = t0.Add(30 * time.Second)
	res, err := quota.Refresh(context.Background(), f, e.l, e.cfg, names, false)
	if err != nil || s.hits.Load() != first {
		t.Fatalf("second refresh within 60s made %d new requests (err %v)", s.hits.Load()-first, err)
	}
	if len(res) != 1 || res[0].Status != quota.StatusOK || len(res[0].Windows) != 2 {
		t.Errorf("cached result = %+v", res)
	}
	if _, err := quota.Refresh(context.Background(), f, e.l, e.cfg, names, true); err != nil {
		t.Fatal(err)
	}
	if got := s.hits.Load() - first; got != 2 {
		t.Errorf("forced refresh made %d requests (want usage+profile = 2)", got)
	}
	now = t0.Add(5 * time.Minute)
	before := s.hits.Load()
	if _, err := quota.Refresh(context.Background(), f, e.l, e.cfg, names, false); err != nil {
		t.Fatal(err)
	}
	if s.hits.Load() == before {
		t.Error("refresh after the floor did not fetch")
	}
	if _, err := quota.Refresh(context.Background(), f, e.l, e.cfg, []string{"ghost"}, false); err == nil {
		t.Error("unknown account accepted")
	}
}

// ---- cache ----

func TestCacheMode0600(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix file modes are not meaningful on windows")
	}
	e := setup(t)
	e.login(t, t0.Add(time.Hour))
	s := newServer(t)
	if _, err := quota.Refresh(context.Background(), e.fetcher(s), e.l, e.cfg, []string{"work"}, true); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(quota.CachePath(e.l))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("cache mode = %v", fi.Mode().Perm())
	}
	if !strings.HasPrefix(quota.CachePath(e.l), filepath.Join(e.home, ".cwm", "state")) {
		t.Errorf("cache path = %s", quota.CachePath(e.l))
	}
	if c := quota.LoadCache(e.l); c.Accounts["work"].Status != quota.StatusOK {
		t.Errorf("round trip = %+v", c)
	}
}

// ---- no token leaks ----

func TestNoTokenLeaks(t *testing.T) {
	e := setup(t)
	s := newServer(t)
	t.Setenv("CWM_TEST", "1")
	t.Setenv("CWM_TEST_QUOTA_BASE_URL", s.URL)

	type scenario struct {
		name  string
		setup func()
	}
	echo := func(code int) func() {
		return func() {
			s.usage = func(w http.ResponseWriter, r *http.Request) {
				// A server that echoes the request headers back.
				http.Error(w, "echo "+r.Header.Get("Authorization"), code)
			}
		}
	}
	scenarios := []scenario{
		{"ok", func() { s.usage = func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, usageBody) } }},
		{"expired", func() { e.login(t, t0.Add(-time.Hour)) }},
		{"auth", func() { e.login(t, time.Now().Add(time.Hour)); echo(401)() }},
		{"rate_limited", echo(429)},
		{"error", echo(500)},
		{"offline", func() { s.Close() }},
		{"no_login", func() {
			_ = os.RemoveAll(filepath.Join(e.home, ".claude"))
			_ = os.RemoveAll(filepath.Join(e.home, ".cwm", "accounts"))
		}},
	}
	e.login(t, time.Now().Add(time.Hour))
	for _, sc := range scenarios {
		sc.setup()
		var human, js bytes.Buffer
		env := &cli.Env{Stdout: &human, Stderr: &human, Stdin: strings.NewReader("")}
		if code := env.Run([]string{"account", "quota", "--force"}); code != cli.ExitOK {
			t.Fatalf("%s: exit %d: %s", sc.name, code, human.String())
		}
		env = &cli.Env{Stdout: &js, Stderr: &js, Stdin: strings.NewReader("")}
		if code := env.Run([]string{"account", "quota", "--json", "--force"}); code != cli.ExitOK {
			t.Fatalf("%s json: exit %d: %s", sc.name, code, js.String())
		}
		cacheBytes, err := os.ReadFile(quota.CachePath(e.l))
		if err != nil {
			t.Fatalf("%s: %v", sc.name, err)
		}
		results := quota.LoadCache(e.l)
		resJSON, _ := json.Marshal(results)
		bundle := debugbundle.Build(debugbundle.Sources{Layout: e.l, From: "test", Now: func() time.Time { return t0 }})
		if !strings.Contains(bundle, "== quota ==") {
			t.Errorf("%s: no quota section in the bundle", sc.name)
		}
		for what, got := range map[string]string{
			"human": human.String(), "json": js.String(), "cache": string(cacheBytes),
			"result json": string(resJSON), "bundle": bundle,
		} {
			for _, secret := range []string{plantedToken, "PLANTEDTOKEN", "sk-ant-ort01", "REFRESH", "you@example.com"} {
				if strings.Contains(got, secret) {
					t.Errorf("%s/%s leaks %q", sc.name, what, secret)
				}
			}
		}
	}
}

func TestBundleQuotaSection(t *testing.T) {
	e := setup(t)
	e.login(t, t0.Add(time.Hour))
	s := newServer(t)
	if _, err := quota.Refresh(context.Background(), e.fetcher(s), e.l, e.cfg, []string{"personal", "work"}, true); err != nil {
		t.Fatal(err)
	}
	b := debugbundle.Build(debugbundle.Sources{Layout: e.l, From: "test", Now: func() time.Time { return t0 }})
	for _, want := range []string{"== quota ==", "work: ok, plan Max 5x, 5-hour 48%, weekly 22%, checked 2026-12-16T12:00:00Z"} {
		if !strings.Contains(b, want) {
			t.Errorf("bundle missing %q", want)
		}
	}
}

// ---- Suggest ----

func okResult(name string, five, week float64) quota.Result {
	return quota.Result{Account: name, Status: quota.StatusOK, Windows: []quota.Window{
		{Key: "five_hour", UsedPercent: five, HasPercent: true},
		{Key: "seven_day", UsedPercent: week, HasPercent: true},
	}}
}

func TestSuggest(t *testing.T) {
	got := quota.Suggest([]quota.Result{okResult("personal", 92, 41), okResult("work", 12, 20), okResult("spare", 30, 30)}, "personal")
	want := "work has room (12% of 5-hour used) — switch: cwm account use work, or run beside it: cwm run --account work"
	if got != want {
		t.Errorf("got %q", got)
	}
	// Weekly >= 90 on the default also triggers.
	if got := quota.Suggest([]quota.Result{okResult("personal", 10, 95), okResult("work", 12, 20)}, "personal"); got == "" {
		t.Error("weekly trigger did not fire")
	}
}

func TestSuggestDoesNotFire(t *testing.T) {
	for name, rs := range map[string][]quota.Result{
		"default has room":     {okResult("personal", 50, 89), okResult("work", 1, 1)},
		"other too busy":       {okResult("personal", 95, 41), okResult("work", 50, 20)},
		"other weekly busy":    {okResult("personal", 95, 41), okResult("work", 5, 60)},
		"other not ok":         {okResult("personal", 95, 41), {Account: "work", Status: quota.StatusExpired}},
		"default not ok":       {{Account: "personal", Status: quota.StatusAuth}, okResult("work", 1, 1)},
		"only the default":     {okResult("personal", 99, 99)},
		"no results":           nil,
		"default not in batch": {okResult("work", 1, 1)},
	} {
		if got := quota.Suggest(rs, "personal"); got != "" {
			t.Errorf("%s: got %q", name, got)
		}
	}
}
