package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func testSample(at time.Time, account string, fiveHour, weekly float64, weeklyReset time.Time) quotaSample {
	return quotaSample{At: at.UnixMilli(), Account: account, Provider: "claude", Windows: []quotaWindow{
		{ID: "5h", Remaining: fiveHour, ResetAt: at.Add(2 * time.Hour).Truncate(time.Hour).UnixMilli(), PeriodMinutes: 300},
		{ID: "7d", Remaining: weekly, ResetAt: weeklyReset.UnixMilli(), PeriodMinutes: 10080},
	}}
}

func TestQuotaSampleDue(t *testing.T) {
	now := time.Date(2026, 10, 26, 12, 10, 0, 0, time.UTC)
	reset := now.Add(72 * time.Hour)
	prev := testSample(now, "a", 80, 60, reset)
	for name, tc := range map[string]struct {
		next quotaSample
		want bool
	}{
		"older reading":            {testSample(now.Add(-time.Minute), "a", 70, 50, reset), false},
		"5-hour change only":       {testSample(now.Add(time.Minute), "a", 79, 60, reset), false},
		"weekly change":            {testSample(now.Add(time.Minute), "a", 79, 59, reset), true},
		"weekly reset moved":       {testSample(now.Add(time.Minute), "a", 80, 60, reset.Add(7*24*time.Hour)), true},
		"reset jitter":             {testSample(now.Add(time.Minute), "a", 80, 60, reset.Add(3*time.Second)), false},
		"unchanged after an hour":  {testSample(now.Add(time.Hour), "a", 80, 60, reset), true},
		"window missing this time": {quotaSample{At: now.Add(time.Minute).UnixMilli(), Account: "a", Windows: prev.Windows[1:]}, true},
	} {
		if got := quotaSampleDue(&prev, tc.next); got != tc.want {
			t.Errorf("%s: due = %v, want %v", name, got, tc.want)
		}
	}
	if !quotaSampleDue(nil, prev) {
		t.Error("an account's first sample must be kept")
	}
}

func TestStoreKeepsQuotaSamples(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 10, 26, 0, 20, 0, 0, time.UTC)
	reset := now.Add(72 * time.Hour)
	first := newStore(dir, 30)
	first.now = fixedClock(now)
	first.tick()
	first.addQuota(testSample(now.Add(-time.Hour), "a", 90, 70, reset))
	first.addQuota(testSample(now.Add(-50*time.Minute), "a", 88, 70, reset))
	first.addQuota(testSample(now.Add(-40*time.Minute), "a", 85, 69, reset))
	first.addQuota(testSample(now, "b", 50, 20, reset))
	first.tick()
	first.close()

	raw, errRead := os.ReadFile(filepath.Join(dir, "usage-2026-10-25.json"))
	if errRead != nil || !strings.Contains(string(raw), `"quota":[`) {
		t.Fatalf("day file holds no quota: %v %s", errRead, raw)
	}

	second := newStore(dir, 30)
	second.now = fixedClock(now)
	second.tick()
	// The reloaded store knows a's last reading, so an unchanged one is not
	// kept again.
	unchanged := testSample(now.Add(-40*time.Minute), "a", 85, 69, reset)
	unchanged.At = now.Add(-39 * time.Minute).UnixMilli()
	second.addQuota(unchanged)
	samples, _ := second.quotaSnapshot(now.Add(-45 * time.Minute).UnixMilli())
	var got []string
	for _, sample := range samples {
		got = append(got, sample.Account+"@"+time.UnixMilli(sample.At).UTC().Format("15:04"))
	}
	// a's 23:20 reading still stands at 23:35, so it comes along.
	want := []string{"a@23:20", "a@23:40", "b@00:20"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("snapshot = %v, want %v", got, want)
	}
	second.close()
}

func TestStoreQuotaFromSpills(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 10, 26, 9, 0, 0, 0, time.UTC)
	holder := newStore(dir, 30)
	holder.now = fixedClock(now)
	holder.tick()
	other := newStore(dir, 30)
	other.now = fixedClock(now)
	other.addQuota(testSample(now, "a", 90, 70, now.Add(time.Hour)))
	other.tick()
	holder.tick()
	samples, _ := holder.quotaSnapshot(0)
	if len(samples) != 1 || samples[0].Account != "a" {
		t.Fatalf("samples after merging the spill = %+v", samples)
	}
	holder.close()
	other.close()
}

func TestBuildQuotaReport(t *testing.T) {
	now := time.Date(2026, 10, 26, 12, 0, 0, 0, time.UTC)
	samples := []quotaSample{
		testSample(now, "claude-1", 90, 70, now),
		testSample(now, "removed", 90, 70, now),
		testSample(now, "codex-off", 90, 70, now),
		testSample(now, "zed", 90, 70, now),
	}
	entries := []pluginapi.HostAuthFileEntry{
		{AuthIndex: "claude-1", Provider: "claude", Email: "one@example.com"},
		{AuthIndex: "codex-new", Provider: "codex", Email: "new@example.com"},
		{AuthIndex: "codex-off", Provider: "codex", Email: "off@example.com", Disabled: true},
		{AuthIndex: "grok", Provider: "xai", Email: "grok@example.com"},
		{AuthIndex: "meta", Provider: "meta", Email: "meta@example.com"},
		{AuthIndex: "go", Provider: "opencode-go", Label: "workspace"},
		{AuthIndex: "gemini", Provider: "gemini", Email: "gemini@example.com"},
		// A plugin serves this one's quota, and it has been read.
		{AuthIndex: "zed", Provider: "zed", Label: "editor"},
	}
	saved := map[string]accountInfo{"removed": {Label: "gone@example.com", Provider: "claude"}}

	view := buildQuotaReport(now, samples, nil, saved, entries, true)
	var got []string
	for _, account := range view.Accounts {
		got = append(got, account.Provider+" "+account.Label+" "+strings.Repeat("*", len(account.Samples)))
	}
	want := []string{
		"claude one@example.com *",
		"codex new@example.com ",
		"meta meta@example.com ",
		"opencode-go workspace ",
		"xai grok@example.com ",
		"zed editor *",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("listed accounts = %q, want %q", got, want)
	}

	unlisted := buildQuotaReport(now, samples, nil, saved, nil, false)
	if len(unlisted.Accounts) != 4 || unlisted.Accounts[3].Label != "gone@example.com" {
		t.Fatalf("without the host's list = %+v", unlisted.Accounts)
	}
}

// Response headers cover only the use that passes CLIProxyAPI, so they are no
// source of quota.
func TestUsageRecordsYieldNoQuota(t *testing.T) {
	active := installStore(t)
	raw, _ := json.Marshal(pluginapi.UsageRecord{
		Provider:    "claude",
		AuthIndex:   "a1",
		RequestedAt: time.Now(),
		ResponseHeaders: http.Header{
			"Anthropic-Ratelimit-Unified-7d-Utilization": {"0.25"},
		},
	})
	if _, errHandle := handleUsage(raw); errHandle != nil {
		t.Fatal(errHandle)
	}
	if samples, _ := active.quotaSnapshot(0); len(samples) != 0 {
		t.Fatalf("samples = %+v", samples)
	}
}

func TestLastReadingOutlivesUnchangedSamples(t *testing.T) {
	active := installStore(t)
	now := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)
	reset := now.Add(72 * time.Hour)
	active.addQuota(testSample(now, "a", 90, 70, reset))
	active.addQuota(testSample(now.Add(2*time.Minute), "a", 90, 70, reset))
	if samples, _ := active.quotaSnapshot(0); len(samples) != 1 {
		t.Fatalf("samples = %+v, want the unchanged one left out", samples)
	}
	if got := active.lastReadings()["a"].At; got != now.Add(2*time.Minute).UnixMilli() {
		t.Fatalf("last reading at %d", got)
	}
}
