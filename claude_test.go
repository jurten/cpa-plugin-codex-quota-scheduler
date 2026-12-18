package main

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestClaudeQuotaSelection(t *testing.T) {
	now := time.Now().UTC()
	var cache claudeQuotaCache
	cfg := DefaultConfig()
	req := pluginapi.SchedulerPickRequest{Provider: "claude", Candidates: []pluginapi.SchedulerAuthCandidate{{ID: "soon", Provider: "claude"}, {ID: "later", Provider: "claude"}}}
	observe := func(id, period, usage string, hours int) {
		headers := http.Header{}
		prefix := "Anthropic-Ratelimit-Unified-" + period + "-"
		headers.Set(prefix+"Utilization", usage)
		headers.Set(prefix+"Reset", strconv.FormatInt(now.Add(time.Duration(hours)*time.Hour).Unix(), 10))
		cache.observe(pluginapi.UsageRecord{Provider: "claude", AuthID: id, ResponseHeaders: headers}, now)
	}
	pick := func() pluginapi.SchedulerPickResponse { return cache.pick(req, cfg, now) }
	observe("soon", "7d", "0.80", 24)
	if pick().Handled {
		t.Fatal("incomplete data must delegate")
	}
	observe("later", "7d", "0.20", 72)
	if pick().AuthID != "later" {
		t.Fatal("expected greater remaining quota per hour")
	}
	req.Candidates[0].Priority = 10
	if pick().AuthID != "soon" {
		t.Fatal("CPA priority must win")
	}
	observe("soon", "5h", "1", 1)
	if pick().AuthID != "later" {
		t.Fatal("short window exhaustion must override priority")
	}
	cfg.ScheduleAcrossPriorities = false
	if !pick().Reject {
		t.Fatal("lower priority tier must not be used without opt-in")
	}
	cfg.ScheduleAcrossPriorities = true
	observe("later", "7d", "1", 72)
	if result := pick(); !result.Handled || !result.Reject || result.RejectHTTPStatus != 429 {
		t.Fatal("expected quota rejection")
	}
	now = now.Add(2 * time.Hour)
	if pick().AuthID != "soon" {
		t.Fatal("short reset did not release account")
	}
	cfg.HandleEnabled = false
	if pick().Handled {
		t.Fatal("disabled scheduler handled request")
	}
	cfg = DefaultConfig()
	req.Candidates[1].Provider = "codex"
	if pick().Handled {
		t.Fatal("mixed providers must delegate")
	}
	req.Candidates[1].Provider = "claude"
	now = now.Add(cfg.StaleAfter)
	if result := pick(); result.Handled || len(result.ExcludeCandidates) != 1 || result.ExcludeCandidates[0] != "later" {
		t.Fatalf("stale delegation: %+v", result)
	}
}

func TestClaudeHeaderValidation(t *testing.T) {
	now := time.Now()
	headers := http.Header{}
	headers.Set("Anthropic-Ratelimit-Unified-7d-Reset", now.Add(time.Hour).Format(time.RFC3339))
	for _, invalid := range []string{"", "NaN", "1.1", "-1", "invalid"} {
		headers.Set("Anthropic-Ratelimit-Unified-7d-Utilization", invalid)
		if readClaudeWindow(headers, "7d", now) != nil {
			t.Fatalf("accepted %q", invalid)
		}
	}
	headers.Set("Anthropic-Ratelimit-Unified-7d-Status", "rejected")
	if !windowExhausted(readClaudeWindow(headers, "7d", now), now) {
		t.Fatal("missed rejection")
	}
	headers.Set("Anthropic-Ratelimit-Unified-7d-Reset", now.Add(-time.Hour).Format(time.RFC3339))
	if readClaudeWindow(headers, "7d", now) != nil {
		t.Fatal("accepted expired reset")
	}
}

func TestClaudeStatusAccountsArePrivateAndCurrent(t *testing.T) {
	now := time.Now().UTC()
	used := func(v float64) *float64 { return &v }
	var cache claudeQuotaCache
	cache.update("person@example.com.json", "idx-b",
		&QuotaWindow{Kind: WindowFiveHour, UsedPercent: used(40), ResetAt: now.Add(time.Hour)},
		&QuotaWindow{Kind: WindowWeekly, UsedPercent: used(100), ResetAt: now.Add(48 * time.Hour)}, now)
	cache.update("old@example.com.json", "idx-a",
		&QuotaWindow{Kind: WindowFiveHour, UsedPercent: used(90), ResetAt: now.Add(-time.Minute)}, nil, now)
	cache.update("no-index@example.com.json", "", &QuotaWindow{Kind: WindowFiveHour, UsedPercent: used(10), ResetAt: now.Add(time.Hour)}, nil, now)

	got := cache.status(now)
	if len(got) != 2 || got[0].AuthIndex != "idx-a" || got[1].AuthIndex != "idx-b" {
		t.Fatalf("unexpected accounts: %+v", got)
	}
	if !got[0].FiveHour.Missing {
		t.Fatalf("expired window should be missing: %+v", got[0].FiveHour)
	}
	if got[1].FiveHour.RemainingPercent != 60 || !got[1].LongWindow.Exhausted {
		t.Fatalf("unexpected windows: %+v", got[1])
	}
	body, err := json.Marshal(StatusPayload{ClaudeAccounts: got})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), "example.com") {
		t.Fatalf("status leaked an account identifier: %s", body)
	}
}
