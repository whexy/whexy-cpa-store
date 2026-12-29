package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"github.com/whexy/whexy-cpa-store/pluginkit/host/hosttest"
	"github.com/whexy/whexy-cpa-store/pluginkit/manage"
)

const testManagementKey = "management-secret"

func installStore(t *testing.T) *store {
	t.Helper()
	active := newStore(t.TempDir(), 30)
	previous := current.Load()
	current.Store(active)
	t.Cleanup(func() {
		current.Store(previous)
		active.close()
	})
	return active
}

// fakeCPA is CLIProxyAPI as the poller sees it: the management API, and the
// host callbacks for accounts.
type fakeCPA struct {
	host *hosttest.Fake
	cfg  settings
	now  time.Time

	mu          sync.Mutex
	key         string
	credentials []cpaCredential
	// answers are the providers', by URL; pluginQuota the plugins', by auth
	// index.
	answers     map[string]usageAnswer
	pluginQuota map[string]string
	listings    int
	calls       []usageRequest
}

func installCPA(t *testing.T) (*fakeCPA, *store, *quotaPoller) {
	t.Helper()
	f := &fakeCPA{
		host: hosttest.Install(t), key: testManagementKey, now: time.Date(2026, 12, 29, 0, 41, 0, 0, time.UTC),
		answers: map[string]usageAnswer{}, pluginQuota: map[string]string{},
	}
	f.host.HandleAuths()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v8/management/credentials", func(w http.ResponseWriter, _ *http.Request) {
		f.listings++
		_ = json.NewEncoder(w).Encode(map[string]any{"files": f.credentials})
	})
	mux.HandleFunc("POST /v8/management/requests/api-call", func(w http.ResponseWriter, r *http.Request) {
		var req usageRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.calls = append(f.calls, req)
		answer, ok := f.answers[req.URL]
		if !ok {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_ = json.NewEncoder(w).Encode(answer)
	})
	mux.HandleFunc("GET /v8/management/plugins/{id}/quota", func(w http.ResponseWriter, r *http.Request) {
		body, ok := f.pluginQuota[r.PathValue("id")+"/"+r.URL.Query().Get("auth_index")]
		if !ok {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_, _ = w.Write([]byte(body))
	})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer "+f.key {
			f.listings++
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	useKey(t, testManagementKey)
	f.cfg = settings{QuotaPollInterval: 2 * time.Minute, ManagementURL: server.URL}
	currentConfig.Store(&f.cfg)
	t.Cleanup(func() { currentConfig.Store(nil) })
	return f, installStore(t), &quotaPoller{now: func() time.Time { return f.now }, wake: make(chan struct{}, 1)}
}

// useKey makes key the only one saved, in a directory of its own.
func useKey(t *testing.T, key string) string {
	t.Helper()
	dir := t.TempDir()
	managementKey.configure(dir)
	t.Cleanup(func() { managementKey = savedKey{} })
	if key != "" {
		managementKey.save(key)
	}
	return filepath.Join(dir, keyFileName)
}

func (f *fakeCPA) answer(url string, status int, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answers[url] = usageAnswer{StatusCode: status, Body: body}
}

func (f *fakeCPA) callsTo(url string) []usageRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(f.calls), func(req usageRequest) bool { return req.URL != url })
}

func codexUsage(usedPercent string, reset time.Time) string {
	resetAt, _ := json.Marshal(reset.Unix())
	return `{"email":"private@example.com","rate_limit":{"primary_window":{"used_percent":` + usedPercent +
		`,"limit_window_seconds":604800,"reset_at":` + string(resetAt) + `},"secondary_window":null}}`
}

// A header reading of 100 from just after a reset stood for as long as the
// subscription was used only outside CLIProxyAPI.
func TestPollReplacesAnOldReading(t *testing.T) {
	fake, active, poller := installCPA(t)
	reset := time.Unix(1799105254, 0)
	active.addQuota(quotaSample{At: fake.now.Add(-41 * time.Minute).UnixMilli(), Account: "a1", Provider: "codex", Windows: []quotaWindow{
		{ID: "7d", Remaining: 100, ResetAt: reset.UnixMilli(), PeriodMinutes: 10080},
	}})
	fake.credentials = []cpaCredential{{AuthIndex: "a1", Provider: "codex"}}
	fake.answer(codexUsageURL, 200, codexUsage("8", reset))

	poller.pollIfDue(context.Background())

	samples, _ := active.quotaSnapshot(0)
	report := buildQuotaReport(fake.now, samples, active.lastReadings(), nil, nil, false)
	req, _ := parsePoolsQuery(poolsQuery{Series: poolSeriesNone})
	pool := buildPoolsView(fake.now, fake.now, fake.now.Add(time.Hour), req, report.Accounts).Providers[0]
	if pool.Remaining != 92 || pool.Stale || *pool.ReadAt != fake.now.UnixMilli() || *pool.Accounts[0].ResetAt != reset.UnixMilli() {
		t.Fatalf("pool = %+v, want the provider's 92", pool)
	}
	if calls := fake.callsTo(codexUsageURL); len(calls) != 1 || calls[0].AuthIndex != "a1" || calls[0].Header["Authorization"] != "Bearer $TOKEN$" {
		t.Fatalf("calls = %+v", calls)
	}
}

func TestPollReadsEveryProvider(t *testing.T) {
	fake, active, poller := installCPA(t)
	fake.credentials = []cpaCredential{
		{AuthIndex: "claude", Provider: "claude"},
		{AuthIndex: "codex", Provider: "codex"},
		{AuthIndex: "xai", Provider: "xai"},
		{AuthIndex: "meta", Provider: "meta"},
		{AuthIndex: "kimi", Provider: "kimi"},
		{AuthIndex: "agy", Provider: "antigravity"},
		{AuthIndex: "go", Provider: "opencode-go", QuotaPluginID: "opencode-go"},
		{AuthIndex: "zed", Provider: "zed", QuotaPluginID: "zed"},
		{AuthIndex: "gemini", Provider: "gemini"},
		{AuthIndex: "off", Provider: "codex", Disabled: true},
		{AuthIndex: "relay", Provider: "codex"},
	}
	fake.host.HandleAuths(
		pluginapi.HostAuthFileEntry{AuthIndex: "xai", BaseURL: "https://api.x.ai/v1"},
		pluginapi.HostAuthFileEntry{AuthIndex: "relay", BaseURL: "https://chatgpt.com.relay.example"},
	)
	fake.host.Handle(pluginabi.MethodHostAuthGet, func(json.RawMessage) (any, error) {
		return pluginapi.HostAuthGetResponse{JSON: json.RawMessage(`{"dca_token":"dca:device-token"}`)}, nil
	})
	reset := fake.now.Add(48 * time.Hour)
	fake.answer(claudeUsageURL, 200, `{"seven_day":{"utilization":13,"resets_at":"2027-01-02T06:00:00Z"}}`)
	fake.answer(codexUsageURL, 200, codexUsage("8", reset))
	fake.answer(xaiBillingWeeklyURL, 200, xaiWeeklyBody)
	fake.answer(xaiBillingMonthlyURL, 200, xaiMonthlyBody)
	fake.answer(metaQuotaURL, 200, metaUsageBody)
	fake.answer(kimiUsageURL, 200, `{"usage":{"used":"30","limit":"100","resetTime":"2027-01-02T06:00:00Z"}}`)
	fake.answer(antigravityUsageURL, 200, `{"groups":[{"buckets":[{"bucketId":"gemini-weekly","remainingFraction":0.6}]}]}`)
	fake.pluginQuota["opencode-go/go"] = `{"groups":[{"displayName":"private@example.com","buckets":[{"window":"5h","remainingFraction":0.9},{"window":"monthly","remainingFraction":0.5}]}]}`
	fake.pluginQuota["zed/zed"] = `{"groups":[{"buckets":[{"window":"monthly","remainingFraction":0.25}]}]}`

	poller.pollIfDue(context.Background())

	if problem := poller.status().Error; problem != "" {
		t.Fatalf("problem = %q", problem)
	}
	got := map[string]float64{}
	samples, _ := active.quotaSnapshot(0)
	for _, sample := range samples {
		last := sample.Windows[len(sample.Windows)-1]
		got[sample.Account+" "+last.ID] = last.Remaining
		raw, _ := json.Marshal(sample)
		for _, private := range []string{"device-token", "sk-must-never-be-stored", "private@", testManagementKey} {
			if strings.Contains(string(raw), private) {
				t.Errorf("sample %s holds %q", raw, private)
			}
		}
	}
	want := map[string]float64{
		"claude 7d": 87, "codex 7d": 92, "xai 30d": 75, "meta 7d": 75, "kimi 7d": 70, "agy 7d": 60, "go 30d": 50, "zed 30d": 25,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("readings = %v, want %v", got, want)
	}
	if calls := fake.callsTo(metaQuotaURL); len(calls) != 1 || calls[0].Header["Authorization"] != "Bearer dca:device-token" {
		t.Error("Meta's endpoint must get the device token")
	}
}

func TestPollKeepsToItsInterval(t *testing.T) {
	fake, _, poller := installCPA(t)
	fake.credentials = []cpaCredential{{AuthIndex: "a1", Provider: "codex"}}
	reset := fake.now.Add(5 * time.Minute)
	fake.answer(codexUsageURL, 200, codexUsage("90", reset))
	expect := func(step string, after time.Duration, want int) {
		t.Helper()
		fake.now = fake.now.Add(after)
		before := len(fake.callsTo(codexUsageURL))
		poller.pollIfDue(context.Background())
		if got := len(fake.callsTo(codexUsageURL)) - before; got != want {
			t.Fatalf("%s: %d calls, want %d", step, got, want)
		}
	}
	expect("first", 0, 1)
	expect("within the interval", time.Minute, 0)
	expect("an early tick", 59*time.Second, 1)
	expect("next round", 2*time.Minute, 1)
	// Seconds after the reset, though the next round is not due.
	expect("reset", time.Minute+5*time.Second, 1)
	expect("reset already followed", 10*time.Second, 0)

	fake.cfg.QuotaPollInterval = 0
	expect("off", time.Hour, 0)
	if status := poller.status(); status.Enabled {
		t.Fatalf("status when off = %+v", status)
	}
}

func TestPollRetriesAFailedRoundAtTheNextTick(t *testing.T) {
	fake, active, poller := installCPA(t)
	fake.credentials = []cpaCredential{{AuthIndex: "a1", Provider: "codex"}}
	fake.answer(codexUsageURL, 200, codexUsage("8", fake.now.Add(time.Hour)))
	listening := fake.cfg.ManagementURL
	fake.cfg.ManagementURL = "http://127.0.0.1:1"
	poller.pollIfDue(context.Background())
	if problem := poller.status().Error; !strings.Contains(problem, "check management_url") {
		t.Fatalf("problem = %q", problem)
	}
	fake.cfg.ManagementURL = listening
	fake.now = fake.now.Add(quotaPollCheckTick)
	poller.pollIfDue(context.Background())
	if len(active.lastReadings()) != 1 || poller.status().Error != "" {
		t.Fatalf("readings = %+v, status = %+v", active.lastReadings(), poller.status())
	}
}

func TestPollRestsAfterRefusal(t *testing.T) {
	fake, _, poller := installCPA(t)
	fake.credentials = []cpaCredential{{AuthIndex: "a1", Provider: "codex", ModTime: time.Unix(1000, 0)}}
	expect := func(step string, after time.Duration, want int) {
		t.Helper()
		fake.now = fake.now.Add(after)
		before := len(fake.callsTo(codexUsageURL))
		poller.poll(context.Background(), fake.cfg, nil)
		if got := len(fake.callsTo(codexUsageURL)) - before; got != want {
			t.Fatalf("%s: %d calls, want %d", step, got, want)
		}
	}
	fake.answer(codexUsageURL, 429, "")
	expect("first 429", 0, 1)
	expect("resting", time.Minute, 0)
	expect("second 429", time.Minute, 1)
	expect("doubled rest", 3*time.Minute, 0)
	fake.answers[codexUsageURL] = usageAnswer{StatusCode: 429, Header: http.Header{"Retry-After": {"7200"}}}
	expect("429 with Retry-After", time.Minute, 1)
	expect("resting as asked", 119*time.Minute, 0)

	fake.answer(codexUsageURL, 401, "")
	expect("401", time.Minute, 1)
	expect("same credential", 24*time.Hour, 0)
	fake.credentials[0].ModTime = time.Unix(2000, 0)
	fake.answer(codexUsageURL, 200, codexUsage("8", fake.now.Add(time.Hour)))
	expect("new credential", 0, 1)
	expect("answered", time.Minute, 1)
}

func TestPollKeepsTheKeyUntilItIsRefused(t *testing.T) {
	fake, _, poller := installCPA(t)
	path := useKey(t, "")
	poll := func() string {
		t.Helper()
		poller.poll(context.Background(), fake.cfg, nil)
		problem := poller.status().Error
		if strings.Contains(problem, testManagementKey) || strings.Contains(problem, "next-secret") {
			t.Fatal("the problem quotes the key")
		}
		return problem
	}
	if problem := poll(); !strings.Contains(problem, "no management key") {
		t.Fatalf("without a key: %q", problem)
	}
	poller.offerKey(testManagementKey)
	if problem := poller.status().Error; problem != "" {
		t.Fatalf("with a key just entered: %q", problem)
	}
	if problem := poll(); problem != "" {
		t.Fatalf("with a valid key: %q", problem)
	}
	info, errStat := os.Stat(path)
	if errStat != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("saved key: %v, %v", info, errStat)
	}
	var restarted savedKey
	restarted.configure(filepath.Dir(path))
	if restarted.current() != testManagementKey {
		t.Fatal("the key did not survive a restart")
	}

	fake.key = "next-secret"
	before := fake.listings
	// A refused key is not sent again, even when a client still offers it:
	// five of those block the address.
	for range 6 {
		if problem := poll(); !strings.Contains(problem, "refused") {
			t.Fatalf("with a refused key: %q", problem)
		}
		poller.offerKey(testManagementKey)
	}
	if sent := fake.listings - before; sent != 1 {
		t.Fatalf("the refused key was sent %d times", sent)
	}
	if _, errStat := os.Stat(path); !errors.Is(errStat, os.ErrNotExist) {
		t.Fatalf("the refused key is still saved: %v", errStat)
	}
	poller.offerKey("next-secret")
	if problem := poll(); problem != "" {
		t.Fatalf("with a new key: %q", problem)
	}
}

func TestPollKeepsTheKeyWhenTheAddressIsBlocked(t *testing.T) {
	fake, _, poller := installCPA(t)
	blocked := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(blocked.Close)
	cfg := fake.cfg
	cfg.ManagementURL = blocked.URL
	poller.poll(context.Background(), cfg, nil)
	if managementKey.current() != testManagementKey {
		t.Fatal("a blocked address dropped the key")
	}
	fake.now = fake.now.Add(keyRefusalWait)
	poller.poll(context.Background(), fake.cfg, nil)
	if problem := poller.status().Error; problem != "" {
		t.Fatalf("once the block ended: %q", problem)
	}
}

func TestOfferKeyWithQuotaOff(t *testing.T) {
	fake, _, poller := installCPA(t)
	useKey(t, "")
	fake.cfg.QuotaPollInterval = 0
	poller.offerKey(testManagementKey)
	if managementKey.current() != "" {
		t.Fatal("a key nothing needs was saved")
	}
}

func TestRoutesSaveTheRequestsKey(t *testing.T) {
	installCPA(t)
	for name, headers := range map[string]http.Header{
		"bearer": {"Authorization": {"Bearer " + testManagementKey}},
		"scheme": {"Authorization": {"bearer " + testManagementKey}},
		"bare":   {"Authorization": {testManagementKey}},
		"header": {"X-Management-Key": {testManagementKey}},
	} {
		useKey(t, "")
		req := manage.Request{ManagementRequest: pluginapi.ManagementRequest{Method: http.MethodGet, Path: poolsPath, Headers: headers}}
		response := router.Serve(req)
		if managementKey.current() != testManagementKey {
			t.Errorf("%s: the key was not saved", name)
		}
		if strings.Contains(string(response.Body), testManagementKey) {
			t.Errorf("%s: the answer holds the key", name)
		}
	}
	// The page is served to anyone.
	useKey(t, "")
	router.Serve(manage.Request{ManagementRequest: pluginapi.ManagementRequest{
		Method: http.MethodGet, Path: router.PagePath(), Headers: http.Header{"Authorization": {"Bearer unchecked"}},
	}})
	if managementKey.current() != "" {
		t.Fatal("a key CLIProxyAPI never checked was saved")
	}
}

func TestClaudeQuotaFromUsage(t *testing.T) {
	reset := time.Date(2027, 1, 2, 6, 0, 0, 0, time.UTC)
	got := claudeQuotaFromUsage([]byte(`{
	  "limits": [
	    {"kind": "session", "percent": 0, "resets_at": null},
	    {"kind": "weekly_scoped", "percent": 70, "resets_at": "2027-01-02T06:00:00Z"},
	    {"kind": "weekly_all", "percent": 13, "resets_at": "2027-01-02T06:00:00Z"}
	  ],
	  "seven_day": {"utilization": 50, "resets_at": null}
	}`))
	want := []quotaWindow{
		{ID: "5h", Remaining: 100, PeriodMinutes: 300},
		{ID: "7d", Remaining: 87, ResetAt: reset.UnixMilli(), PeriodMinutes: 7 * 24 * 60},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("windows = %+v, want %+v", got, want)
	}
	if got := claudeQuotaFromUsage([]byte(`{"five_hour":null}`)); len(got) != 0 {
		t.Fatalf("windows without limits = %+v", got)
	}
}

func TestCodexQuotaFromUsage(t *testing.T) {
	at := time.Unix(1799000000, 0)
	got := codexQuotaFromUsage([]byte(`{"rate_limit":{
	  "primary_window": {"used_percent": 20, "limit_window_seconds": 18000, "reset_after_seconds": 60},
	  "secondary_window": {"used_percent": "8", "limit_window_seconds": 604800, "reset_at": 1799105254}
	}}`), at)
	want := []quotaWindow{
		{ID: "5h", Remaining: 80, ResetAt: 1799000060000, PeriodMinutes: 300},
		{ID: "7d", Remaining: 92, ResetAt: 1799105254000, PeriodMinutes: 7 * 24 * 60},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("windows = %+v, want %+v", got, want)
	}
	if got := codexQuotaFromUsage([]byte(`{"rate_limit":null}`), at); len(got) != 0 {
		t.Fatalf("windows without a limit = %+v", got)
	}
}

func TestKimiQuotaFromUsage(t *testing.T) {
	got := kimiQuotaFromUsage([]byte(`{
	  "usage": {"used": "30", "limit": "100", "resetTime": "2027-01-02T06:00:00Z"},
	  "limits": [
	    {"window": {"duration": 300, "timeUnit": "TIME_UNIT_MINUTE"}, "detail": {"limit": "50", "remaining": "40"}},
	    {"window": {"duration": 1, "timeUnit": "TIME_UNIT_EPOCH"}, "detail": {"limit": "50", "remaining": "1"}}
	  ]
	}`))
	want := []quotaWindow{
		{ID: "7d", Remaining: 70, ResetAt: time.Date(2027, 1, 2, 6, 0, 0, 0, time.UTC).UnixMilli(), PeriodMinutes: 7 * 24 * 60},
		{ID: "5h", Remaining: 80, PeriodMinutes: 300},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("windows = %+v, want %+v", got, want)
	}
}

func TestAntigravityQuotaFromUsage(t *testing.T) {
	got := antigravityQuotaFromUsage([]byte(`{"groups": [
	  {"buckets": [{"bucketId": "3p-weekly", "remainingFraction": 0.1}]},
	  {"buckets": [
	    {"bucketId": "gemini-weekly", "remainingFraction": 0.6, "resetTime": "2027-01-02T06:00:00Z"},
	    {"bucketId": "gemini-5h", "resetTime": "2027-01-02T06:00:00Z"}
	  ]}
	]}`))
	want := []quotaWindow{
		{ID: "7d", Remaining: 60, ResetAt: time.Date(2027, 1, 2, 6, 0, 0, 0, time.UTC).UnixMilli(), PeriodMinutes: 7 * 24 * 60},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("windows = %+v, want %+v", got, want)
	}
}

const metaUsageBody = `{
  "api_key": "sk-must-never-be-stored",
  "is_subs_active": true,
  "subs_tier_name": "Muse Code Everyday Usage",
  "subs_usage": {
    "window": {"used_percent": 2, "window_duration_mins": 300, "resets_at": 1789678120},
    "weekly": {"used_percent": 25, "resets_at": 1789948800},
    "tier": "fixture-tier"
  }
}`

func TestMetaQuotaFromUsage(t *testing.T) {
	want := []quotaWindow{
		{ID: "5h", Remaining: 98, ResetAt: 1789678120000, PeriodMinutes: 300},
		{ID: "7d", Remaining: 75, ResetAt: 1789948800000, PeriodMinutes: 7 * 24 * 60},
	}
	if got := metaQuotaFromUsage([]byte(metaUsageBody)); !reflect.DeepEqual(got, want) {
		t.Fatalf("windows = %+v, want %+v", got, want)
	}
	// Before an account's first request the reply has no subs_usage at all;
	// that is an unknown quota, not a full one.
	if got := metaQuotaFromUsage([]byte(`{"is_subs_active":true}`)); len(got) != 0 {
		t.Fatalf("windows without subs_usage = %+v", got)
	}
}

const xaiWeeklyBody = `{"config":{
  "creditUsagePercent": 40,
  "currentPeriod": {"type": "weekly", "start": "2026-10-20T00:00:00Z", "end": "2026-10-27T00:00:00Z"}
}}`

const xaiMonthlyBody = `{"config":{
  "monthlyLimit": {"val": 10000},
  "used": 2500,
  "billingPeriodStart": "2026-10-01T00:00:00Z",
  "billingPeriodEnd": "2026-11-01T00:00:00Z"
}}`

func TestXAIQuotaFromBilling(t *testing.T) {
	weeklyEnd := time.Date(2026, 10, 27, 0, 0, 0, 0, time.UTC)
	monthlyEnd := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	want := []quotaWindow{
		{ID: "7d", Remaining: 60, ResetAt: weeklyEnd.UnixMilli(), PeriodMinutes: 7 * 24 * 60},
		{ID: "30d", Remaining: 75, ResetAt: monthlyEnd.UnixMilli(), PeriodMinutes: 31 * 24 * 60},
	}
	if got := xaiQuotaFromBilling([]byte(xaiWeeklyBody), []byte(xaiMonthlyBody)); !reflect.DeepEqual(got, want) {
		t.Fatalf("windows = %+v, want %+v", got, want)
	}
	// Use past the included limit is on-demand spend; the included window
	// reads empty, never negative.
	over := xaiQuotaFromBilling(nil, []byte(`{"config":{"monthly_limit":"1000","used":1400}}`))
	if len(over) != 1 || over[0].Remaining != 0 {
		t.Fatalf("over-limit windows = %+v", over)
	}
	if got := xaiQuotaFromBilling([]byte(`{"config":{}}`), nil); len(got) != 0 {
		t.Fatalf("empty config windows = %+v", got)
	}
}

func TestParseQuotaPollIntervalSetting(t *testing.T) {
	cfg, errParse := parseSettings(lifecycle("quota_poll_interval: off\n"))
	if errParse != nil || cfg.QuotaPollInterval != 0 {
		t.Fatalf("off: cfg = %+v, err = %v", cfg, errParse)
	}
	cfg, errParse = parseSettings(lifecycle("quota_poll_interval: 5m\n"))
	if errParse != nil || cfg.QuotaPollInterval != 5*time.Minute {
		t.Fatalf("5m: cfg = %+v, err = %v", cfg, errParse)
	}
	cfg, errParse = parseSettings(nil)
	if errParse != nil || cfg.QuotaPollInterval != defaultQuotaPollInterval {
		t.Fatalf("default: cfg = %+v, err = %v", cfg, errParse)
	}
	if _, errParse := parseSettings(lifecycle("quota_poll_interval: soon\n")); errParse == nil {
		t.Fatal("an unreadable interval must be rejected")
	}
}

func TestParseManagementSettings(t *testing.T) {
	cfg, errParse := parseSettings(nil)
	if errParse != nil || cfg.ManagementURL != defaultManagementURL {
		t.Fatalf("default: cfg = %+v, err = %v", cfg, errParse)
	}
	cfg, errParse = parseSettings(lifecycle("management_url: https://cpa.example/\n"))
	if errParse != nil || cfg.ManagementURL != "https://cpa.example" {
		t.Fatalf("set: cfg = %+v, err = %v", cfg, errParse)
	}
	if _, errParse := parseSettings(lifecycle("management_url: cpa\n")); errParse == nil {
		t.Fatal("a relative management_url must be rejected")
	}
}

func TestOnOwnDomain(t *testing.T) {
	for baseURL, want := range map[string]bool{
		"":                                   true,
		"https://api.x.ai/v1":                true,
		"https://cli-chat-proxy.grok.com/v1": true,
		"https://X.AI:443/v1":                true,
		"http://api.x.ai/v1":                 false,
		"https://evilx.ai/v1":                false,
		"https://x.ai.relay.example/v1":      false,
		"https://relay.example/api.x.ai":     false,
		"api.x.ai/v1":                        false,
	} {
		if got := onOwnDomain(baseURL, []string{"x.ai", "grok.com"}); got != want {
			t.Errorf("onOwnDomain(%q) = %v, want %v", baseURL, got, want)
		}
	}
}
