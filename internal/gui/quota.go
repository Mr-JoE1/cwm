package gui

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/Mr-JoE1/cwm/internal/config"
	"github.com/Mr-JoE1/cwm/internal/quota"
)

// autoQuotaEvery is how often features.quota_check = auto refreshes.
const autoQuotaEvery = 15 * time.Minute

// quotaBody is GET /api/quota and POST /api/quota/refresh (D129). Results
// are quota.Result values: they never hold a token.
type quotaBody struct {
	Setting string         `json:"setting"`
	Results []quota.Result `json:"results"`
	Suggest string         `json:"suggest,omitempty"`
}

type quotaRefreshRequest struct {
	Account string `json:"account"`
	Force   bool   `json:"force"`
}

// quotaView answers from the cache only: no network.
func (s *Server) quotaView(cfg *config.Config) quotaBody {
	out := quotaBody{Setting: cfg.Features.QuotaCheck, Results: []quota.Result{}}
	if out.Setting == config.QuotaCheckOff {
		return out
	}
	cache := quota.LoadCache(s.opts.Layout)
	for _, a := range cfg.Accounts {
		if r, ok := cache.Accounts[a.Name]; ok {
			out.Results = append(out.Results, r)
		}
	}
	out.Suggest = quota.Suggest(out.Results, cfg.DefaultAccount)
	return out
}

func (s *Server) apiQuota(*http.Request) (any, int, error) {
	cfg, err := config.Load(s.opts.Layout.ConfigPath())
	if err != nil {
		return nil, http.StatusInternalServerError, err
	}
	return s.quotaView(cfg), http.StatusOK, nil
}

func (s *Server) apiQuotaRefresh(r *http.Request) (any, int, error) {
	var req quotaRefreshRequest
	if code, err := decodeBody(r, &req); err != nil {
		return nil, code, err
	}
	cfg, err := config.Load(s.opts.Layout.ConfigPath())
	if err != nil {
		return nil, http.StatusInternalServerError, err
	}
	if cfg.Features.QuotaCheck == config.QuotaCheckOff {
		return s.quotaView(cfg), http.StatusOK, nil
	}
	var names []string
	if req.Account != "" {
		if _, ok := cfg.Account(req.Account); !ok {
			return nil, http.StatusNotFound, fmt.Errorf("unknown account %q", req.Account)
		}
		names = []string{req.Account}
	} else {
		for _, a := range cfg.Accounts {
			names = append(names, a.Name)
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	s.quotaMu.Lock()
	_, err = quota.Refresh(ctx, s.opts.Quota, s.opts.Layout, cfg, names, req.Force)
	s.quotaMu.Unlock()
	if err != nil {
		return nil, http.StatusInternalServerError, err
	}
	return s.quotaView(cfg), http.StatusOK, nil
}

// autoQuota is called from the events poll tick: at most every 15 minutes,
// in a goroutine, only when features.quota_check = auto.
func (s *Server) autoQuota() {
	s.quotaAutoMu.Lock()
	due := time.Since(s.quotaAuto) >= autoQuotaEvery
	if due {
		s.quotaAuto = time.Now()
	}
	s.quotaAutoMu.Unlock()
	if !due {
		return
	}
	go func() {
		cfg, err := config.Load(s.opts.Layout.ConfigPath())
		if err != nil || cfg.Features.QuotaCheck != config.QuotaCheckAuto {
			return
		}
		names := make([]string, 0, len(cfg.Accounts))
		for _, a := range cfg.Accounts {
			names = append(names, a.Name)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		s.quotaMu.Lock()
		defer s.quotaMu.Unlock()
		_, _ = quota.Refresh(ctx, s.opts.Quota, s.opts.Layout, cfg, names, false)
	}()
}
