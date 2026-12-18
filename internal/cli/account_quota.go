package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/Mr-JoE1/cwm/internal/config"
	"github.com/Mr-JoE1/cwm/internal/quota"
	"github.com/Mr-JoE1/cwm/internal/storage"
)

// quotaFetcher performs `cwm account quota` (D129); tests point its
// BaseURL at an httptest server.
var quotaFetcher = quota.Fetcher{}

// quotaNow is the clock the human output measures "resets in" against.
var quotaNow = time.Now

func (e *Env) accountQuota(l *storage.Layout, cfg *config.Config, pos []string, asJSON, force bool) error {
	if cfg.Features.QuotaCheck == config.QuotaCheckOff {
		fmt.Fprintln(e.Stdout, "quota check is off — turn it on: cwm config set features.quota_check manual")
		return nil
	}
	if len(cfg.Accounts) == 0 {
		fmt.Fprintln(e.Stdout, "no accounts yet — add one: cwm account add <name>")
		return nil
	}
	var names []string
	if len(pos) == 1 {
		if _, ok := cfg.Account(pos[0]); !ok {
			return fmt.Errorf("accounts: account %q not found", pos[0])
		}
		names = []string{pos[0]}
	} else {
		for _, a := range cfg.Accounts {
			names = append(names, a.Name)
		}
	}
	results, err := quota.Refresh(context.Background(), quotaFetcher, l, cfg, names, force)
	if err != nil && results == nil {
		return err
	}
	if asJSON {
		enc := json.NewEncoder(e.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(results)
	}
	renderQuota(e.Stdout, results, cfg.DefaultAccount, quotaNow())
	if err != nil {
		fmt.Fprintf(e.Stderr, "cwm: %v\n", err)
	}
	return nil
}

func renderQuota(w io.Writer, results []quota.Result, defaultAccount string, now time.Time) {
	for i, r := range results {
		if i > 0 {
			fmt.Fprintln(w)
		}
		head := r.Account
		if r.Plan != "" {
			head += "  (" + r.Plan + ")"
		}
		if !r.FetchedAt.IsZero() {
			head += "  checked " + r.FetchedAt.Local().Format("15:04")
		}
		fmt.Fprintln(w, head)
		if r.Status != quota.StatusOK {
			fmt.Fprintf(w, "  %s: %s\n", r.Status, r.Hint)
			continue
		}
		if len(r.Windows) == 0 {
			fmt.Fprintln(w, "  no usage windows reported")
		}
		for _, win := range r.Windows {
			fmt.Fprintln(w, "  "+windowLine(win, now))
		}
		if x := r.Extra; x != nil && x.Enabled {
			fmt.Fprintf(w, "  extra usage: %.2f / %.2f %s\n", x.UsedCredits, x.MonthlyLimit, x.Currency)
		}
	}
	if tip := quota.Suggest(results, defaultAccount); tip != "" {
		fmt.Fprintf(w, "\ntip: %s\n", tip)
	}
}

func windowLine(win quota.Window, now time.Time) string {
	var b strings.Builder
	label := win.Label
	if r := []rune(label); len(r) > 15 { // keep the 16-wide column; always leave a gap before the bar
		label = string(r[:14]) + "…"
	}
	fmt.Fprintf(&b, "%-16s", label)
	switch {
	case win.Dollars != nil:
		fmt.Fprintf(&b, "%s  %.2f / %.2f used", quotaBar(win.UsedPercent), win.Dollars.Used, win.Dollars.Limit)
	case win.HasPercent:
		fmt.Fprintf(&b, "%s  %3.0f%%", quotaBar(win.UsedPercent), win.UsedPercent)
	default:
		b.WriteString("(no percentage)")
	}
	if !win.ResetsAt.IsZero() {
		fmt.Fprintf(&b, "  resets in %s (%s)", humanDuration(win.ResetsAt.Sub(now)), win.ResetsAt.Local().Format("Mon 15:04"))
	}
	return b.String()
}

// quotaBar is a 10-cell ASCII bar: [#####-----].
func quotaBar(pct float64) string {
	n := int(pct/10 + 0.5)
	if n < 0 {
		n = 0
	}
	if n > 10 {
		n = 10
	}
	return "[" + strings.Repeat("#", n) + strings.Repeat("-", 10-n) + "]"
}

// humanDuration renders "2h 14m", "4d 3h" or "5m".
func humanDuration(d time.Duration) string {
	if d <= 0 {
		return "now"
	}
	mins := int(d.Round(time.Minute) / time.Minute)
	days, hours, m := mins/1440, mins%1440/60, mins%60
	switch {
	case days > 0:
		return fmt.Sprintf("%dd %dh", days, hours)
	case hours > 0:
		return fmt.Sprintf("%dh %dm", hours, m)
	}
	return fmt.Sprintf("%dm", m)
}
