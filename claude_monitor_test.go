package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type claudeTestHost struct {
	*fakeHostClient
	requests chan pluginapi.HTTPRequest
	reply    pluginapi.HTTPResponse
}

func (host *claudeTestHost) Do(request pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
	host.requests <- request
	return host.reply, nil
}

func TestClaudeBackground(t *testing.T) {
	now := time.Now()
	cfg, err := DecodeConfig([]byte("claude_background: true"))
	if err != nil || !cfg.ClaudeBackground || DefaultConfig().ClaudeBackground {
		t.Fatal("polling must be opt-in")
	}
	host := &claudeTestHost{fakeHostClient: &fakeHostClient{
		authList: []pluginapi.HostAuthFileEntry{
			{ID: "claude-account", AuthIndex: "test", Provider: "claude"},
			{ID: "other", AuthIndex: "other", Provider: "codex"},
			{ID: "disabled", AuthIndex: "off", Provider: "claude", Disabled: true},
			{ID: "temporary", AuthIndex: "tmp", Provider: "claude", RuntimeOnly: true},
			{ID: "mismatch", AuthIndex: "wrong", Provider: "claude"},
		},
		authJSON: map[string]json.RawMessage{
			"test":  json.RawMessage(`{"type":"claude","access_token":"dummy"}`),
			"wrong": json.RawMessage(`{"type":"codex","access_token":"never-send"}`),
		},
	}, requests: make(chan pluginapi.HTTPRequest, 4)}
	body, _ := json.Marshal(map[string]any{
		"five_hour": map[string]any{"utilization": 100, "resets_at": now.Add(time.Hour)},
		"seven_day": map[string]any{"utilization": 20, "utilization_precise": 20.5, "resets_at": now.Add(24 * time.Hour)},
	})
	host.reply = pluginapi.HTTPResponse{StatusCode: 200, Body: body}
	var cache claudeQuotaCache
	var poller claudePoller
	poller.start(host, NewPluginState(cfg), &cache)
	defer poller.stop()
	select {
	case request := <-host.requests:
		if request.URL != claudeUsageURL || request.Method != http.MethodGet || request.Headers.Get("Authorization") != "Bearer dummy" || request.Headers.Get("Anthropic-Beta") != "oauth-2025-04-20" {
			t.Fatal("wrong usage request")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no initial poll")
	}
	deadline := time.Now().Add(time.Second)
	for poller.snapshot() == nil && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	status := poller.snapshot()
	poller.stop()
	if status == nil || status.Eligible != 2 || status.Updated != 1 || status.Failed != 1 || host.getCalls != 2 || len(host.requests) != 0 {
		t.Fatalf("unexpected poll: %+v", status)
	}
	raw, _ := json.Marshal(status)
	if strings.Contains(string(raw), "dummy") || strings.Contains(string(raw), "claude-account") {
		t.Fatal("status leaked credentials")
	}
	entry := cache.accounts["claude-account"]
	if !windowExhausted(entry.short, now) || entry.weekly.window == nil || *entry.weekly.window.UsedPercent != 20.5 {
		t.Fatal("quota windows not applied")
	}
	for _, reply := range []pluginapi.HTTPResponse{{StatusCode: 401}, {StatusCode: 200, Body: []byte("invalid")}, {StatusCode: 200, Body: []byte(`{"seven_day":{"utilization":101}}`)}} {
		host.reply = reply
		if result := pollClaude(context.Background(), host, &cache, now); result.Updated != 0 || cache.accounts["claude-account"].weekly.window != entry.weekly.window {
			t.Fatal("bad response replaced quota")
		}
	}
}
