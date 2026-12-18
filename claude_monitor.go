package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const claudeUsageURL = "https://api.anthropic.com/api/oauth/usage"

var claudeMonitor claudePoller

type claudePollStatus struct {
	Checked         time.Time `json:"checked_at"`
	Eligible        int       `json:"eligible"`
	Updated         int       `json:"updated"`
	Failed          int       `json:"failed"`
	InventoryFailed bool      `json:"inventory_failed"`
}

type claudePoller struct {
	lifecycle sync.Mutex
	cancel    context.CancelFunc
	done      chan struct{}
	mu        sync.RWMutex
	last      *claudePollStatus
}

func (poller *claudePoller) snapshot() *claudePollStatus {
	poller.mu.RLock()
	defer poller.mu.RUnlock()
	return poller.last
}

func (poller *claudePoller) stop() {
	poller.lifecycle.Lock()
	defer poller.lifecycle.Unlock()
	if poller.cancel != nil {
		poller.cancel()
		<-poller.done
		poller.cancel = nil
	}
	poller.mu.Lock()
	poller.last = nil
	poller.mu.Unlock()
}

func (poller *claudePoller) start(host HostClient, state *PluginState, cache *claudeQuotaCache) {
	poller.lifecycle.Lock()
	defer poller.lifecycle.Unlock()
	if poller.cancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	poller.cancel = cancel
	poller.done = make(chan struct{})
	go func() {
		defer close(poller.done)
		for {
			cfg := state.Config()
			if cfg.HandleEnabled && cfg.EnableUsageFeedback && cfg.ClaudeBackground {
				status := pollClaude(ctx, host, cache, time.Now())
				poller.mu.Lock()
				poller.last = &status
				poller.mu.Unlock()
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(max(time.Minute, cfg.QuotaRefreshInterval)):
			}
		}
	}()
}

type claudeUsageWindow struct {
	Used    *float64  `json:"utilization"`
	Precise *float64  `json:"utilization_precise"`
	Reset   time.Time `json:"resets_at"`
}

func (window claudeUsageWindow) parse(kind WindowKind, now time.Time) *QuotaWindow {
	used := window.Precise
	if used == nil {
		used = window.Used
	}
	limit := 7 * 24 * time.Hour
	if kind == WindowFiveHour {
		limit = 5 * time.Hour
	}
	if used == nil || *used < 0 || *used > 100 || !window.Reset.After(now) || window.Reset.After(now.Add(limit+time.Hour)) {
		return nil
	}
	return &QuotaWindow{Kind: kind, UsedPercent: used, ResetAt: window.Reset, Exhausted: *used >= 100}
}

func pollClaude(ctx context.Context, host HostClient, cache *claudeQuotaCache, now time.Time) claudePollStatus {
	status := claudePollStatus{Checked: now.UTC()}
	files, err := host.ListAuths()
	if err != nil {
		status.InventoryFailed = true
		return status
	}
	for _, file := range files {
		if ctx.Err() != nil {
			break
		}
		if file.Provider != "claude" || file.Disabled || file.RuntimeOnly || file.AuthIndex == "" || file.ID == "" || file.NextRetryAfter.After(now) {
			continue
		}
		status.Eligible++
		if refreshClaude(ctx, host, cache, file, now) {
			status.Updated++
		} else {
			status.Failed++
		}
	}
	return status
}

func refreshClaude(ctx context.Context, host HostClient, cache *claudeQuotaCache, file pluginapi.HostAuthFileEntry, now time.Time) bool {
	auth, err := host.GetAuth(file.AuthIndex)
	if err != nil || auth.AuthIndex != file.AuthIndex || (file.Name != "" && file.Name != auth.Name) {
		return false
	}
	var credential struct {
		Type      string `json:"type"`
		Access    string `json:"access_token"`
		TokenData struct {
			Access string `json:"access_token"`
		} `json:"token_data"`
	}
	if json.Unmarshal(auth.JSON, &credential) != nil || credential.Type != "claude" {
		return false
	}
	token := strings.TrimSpace(credential.Access)
	if token == "" {
		token = strings.TrimSpace(credential.TokenData.Access)
	}
	if token == "" || ctx.Err() != nil {
		return false
	}
	response, err := host.Do(pluginapi.HTTPRequest{Method: http.MethodGet, URL: claudeUsageURL, Headers: http.Header{
		"Authorization": {"Bearer " + token}, "Accept": {"application/json"}, "Anthropic-Beta": {"oauth-2025-04-20"},
	}})
	if err != nil || response.StatusCode != http.StatusOK || ctx.Err() != nil {
		return false
	}
	var usage struct {
		Short claudeUsageWindow `json:"five_hour"`
		Week  claudeUsageWindow `json:"seven_day"`
	}
	if json.Unmarshal(response.Body, &usage) != nil {
		return false
	}
	short, week := usage.Short.parse(WindowFiveHour, now), usage.Week.parse(WindowWeekly, now)
	if short == nil && week == nil {
		return false
	}
	cache.update(file.ID, file.AuthIndex, short, week, now)
	return true
}
