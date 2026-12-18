package main

import (
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type claudeWindow struct {
	window   *QuotaWindow
	observed time.Time
}

type claudeQuota struct {
	index    string
	short    *QuotaWindow
	weekly   claudeWindow
	observed time.Time
}

// ClaudeStatusAccount is the per-account Claude reading exposed by /status.
// It is keyed by the opaque runtime auth index so no file name or email leaves the plugin.
type ClaudeStatusAccount struct {
	AuthIndex  string       `json:"auth_index"`
	ObservedAt time.Time    `json:"observed_at"`
	FiveHour   StatusWindow `json:"five_hour"`
	LongWindow StatusWindow `json:"long_window"`
}

type claudeQuotaCache struct {
	mu       sync.RWMutex
	accounts map[string]claudeQuota
}

func (cache *claudeQuotaCache) clear() {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	cache.accounts = nil
}

func readClaudeWindow(headers http.Header, period string, now time.Time) *QuotaWindow {
	prefix := "Anthropic-Ratelimit-Unified-" + period + "-"
	raw := strings.TrimSpace(headers.Get(prefix + "Reset"))
	reset, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		seconds, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return nil
		}
		reset = time.Unix(seconds, 0)
	}
	kind, limit := WindowWeekly, 7*24*time.Hour
	if period == "5h" {
		kind, limit = WindowFiveHour, 5*time.Hour
	}
	if !reset.After(now) || reset.After(now.Add(limit+time.Hour)) {
		return nil
	}
	rejected := strings.EqualFold(strings.TrimSpace(headers.Get(prefix+"Status")), "rejected")
	used, err := strconv.ParseFloat(strings.TrimSpace(headers.Get(prefix+"Utilization")), 64)
	if rejected {
		used = 1
	} else if err != nil || math.IsNaN(used) || used < 0 || used > 1 {
		return nil
	}
	percent := used * 100
	return &QuotaWindow{Kind: kind, UsedPercent: &percent, ResetAt: reset, Exhausted: used >= 1}
}

func (cache *claudeQuotaCache) observe(record pluginapi.UsageRecord, now time.Time) {
	if record.Provider != "claude" || record.AuthID == "" {
		return
	}
	short := readClaudeWindow(record.ResponseHeaders, "5h", now)
	weekly := readClaudeWindow(record.ResponseHeaders, "7d", now)
	if short == nil && weekly == nil {
		return
	}
	cache.update(record.AuthID, record.AuthIndex, short, weekly, now)
}

func (cache *claudeQuotaCache) update(id, index string, short, weekly *QuotaWindow, now time.Time) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.accounts == nil {
		cache.accounts = make(map[string]claudeQuota)
	}
	entry := cache.accounts[id]
	if index != "" {
		entry.index = index
	}
	entry.observed = now
	if short != nil {
		entry.short = short
	}
	if weekly != nil {
		entry.weekly = claudeWindow{weekly, now}
	}
	cache.accounts[id] = entry
}

// status returns readings for accounts with a known auth index, sorted by index.
// Windows whose reset time has passed are reported as missing rather than stale.
func (cache *claudeQuotaCache) status(now time.Time) []ClaudeStatusAccount {
	cache.mu.RLock()
	defer cache.mu.RUnlock()
	out := make([]ClaudeStatusAccount, 0, len(cache.accounts))
	for _, entry := range cache.accounts {
		if entry.index == "" {
			continue
		}
		out = append(out, ClaudeStatusAccount{
			AuthIndex:  entry.index,
			ObservedAt: entry.observed.UTC(),
			FiveHour:   statusWindow(currentWindow(entry.short, now), "5h"),
			LongWindow: statusWindow(currentWindow(entry.weekly.window, now), "7d"),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].AuthIndex < out[j].AuthIndex })
	return out
}

func currentWindow(window *QuotaWindow, now time.Time) *QuotaWindow {
	if window == nil || (!window.ResetAt.IsZero() && !window.ResetAt.After(now)) {
		return nil
	}
	return window
}

func (cache *claudeQuotaCache) pick(req pluginapi.SchedulerPickRequest, cfg Config, now time.Time) pluginapi.SchedulerPickResponse {
	var response pluginapi.SchedulerPickResponse
	if !cfg.HandleEnabled || !cfg.EnableUsageFeedback || len(req.Candidates) == 0 || (req.Provider != "" && req.Provider != "claude") {
		return response
	}
	for _, provider := range req.Providers {
		if provider != "claude" {
			return response
		}
	}
	cache.mu.RLock()
	defer cache.mu.RUnlock()
	var best string
	var priority int
	var pressure float64
	var reset time.Time
	var unknown bool
	top := req.Candidates[0].Priority
	for _, candidate := range req.Candidates {
		if candidate.Provider != "claude" || candidate.ID == "" {
			return pluginapi.SchedulerPickResponse{}
		}
		if candidate.Priority > top {
			top = candidate.Priority
		}
	}
	for _, candidate := range req.Candidates {
		if !cfg.ScheduleAcrossPriorities && candidate.Priority < top {
			response.ExcludeCandidates = append(response.ExcludeCandidates, candidate.ID)
			continue
		}
		entry := cache.accounts[candidate.ID]
		if windowExhausted(entry.short, now) || windowExhausted(entry.weekly.window, now) {
			response.ExcludeCandidates = append(response.ExcludeCandidates, candidate.ID)
			continue
		}
		week := entry.weekly.window
		if week == nil || !week.ResetAt.After(now) || now.Sub(entry.weekly.observed) >= cfg.StaleAfter {
			unknown = true
			continue
		}
		score := quotaPressure(AccountState{Quota: ParsedQuota{LongWindow: week}}, now)
		tie := week.ResetAt.Before(reset) || (week.ResetAt.Equal(reset) && candidate.ID < best)
		if best == "" || candidate.Priority > priority || (candidate.Priority == priority && (score > pressure || (score == pressure && tie))) {
			best, priority, pressure, reset = candidate.ID, candidate.Priority, score, week.ResetAt
		}
	}
	if len(response.ExcludeCandidates) == len(req.Candidates) {
		return pluginapi.SchedulerPickResponse{Handled: true, Reject: true, RejectHTTPStatus: 429, RejectCode: "quota_exhausted", RejectReason: "All eligible Claude accounts are at their shared quota limits"}
	}
	if unknown {
		return response
	}
	return pluginapi.SchedulerPickResponse{Handled: true, AuthID: best}
}
