// Package quota checks the Claude plan usage ("quota") of each cwm account
// (D129).
//
// It talks only to api.anthropic.com, with the user's own login (the same
// server Claude Code already uses), never refreshes a token (a refresh
// rotates the refresh token and would fight accounts.Reconcile and the live
// login), and keeps a machine-local cache under ~/.cwm/state that never
// holds a token. The endpoint research is credited to CLIProxyAPI (MIT).
package quota

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Mr-JoE1/cwm/internal/accounts"
	"github.com/Mr-JoE1/cwm/internal/claudepaths"
	"github.com/Mr-JoE1/cwm/internal/config"
	"github.com/Mr-JoE1/cwm/internal/storage"
)

const (
	// DefaultBaseURL is the only host quota ever contacts.
	DefaultBaseURL = "https://api.anthropic.com"
	// fallbackVersion is the claude version sent in the User-Agent.
	fallbackVersion = "2.1.334"
	// MinInterval is the per-account floor between network fetches.
	MinInterval = 60 * time.Second

	maxBody = 1 << 20
)

// Window is one usage window (5-hour, weekly, ...).
type Window struct {
	Key         string    `json:"key"`
	Label       string    `json:"label"`
	UsedPercent float64   `json:"used_percent"`
	HasPercent  bool      `json:"has_percent"`
	ResetsAt    time.Time `json:"resets_at,omitzero"`
	PeriodHours int       `json:"period_hours"`
	Dollars     *Dollars  `json:"dollars,omitempty"`
}

// Dollars is a dollar-denominated pool.
type Dollars struct {
	Limit     float64 `json:"limit"`
	Used      float64 `json:"used"`
	Remaining float64 `json:"remaining"`
}

// Extra is the extra-usage (overage) state.
type Extra struct {
	Enabled           bool    `json:"enabled"`
	MonthlyLimit      float64 `json:"monthly_limit"`
	UsedCredits       float64 `json:"used_credits"`
	Utilization       float64 `json:"utilization"`
	Currency          string  `json:"currency"`
	SpendLimitReached bool    `json:"spend_limit_reached"`
}

// Status is the outcome of one account's check.
type Status string

const (
	StatusOK          Status = "ok"
	StatusExpired     Status = "expired"
	StatusAuth        Status = "auth"
	StatusRateLimited Status = "rate_limited"
	StatusOffline     Status = "offline"
	StatusNoLogin     Status = "no_login"
	StatusError       Status = "error"
)

// Result is one account's quota. It never contains a token: hints are built
// from fixed strings only.
type Result struct {
	Account    string        `json:"account"`
	Plan       string        `json:"plan"`
	Status     Status        `json:"status"`
	Hint       string        `json:"hint"`
	Windows    []Window      `json:"windows"`
	Extra      *Extra        `json:"extra,omitempty"`
	FetchedAt  time.Time     `json:"fetched_at,omitzero"`
	RetryAfter time.Duration `json:"-"`
}

type resultAlias Result

type resultWire struct {
	resultAlias
	RetryAfterSeconds int `json:"retry_after_seconds,omitempty"`
}

// MarshalJSON adds retry_after_seconds and keeps windows a JSON array.
func (r Result) MarshalJSON() ([]byte, error) {
	if r.Windows == nil {
		r.Windows = []Window{}
	}
	return json.Marshal(resultWire{resultAlias(r), int(r.RetryAfter / time.Second)})
}

// UnmarshalJSON is the inverse of MarshalJSON.
func (r *Result) UnmarshalJSON(b []byte) error {
	var w resultWire
	if err := json.Unmarshal(b, &w); err != nil {
		return err
	}
	*r = Result(w.resultAlias)
	r.RetryAfter = time.Duration(w.RetryAfterSeconds) * time.Second
	return nil
}

// Fetcher fetches one account's quota. The zero value is ready to use.
type Fetcher struct {
	// BaseURL defaults to https://api.anthropic.com. Test-only: when env
	// CWM_TEST_QUOTA_BASE_URL is set AND CWM_TEST=1, it replaces BaseURL.
	BaseURL string
	// Client defaults to a 15 s timeout client that never follows redirects.
	Client *http.Client
	Now    func() time.Time
	// Store reads credentials; nil = accounts.DefaultStore().
	Store accounts.CredStore
	// UserAgent defaults to "claude-cli/<ver> (external, cli)".
	UserAgent string
}

func (f Fetcher) now() time.Time {
	if f.Now != nil {
		return f.Now()
	}
	return time.Now()
}

func (f Fetcher) base() string {
	b := f.BaseURL
	if v := os.Getenv("CWM_TEST_QUOTA_BASE_URL"); v != "" && os.Getenv("CWM_TEST") == "1" {
		b = v
	}
	if b == "" {
		b = DefaultBaseURL
	}
	return strings.TrimRight(b, "/")
}

func (f Fetcher) client() *http.Client {
	if f.Client != nil {
		return f.Client
	}
	return &http.Client{
		Timeout: 15 * time.Second,
		// A redirect could carry the bearer token elsewhere.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func (f Fetcher) userAgent() string {
	if f.UserAgent != "" {
		return f.UserAgent
	}
	return "claude-cli/" + fallbackVersion + " (external, cli)"
}

func (f Fetcher) store() accounts.CredStore {
	if f.Store != nil {
		return f.Store
	}
	return accounts.DefaultStore()
}

func refreshHint(name string) string {
	return "start claude once with this account (cwm run --account " + name + ") to refresh its login"
}

// credBlob is the only part of a credentials blob quota reads. The refresh
// token is deliberately not declared, so it is never even unmarshalled.
type credBlob struct {
	OAuth struct {
		AccessToken      string `json:"accessToken"`
		ExpiresAt        int64  `json:"expiresAt"`
		SubscriptionType string `json:"subscriptionType"`
	} `json:"claudeAiOauth"`
}

func capitalise(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

type httpAnswer struct {
	code       int
	body       []byte
	retryAfter time.Duration
	err        error
}

func (f Fetcher) get(ctx context.Context, path, token string) httpAnswer {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.base()+path, nil)
	if err != nil {
		return httpAnswer{err: errors.New("bad request")}
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("anthropic-beta", "oauth-2025-04-20")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", f.userAgent())
	resp, err := f.client().Do(req)
	if err != nil {
		// Never wrap err: it is only used to say "offline".
		return httpAnswer{err: errors.New("network")}
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	return httpAnswer{code: resp.StatusCode, body: body, retryAfter: parseRetryAfter(resp.Header.Get("Retry-After"), f.now())}
}

func parseRetryAfter(v string, now time.Time) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if n, err := strconv.Atoi(v); err == nil {
		if n < 0 {
			return 0
		}
		return time.Duration(n) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := t.Sub(now); d > 0 {
			return d
		}
	}
	return 0
}

// Fetch checks one account. It reads the account's login from the vault
// (the live login for the default account), never refreshes it and never
// returns the token in any string.
func (f Fetcher) Fetch(ctx context.Context, l *storage.Layout, cfg *config.Config, account string) Result {
	res := Result{Account: account, FetchedAt: f.now(), Windows: []Window{}}
	store := f.store()

	var p claudepaths.Paths
	var err error
	if cfg != nil && cfg.DefaultAccount == account {
		// Make the newest copy of the default login win; the error only
		// means the copies could not be compared.
		_, _ = accounts.Reconcile(l, cfg, store)
		p, err = claudepaths.Live(l, cfg.EffectiveMode(), "", "")
	} else {
		mode := config.ModeCapture
		if cfg != nil {
			mode = cfg.EffectiveMode()
		}
		p, err = accounts.VaultPaths(l, mode, account)
	}
	if err != nil {
		res.Status, res.Hint = StatusError, "could not locate this account's login"
		return res
	}
	data, err := store.Read(p)
	if err != nil {
		res.Status = StatusNoLogin
		res.Hint = "log in: cwm account login " + account
		if !errors.Is(err, accounts.ErrNoCredentials) {
			res.Status, res.Hint = StatusError, "could not read this account's login"
		}
		return res
	}
	var blob credBlob
	if json.Unmarshal(data, &blob) != nil || blob.OAuth.AccessToken == "" {
		res.Status, res.Hint = StatusNoLogin, "log in: cwm account login "+account
		return res
	}
	token := blob.OAuth.AccessToken
	fallbackPlan := capitalise(blob.OAuth.SubscriptionType)
	res.Plan = fallbackPlan

	if exp := blob.OAuth.ExpiresAt; exp > 0 && exp < f.now().UnixMilli() {
		res.Status, res.Hint = StatusExpired, refreshHint(account)
		return res
	}

	var usage, profile httpAnswer
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); usage = f.get(ctx, "/api/oauth/usage", token) }()
	go func() { defer wg.Done(); profile = f.get(ctx, "/api/oauth/profile", token) }()
	wg.Wait()

	switch {
	case usage.err != nil:
		res.Status, res.Hint = StatusOffline, "could not reach api.anthropic.com — check your connection"
		return res
	case usage.code == http.StatusUnauthorized || usage.code == http.StatusForbidden:
		res.Status, res.Hint = StatusAuth, refreshHint(account)
		return res
	case usage.code == http.StatusTooManyRequests:
		res.Status, res.RetryAfter = StatusRateLimited, usage.retryAfter
		res.Hint = "rate limited by the server — try again later"
		if s := int(usage.retryAfter / time.Second); s > 0 {
			res.Hint = "rate limited by the server — try again in " + strconv.Itoa(s) + "s"
		}
		return res
	case usage.code < 200 || usage.code > 299:
		res.Status, res.Hint = StatusError, "the server answered HTTP "+strconv.Itoa(usage.code)
		return res
	}
	windows, extra, err := ParseUsage(usage.body)
	if err != nil {
		res.Status, res.Hint = StatusError, "unexpected answer from the usage endpoint"
		return res
	}
	res.Status, res.Windows, res.Extra = StatusOK, windows, extra
	if profile.err == nil && profile.code >= 200 && profile.code <= 299 {
		if plan := ParsePlan(profile.body); plan != "" {
			res.Plan = plan
		}
	}
	return res
}

// ---- parsing ----

var knownWindows = []struct {
	key, label string
}{
	{"five_hour", "5-hour"},
	{"seven_day", "Weekly"},
	{"seven_day_opus", "Weekly Opus"},
	{"seven_day_sonnet", "Weekly Sonnet"},
	{"seven_day_oauth_apps", "Weekly OAuth apps"},
	{"seven_day_cowork", "Weekly Cowork"},
	{"iguana_necktie", "Weekly (model)"},
}

func periodHours(key string) int {
	if strings.HasPrefix(key, "five_hour") {
		return 5
	}
	return 24 * 7
}

// humanise turns an unknown window key into a label.
func humanise(key string) string {
	switch {
	case strings.HasPrefix(key, "seven_day_"):
		return "Weekly " + strings.ReplaceAll(strings.TrimPrefix(key, "seven_day_"), "_", " ")
	case key == "seven_day":
		return "Weekly"
	case strings.HasPrefix(key, "five_hour_"):
		return "5-hour " + strings.ReplaceAll(strings.TrimPrefix(key, "five_hour_"), "_", " ")
	}
	return capitalise(strings.ReplaceAll(key, "_", " "))
}

func rawNum(m map[string]json.RawMessage, k string) (float64, bool) {
	raw, ok := m[k]
	if !ok {
		return 0, false
	}
	var n float64
	if json.Unmarshal(raw, &n) != nil {
		return 0, false
	}
	return n, true
}

func rawStr(m map[string]json.RawMessage, k string) string {
	var s string
	if raw, ok := m[k]; ok && json.Unmarshal(raw, &s) == nil {
		return s
	}
	return ""
}

func rawBool(m map[string]json.RawMessage, k string) bool {
	var b bool
	if raw, ok := m[k]; ok && json.Unmarshal(raw, &b) == nil {
		return b
	}
	return false
}

func parseTime(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

func isNull(raw json.RawMessage) bool { return strings.TrimSpace(string(raw)) == "null" }

// parseWindow reads one {"utilization":…, "resets_at":…} object. ok is
// false when the value is not an object or its utilization has a wrong
// type (a missing or null utilization is allowed when resets_at is valid).
func parseWindow(key, label string, raw json.RawMessage) (Window, bool) {
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil || obj == nil {
		return Window{}, false
	}
	w := Window{Key: key, Label: label, PeriodHours: periodHours(key)}
	w.ResetsAt = parseTime(rawStr(obj, "resets_at"))
	if u, present := obj["utilization"]; present && !isNull(u) {
		n, ok := rawNum(obj, "utilization")
		if !ok {
			return Window{}, false
		}
		w.UsedPercent, w.HasPercent = n, true
	} else if w.ResetsAt.IsZero() {
		return Window{}, false
	}
	_, hasLimit := obj["limit_dollars"]
	_, hasUsed := obj["used_dollars"]
	_, hasRem := obj["remaining_dollars"]
	_, hasUtil := obj["utilization"]
	_, hasReset := obj["resets_at"]
	if hasLimit && hasUsed && hasRem && hasUtil && hasReset {
		lim, ok1 := rawNum(obj, "limit_dollars")
		used, ok2 := rawNum(obj, "used_dollars")
		rem, ok3 := rawNum(obj, "remaining_dollars")
		if ok1 && ok2 && ok3 {
			w.Dollars = &Dollars{Limit: lim, Used: used, Remaining: rem}
		}
	}
	return w, true
}

// ParseUsage reads a usage payload tolerantly: a field of the wrong type
// is skipped, never fatal. It fails only when body is not a JSON object.
func ParseUsage(body []byte) ([]Window, *Extra, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil || top == nil {
		return nil, nil, errors.New("quota: usage payload is not a JSON object")
	}
	windows := []Window{}
	seen := map[string]bool{}
	add := func(key, label string) {
		raw, ok := top[key]
		if !ok || isNull(raw) {
			return
		}
		w, ok := parseWindow(key, label, raw)
		if !ok {
			return
		}
		if key == "iguana_necktie" && w.Dollars != nil {
			w.Label = "Session credits"
		}
		windows = append(windows, w)
		seen[key] = true
	}
	for _, k := range knownWindows {
		add(k.key, k.label)
	}
	var rest []string
	for k := range top {
		if !seen[k] && k != "extra_usage" && k != "limits" {
			rest = append(rest, k)
		}
	}
	sort.Strings(rest)
	for _, k := range rest {
		known := false
		for _, kw := range knownWindows {
			if kw.key == k {
				known = true
			}
		}
		if known {
			continue // already tried above and skipped
		}
		var obj map[string]json.RawMessage
		if json.Unmarshal(top[k], &obj) != nil || obj == nil {
			continue
		}
		if _, ok := obj["utilization"]; !ok {
			continue
		}
		add(k, humanise(k))
	}

	// limits[]: model-scoped weekly entries, skipped when the same label
	// already came from a named window.
	var limits []json.RawMessage
	if raw, ok := top["limits"]; ok && json.Unmarshal(raw, &limits) == nil {
		labels := map[string]bool{}
		for _, w := range windows {
			labels[w.Label] = true
		}
		for _, lr := range limits {
			var obj map[string]json.RawMessage
			if json.Unmarshal(lr, &obj) != nil || obj == nil {
				continue
			}
			if rawStr(obj, "kind") != "weekly_scoped" {
				continue
			}
			if act, ok := obj["is_active"]; ok && !isNull(act) && !rawBool(obj, "is_active") {
				continue
			}
			pct, ok := rawNum(obj, "percent")
			if !ok {
				continue
			}
			name := ""
			var scope struct {
				Model struct {
					DisplayName string `json:"display_name"`
				} `json:"model"`
			}
			if sr, ok := obj["scope"]; ok && json.Unmarshal(sr, &scope) == nil {
				name = strings.TrimSpace(scope.Model.DisplayName)
			}
			label := "Weekly"
			if name != "" {
				label = "Weekly " + name
			}
			if labels[label] {
				continue
			}
			labels[label] = true
			windows = append(windows, Window{
				Key: "limit_" + strings.ToLower(strings.ReplaceAll(label, " ", "_")), Label: label,
				UsedPercent: pct, HasPercent: true, ResetsAt: parseTime(rawStr(obj, "resets_at")), PeriodHours: 24 * 7,
			})
		}
	}

	var extra *Extra
	if raw, ok := top["extra_usage"]; ok && !isNull(raw) {
		var obj map[string]json.RawMessage
		if json.Unmarshal(raw, &obj) == nil && obj != nil {
			e := &Extra{Enabled: rawBool(obj, "is_enabled"), Currency: rawStr(obj, "currency"), SpendLimitReached: rawBool(obj, "spend_limit_reached")}
			e.MonthlyLimit, _ = rawNum(obj, "monthly_limit")
			e.UsedCredits, _ = rawNum(obj, "used_credits")
			e.Utilization, _ = rawNum(obj, "utilization")
			extra = e
		}
	}
	return windows, extra, nil
}

// profileFields is the only part of the profile answer quota decodes: no
// e-mail, name or uuid is ever unmarshalled.
type profileFields struct {
	Organization struct {
		Type   string `json:"organization_type"`
		Status string `json:"subscription_status"`
		Tier   string `json:"rate_limit_tier"`
	} `json:"organization"`
	Account struct {
		HasMax *bool `json:"has_claude_max"`
		HasPro *bool `json:"has_claude_pro"`
	} `json:"account"`
}

// ParsePlan names the plan a profile answer describes ("" = unknown).
func ParsePlan(profileBody []byte) string {
	var p profileFields
	if json.Unmarshal(profileBody, &p) != nil {
		return ""
	}
	o, a := p.Organization, p.Account
	switch {
	case o.Type == "claude_team" && o.Status == "active":
		return "Team"
	case strings.HasSuffix(o.Tier, "claude_max_20x"):
		return "Max 20x"
	case strings.HasSuffix(o.Tier, "claude_max_5x"):
		return "Max 5x"
	case a.HasMax != nil && *a.HasMax:
		return "Max"
	case a.HasPro != nil && *a.HasPro:
		return "Pro"
	case a.HasMax != nil && a.HasPro != nil && !*a.HasMax && !*a.HasPro:
		return "Free"
	}
	return ""
}

// ---- cache ----

// Cache is ~/.cwm/state/quota.json: machine-local, never synced, 0600, and
// never holding a token.
type Cache struct {
	Accounts map[string]Result `json:"accounts"`
}

// CachePath is where the cache lives.
func CachePath(l *storage.Layout) string { return filepath.Join(l.StateDir(), "quota.json") }

// LoadCache reads the cache; a missing or damaged file is an empty cache.
func LoadCache(l *storage.Layout) Cache {
	c := Cache{Accounts: map[string]Result{}}
	data, err := os.ReadFile(CachePath(l))
	if err != nil {
		return c
	}
	var got Cache
	if json.Unmarshal(data, &got) != nil || got.Accounts == nil {
		return c
	}
	return got
}

// SaveCache writes the cache atomically with mode 0600.
func SaveCache(l *storage.Layout, c Cache) error {
	if c.Accounts == nil {
		c.Accounts = map[string]Result{}
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(l.StateDir(), 0o700); err != nil {
		return fmt.Errorf("quota: create state dir: %w", err)
	}
	if err := storage.WriteFileAtomic(CachePath(l), append(data, '\n'), 0o600); err != nil {
		return fmt.Errorf("quota: save cache: %w", err)
	}
	return nil
}

// floorHolds reports whether a cached answer is too young to ask again.
// Statuses decided without the network (expired, no login) are always
// rechecked: it is free, and the user may just have logged in.
func floorHolds(r Result, now time.Time) bool {
	switch r.Status {
	case StatusExpired, StatusNoLogin, "":
		return false
	}
	wait := MinInterval
	if r.Status == StatusRateLimited && r.RetryAfter > wait {
		wait = r.RetryAfter
	}
	age := now.Sub(r.FetchedAt)
	return age >= 0 && age < wait
}

// Refresh fetches names (all in cfg's accounts) concurrently, honouring the
// 60 s per-account floor unless force, and saves the cache. The results are
// in names' order; a cache-save failure is returned with them.
func Refresh(ctx context.Context, f Fetcher, l *storage.Layout, cfg *config.Config, names []string, force bool) ([]Result, error) {
	for _, n := range names {
		if _, ok := cfg.Account(n); !ok {
			return nil, fmt.Errorf("quota: account %q not found", n)
		}
	}
	now := f.now()
	cache := LoadCache(l)
	results := make([]Result, len(names))
	var wg sync.WaitGroup
	for i, n := range names {
		if old, ok := cache.Accounts[n]; ok && !force && floorHolds(old, now) {
			results[i] = old
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = f.Fetch(ctx, l, cfg, n)
		}()
	}
	wg.Wait()
	for i, n := range names {
		cache.Accounts[n] = results[i]
	}
	for n := range cache.Accounts {
		if _, ok := cfg.Account(n); !ok {
			delete(cache.Accounts, n)
		}
	}
	return results, SaveCache(l, cache)
}

// ---- suggestion ----

func window(r Result, key string) (Window, bool) {
	for _, w := range r.Windows {
		if w.Key == key && w.HasPercent {
			return w, true
		}
	}
	return Window{}, false
}

// peak is the larger of the five_hour and seven_day percentages.
func peak(r Result) (float64, bool) {
	best, any := 0.0, false
	for _, k := range []string{"five_hour", "seven_day"} {
		if w, ok := window(r, k); ok {
			any = true
			if w.UsedPercent > best {
				best = w.UsedPercent
			}
		}
	}
	return best, any
}

// Suggest returns the switch suggestion when the default account is nearly
// out (five_hour or seven_day >= 90%) and another of the user's accounts
// has room (the lowest peak, under 50%), else "".
func Suggest(results []Result, defaultAccount string) string {
	var def *Result
	for i := range results {
		if results[i].Account == defaultAccount && results[i].Status == StatusOK {
			def = &results[i]
		}
	}
	if def == nil {
		return ""
	}
	if p, ok := peak(*def); !ok || p < 90 {
		return ""
	}
	var best *Result
	bestPeak := 50.0
	for i := range results {
		r := &results[i]
		if r.Account == defaultAccount || r.Status != StatusOK {
			continue
		}
		if p, ok := peak(*r); ok && p < bestPeak {
			best, bestPeak = r, p
		}
	}
	if best == nil {
		return ""
	}
	what, pct := "5-hour", bestPeak
	if w, ok := window(*best, "five_hour"); ok {
		pct = w.UsedPercent
	} else if w, ok := window(*best, "seven_day"); ok {
		what, pct = "weekly", w.UsedPercent
	}
	return fmt.Sprintf("%s has room (%.0f%% of %s used) — switch: cwm account use %s, or run beside it: cwm run --account %s",
		best.Account, pct, what, best.Account, best.Account)
}
