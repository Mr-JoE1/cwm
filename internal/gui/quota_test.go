package gui

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Mr-JoE1/cwm/internal/accounts"
	"github.com/Mr-JoE1/cwm/internal/config"
	"github.com/Mr-JoE1/cwm/internal/quota"
	"github.com/Mr-JoE1/cwm/internal/storage"
)

const quotaPlanted = "sk-ant-oat01-PLANTEDTOKEN123"

// quotaFixture: two accounts (personal = default), planted logins, a fake
// Anthropic that counts requests.
func quotaFixture(t *testing.T, setting string) (*fixture, *atomic.Int32) {
	t.Helper()
	f := newFixture(t, okSync)
	l := storage.NewLayoutAt(f.root)
	cfg := config.Default()
	cfg.DefaultAccount = "personal"
	cfg.Features.QuotaCheck = setting
	cfg.Accounts = []config.Account{{Name: "personal", Dir: filepath.Join(f.root, "accounts", "personal")}, {Name: "work", Dir: filepath.Join(f.root, "accounts", "work")}}
	if err := config.Save(l.ConfigPath(), cfg); err != nil {
		t.Fatal(err)
	}
	home := os.Getenv("HOME")
	for p, tok := range map[string]string{
		filepath.Join(home, ".claude", ".credentials.json"):                       quotaPlanted,
		filepath.Join(f.root, "accounts", "work", ".credentials.json"):            "tok-work",
		filepath.Join(f.root, "accounts", "personal", ".credentials.json"):        quotaPlanted,
		filepath.Join(f.root, "workspace", ".credentials.json"):                   quotaPlanted,
		filepath.Join(f.root, "vault", "work", ".credentials.json"):               "tok-work",
		filepath.Join(f.root, "accounts", "work", ".claude", ".credentials.json"): "tok-work",
	} {
		blob := fmt.Sprintf(`{"claudeAiOauth":{"accessToken":%q,"refreshToken":"r","expiresAt":%d,"subscriptionType":"max"}}`, tok, time.Now().Add(time.Hour).UnixMilli())
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(blob), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var hits atomic.Int32
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Path {
		case "/api/oauth/usage":
			fmt.Fprint(w, `{"five_hour":{"utilization":48,"resets_at":"2026-12-16T14:14:00Z"},"seven_day":{"utilization":21,"resets_at":"2026-12-20T09:00:00Z"}}`)
		case "/api/oauth/profile":
			fmt.Fprint(w, `{"organization":{"rate_limit_tier":"default_claude_max_5x"}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(fake.Close)
	f.srv.opts.Quota = quota.Fetcher{BaseURL: fake.URL, Store: accounts.FileStore{}}
	return f, &hits
}

func (f *fixture) getQuota(t *testing.T) (quotaBody, string) {
	t.Helper()
	rec := f.do(t, "GET", "/api/quota", func(r *http.Request) { r.AddCookie(f.cookie()) })
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/quota = %d %s", rec.Code, rec.Body)
	}
	var b quotaBody
	decode(t, rec, &b)
	return b, rec.Body.String()
}

func TestQuotaGetReadsCacheOnly(t *testing.T) {
	f, hits := quotaFixture(t, "manual")
	if b, _ := f.getQuota(t); b.Setting != "manual" || len(b.Results) != 0 {
		t.Errorf("empty cache = %+v", b)
	}
	l := storage.NewLayoutAt(f.root)
	err := quota.SaveCache(l, quota.Cache{Accounts: map[string]quota.Result{
		"work": {Account: "work", Plan: "Max 20x", Status: quota.StatusOK, FetchedAt: time.Now(),
			Windows: []quota.Window{{Key: "five_hour", Label: "5-hour", UsedPercent: 12, HasPercent: true}}},
		"personal": {Account: "personal", Plan: "Pro", Status: quota.StatusOK, FetchedAt: time.Now(),
			Windows: []quota.Window{{Key: "five_hour", Label: "5-hour", UsedPercent: 95, HasPercent: true}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	b, body := f.getQuota(t)
	if len(b.Results) != 2 || b.Results[0].Account != "personal" || b.Results[1].Plan != "Max 20x" {
		t.Errorf("results = %+v", b.Results)
	}
	if !strings.Contains(b.Suggest, "work") {
		t.Errorf("suggest = %q", b.Suggest)
	}
	if hits.Load() != 0 {
		t.Errorf("GET made %d requests", hits.Load())
	}
	if strings.Contains(body, quotaPlanted) {
		t.Error("token in body")
	}
}

func TestQuotaRefresh(t *testing.T) {
	f, hits := quotaFixture(t, "manual")
	rec := f.post(t, "/api/quota/refresh", `{"account":"work"}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("refresh = %d %s", rec.Code, rec.Body)
	}
	var b quotaBody
	decode(t, rec, &b)
	if len(b.Results) != 1 || b.Results[0].Account != "work" || b.Results[0].Status != quota.StatusOK || b.Results[0].Plan != "Max 5x" {
		t.Errorf("results = %+v", b.Results)
	}
	if hits.Load() == 0 {
		t.Error("no request reached the fake server")
	}
	// Within the 60 s floor: no new request unless forced.
	n := hits.Load()
	f.post(t, "/api/quota/refresh", `{"account":"work"}`, nil)
	if hits.Load() != n {
		t.Errorf("floor ignored: %d -> %d", n, hits.Load())
	}
	f.post(t, "/api/quota/refresh", `{"account":"work","force":true}`, nil)
	if hits.Load() == n {
		t.Error("force did not refetch")
	}
	// All accounts, token never in any body, unknown account is a 404.
	rec = f.post(t, "/api/quota/refresh", `{}`, nil)
	decode(t, rec, &b)
	if len(b.Results) != 2 {
		t.Errorf("all = %+v", b.Results)
	}
	if rec := f.post(t, "/api/quota/refresh", `{"account":"ghost"}`, nil); rec.Code != http.StatusNotFound {
		t.Errorf("ghost = %d", rec.Code)
	}
	for _, body := range []string{rec.Body.String(), mustBody(t, f)} {
		if strings.Contains(body, quotaPlanted) || strings.Contains(body, "PLANTEDTOKEN") || strings.Contains(body, "tok-work") {
			t.Errorf("token leaked: %s", body)
		}
	}
	if rec := f.do(t, "POST", "/api/quota/refresh", nil); rec.Code == http.StatusOK {
		t.Error("unauthenticated refresh accepted")
	}
}

func mustBody(t *testing.T, f *fixture) string {
	t.Helper()
	_, body := f.getQuota(t)
	return body
}

func TestQuotaOffMakesNoRequest(t *testing.T) {
	f, hits := quotaFixture(t, "off")
	rec := f.post(t, "/api/quota/refresh", `{}`, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"setting":"off"`) || !strings.Contains(rec.Body.String(), `"results":[]`) {
		t.Errorf("off refresh = %d %s", rec.Code, rec.Body)
	}
	if b, _ := f.getQuota(t); b.Setting != "off" || len(b.Results) != 0 {
		t.Errorf("off get = %+v", b)
	}
	if hits.Load() != 0 {
		t.Errorf("%d requests while off", hits.Load())
	}
}

func TestQuotaAuto(t *testing.T) {
	f, hits := quotaFixture(t, "auto")
	f.srv.autoQuota()
	deadline := time.Now().Add(5 * time.Second)
	for hits.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if hits.Load() == 0 {
		t.Fatal("auto did not refresh")
	}
	l := storage.NewLayoutAt(f.root)
	for len(quota.LoadCache(l).Accounts) < 2 && time.Now().Before(deadline) { // the refresh saved its cache
		time.Sleep(20 * time.Millisecond)
	}
	n := hits.Load()
	f.srv.autoQuota() // inside the 15 min window: nothing
	time.Sleep(100 * time.Millisecond)
	if hits.Load() != n {
		t.Errorf("second auto call refreshed again")
	}
}
