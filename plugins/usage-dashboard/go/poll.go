package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"github.com/whexy/whexy-cpa-store/pluginkit/host"
)

const (
	// A weekly limit under heavy use moves a point in about this long. AI
	// Quota asks the same endpoints every minute without being refused.
	defaultQuotaPollInterval = 2 * time.Minute
	minQuotaPollInterval     = time.Minute
	quotaPollCheckTick       = time.Minute

	// After a 429 an account's endpoint rests this long, doubling with each
	// further 429.
	quotaRefusalWait    = 2 * time.Minute
	maxQuotaRefusalWait = time.Hour
	maxRetryAfter       = 24 * time.Hour
	// CLIProxyAPI bans an address after five wrong keys, so a refused key is
	// tried again only this often.
	keyRefusalWait = time.Hour

	claudeUsageURL        = "https://api.anthropic.com/api/oauth/usage"
	codexUsageURL         = "https://chatgpt.com/backend-api/wham/usage"
	kimiUsageURL          = "https://api.kimi.com/coding/v1/usages"
	kimiAIUsageURL        = "https://api.kimi.ai/coding/v1/usages"
	antigravityUsageURL   = "https://daily-cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary"
	metaQuotaURL          = "https://api.meta.ai/muse-code/key"
	xaiBillingWeeklyURL   = "https://cli-chat-proxy.grok.com/v1/billing?format=credits"
	xaiBillingMonthlyURL  = "https://cli-chat-proxy.grok.com/v1/billing"
	xaiGrokClientVersion  = "1.0.46"
	metaWindowFallbackMin = 5 * 60

	userAgent = "whexy-cpa-usage-dashboard/" + pluginVersion
	// upstreamTimeout bounds one request so a stalled endpoint cannot hold
	// up the price refresh.
	upstreamTimeout = 20 * time.Second
)

// upstreamDo sends one request through CLIProxyAPI, so its global proxy
// applies.
func upstreamDo(ctx context.Context, req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, upstreamTimeout)
	defer cancel()
	return host.Detached().Do(ctx, req)
}

// usageCall asks a provider for one account and returns the body of a 200
// answer. Bodies are never logged or kept: Meta's carries the account's API
// key and profile alongside the usage.
type usageCall func(usageRequest) ([]byte, bool)

// quotaAccount is the account a source reads.
type quotaAccount struct {
	authIndex, baseURL string
}

// quotaSource reads a provider CLIProxyAPI serves itself. Accounts served by
// a plugin need none: that plugin answers for them.
type quotaSource struct {
	// domains are the provider's own. An account whose base_url is elsewhere
	// is not read, as its credential belongs to a relay.
	domains []string
	read    func(quotaAccount, usageCall) []quotaWindow
}

var quotaSources = map[string]quotaSource{
	"claude":      {[]string{"anthropic.com"}, readClaude},
	"codex":       {[]string{"chatgpt.com", "openai.com"}, readCodex},
	"xai":         {[]string{"x.ai", "grok.com"}, readXAI},
	"meta":        {[]string{"meta.ai"}, readMeta},
	"kimi":        {[]string{"kimi.com", "kimi.ai"}, readKimi},
	"antigravity": {[]string{"googleapis.com"}, readAntigravity},
}

// quotaPoller reads every account's quota once per interval, and once more
// when a window resets.
type quotaPoller struct {
	mu   sync.Mutex
	next time.Time
	now  func() time.Time
	// tried is when an account was last read outside a regular round.
	tried map[string]time.Time
	// refusals holds the accounts whose endpoint is left alone.
	refusals map[string]quotaRefusal
	// refusedKey is the digest of a key CLIProxyAPI refused, left alone
	// until keyRetryAt. The page can hold a valid key that is refused here,
	// when management_url leads to another CLIProxyAPI.
	refusedKey [sha256.Size]byte
	keyRetryAt time.Time
	// problem is why the last round read nothing.
	problem string
	// wake starts a round without waiting for the next tick.
	wake chan struct{}
}

// quotaRefusal is why an account's usage endpoint is not called for now.
type quotaRefusal struct {
	// rejected is the modification time of the credential that was answered
	// 401. The same token gets the same answer, so the endpoint is called
	// again only once CLIProxyAPI stores a new one.
	rejected time.Time
	// wait is the pause after the latest of consecutive refusals; it ends
	// at retryAt.
	wait    time.Duration
	retryAt time.Time
}

var quotaPolls = &quotaPoller{now: time.Now, wake: make(chan struct{}, 1)}

func (p *quotaPoller) run(ctx context.Context) {
	p.pollIfDue(ctx)
	ticker := time.NewTicker(quotaPollCheckTick)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-p.wake:
		}
		p.pollIfDue(ctx)
	}
}

// offerKey saves a key CLIProxyAPI accepted from a client, and reads quota
// with it right away when it is new.
func (p *quotaPoller) offerKey(key string) {
	if key == "" || currentSettings().QuotaPollInterval <= 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.restsLocked(key) || !managementKey.save(key) {
		return
	}
	p.next, p.problem = time.Time{}, ""
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// restsLocked reports whether key was refused too recently to send again.
func (p *quotaPoller) restsLocked(key string) bool {
	return sha256.Sum256([]byte(key)) == p.refusedKey && p.now().Before(p.keyRetryAt)
}

func (p *quotaPoller) pollIfDue(ctx context.Context) {
	cfg := currentSettings()
	active := activeStore()
	if cfg.QuotaPollInterval <= 0 || active == nil {
		return
	}
	now := p.now()
	readings := active.lastReadings()
	p.mu.Lock()
	// The ticks land a little to either side of the interval; half a tick of
	// slack keeps an early one from delaying the round by a whole tick.
	if !now.Before(p.next.Add(-quotaPollCheckTick / 2)) {
		p.next = now.Add(cfg.QuotaPollInterval)
		p.mu.Unlock()
		p.poll(ctx, cfg, nil)
		return
	}
	reset := make(map[string]bool)
	for account, reading := range readings {
		since := max(reading.At, p.tried[account].UnixMilli())
		for _, window := range reading.Windows {
			if window.ResetAt > since && window.ResetAt <= now.UnixMilli() {
				reset[account] = true
			}
		}
		if reset[account] {
			if p.tried == nil {
				p.tried = make(map[string]time.Time)
			}
			p.tried[account] = now
		}
	}
	p.mu.Unlock()
	if len(reset) > 0 {
		p.poll(ctx, cfg, reset)
	}
}

// poll reads the accounts in only, or all of them when it is nil.
func (p *quotaPoller) poll(ctx context.Context, cfg settings, only map[string]bool) {
	errPoll := p.pollAccounts(ctx, cfg, only)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.problem = ""
	if errPoll != nil {
		p.problem = errPoll.Error()
		// Nothing was read, so the next tick tries again: at startup the
		// plugin runs before CLIProxyAPI listens.
		p.next = time.Time{}
	}
}

func (p *quotaPoller) pollAccounts(ctx context.Context, cfg settings, only map[string]bool) error {
	active := activeStore()
	if active == nil {
		return errStoreNotRunning
	}
	key := managementKey.current()
	p.mu.Lock()
	refused := p.now().Before(p.keyRetryAt) && (key == "" || p.restsLocked(key))
	p.mu.Unlock()
	if refused {
		return errKeyRefused
	}
	if key == "" {
		return errNoKey
	}
	client := cpaClient{baseURL: cfg.ManagementURL, key: key}
	credentials, errList := client.credentials(ctx)
	var status cpaStatusError
	if errors.As(errList, &status) && (status == http.StatusUnauthorized || status == http.StatusForbidden) {
		p.mu.Lock()
		p.refusedKey, p.keyRetryAt = sha256.Sum256([]byte(key)), p.now().Add(keyRefusalWait)
		p.mu.Unlock()
		// 403 is about the address, not the key.
		if status == http.StatusUnauthorized {
			managementKey.drop(key)
		}
		return errKeyRefused
	}
	if errList != nil {
		return fmt.Errorf("CLIProxyAPI's management API did not answer; check management_url: %w", errList)
	}
	entries, errEntries := host.AuthList()
	if errEntries != nil {
		return fmt.Errorf("list accounts: %w", errEntries)
	}
	baseURLs := make(map[string]string, len(entries))
	for _, entry := range entries {
		baseURLs[strings.TrimSpace(entry.AuthIndex)] = entry.BaseURL
	}
	p.forget(credentials)

	var wg sync.WaitGroup
	for _, credential := range credentials {
		account := strings.TrimSpace(credential.AuthIndex)
		if credential.Disabled || account == "" || (only != nil && !only[account]) {
			continue
		}
		provider := providerName(credential.Provider)
		source, native := quotaSources[provider]
		at := p.now()
		if (!native && credential.QuotaPluginID == "") || p.resting(account, credential.ModTime, at) {
			continue
		}
		if native && !onOwnDomain(baseURLs[account], source.domains) {
			continue
		}
		wg.Go(func() {
			var windows []quotaWindow
			if native {
				windows = p.readProvider(ctx, client, credential, source, quotaAccount{authIndex: account, baseURL: baseURLs[account]})
			} else if body, errQuota := client.pluginQuota(ctx, credential.QuotaPluginID, account); errQuota == nil {
				windows = pluginQuotaWindows(body)
			}
			if len(windows) > 0 {
				active.addQuota(quotaSample{At: at.UnixMilli(), Account: account, Provider: provider, Windows: windows})
			}
		})
	}
	wg.Wait()
	return nil
}

var (
	errNoKey      = errors.New("no management key yet; open the Usage page and enter it")
	errKeyRefused = errors.New("CLIProxyAPI refused the management key; check management_url, or enter a new key on the Usage page")
)

// readProvider reads one account from its provider. A refusal ends the round
// for that account.
func (p *quotaPoller) readProvider(ctx context.Context, client cpaClient, credential cpaCredential, source quotaSource, account quotaAccount) []quotaWindow {
	refused := false
	windows := source.read(account, func(req usageRequest) ([]byte, bool) {
		if refused {
			return nil, false
		}
		req.AuthIndex = account.authIndex
		answer, errCall := client.usageCall(ctx, req)
		if errCall != nil {
			return nil, false
		}
		if answer.StatusCode == http.StatusUnauthorized || answer.StatusCode == http.StatusTooManyRequests {
			refused = true
			p.recordRefusal(account.authIndex, credential.ModTime, answer)
		}
		return []byte(answer.Body), answer.StatusCode == http.StatusOK
	})
	if len(windows) > 0 && !refused {
		p.mu.Lock()
		delete(p.refusals, account.authIndex)
		p.mu.Unlock()
	}
	return windows
}

func (p *quotaPoller) resting(account string, modTime, now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	refusal := p.refusals[account]
	if !refusal.rejected.IsZero() && refusal.rejected.Equal(modTime) {
		return true
	}
	return now.Before(refusal.retryAt)
}

// recordRefusal keeps what a 401 or 429 means for later rounds.
func (p *quotaPoller) recordRefusal(account string, modTime time.Time, answer usageAnswer) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.refusals == nil {
		p.refusals = make(map[string]quotaRefusal)
	}
	if answer.StatusCode == http.StatusUnauthorized && !modTime.IsZero() {
		p.refusals[account] = quotaRefusal{rejected: modTime}
		return
	}
	// Without a modification time a new token cannot be told apart, so a
	// 401 only waits.
	wait := min(max(2*p.refusals[account].wait, quotaRefusalWait), maxQuotaRefusalWait)
	pause := wait
	if seconds, errParse := strconv.Atoi(strings.TrimSpace(answer.Header.Get("Retry-After"))); errParse == nil && seconds > 0 {
		pause = max(pause, time.Duration(min(seconds, int(maxRetryAfter/time.Second)))*time.Second)
	}
	p.refusals[account] = quotaRefusal{wait: wait, retryAt: p.now().Add(pause)}
}

// forget drops the state of accounts CLIProxyAPI no longer lists.
func (p *quotaPoller) forget(credentials []cpaCredential) {
	listed := make(map[string]bool, len(credentials))
	for _, credential := range credentials {
		listed[strings.TrimSpace(credential.AuthIndex)] = true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for account := range p.refusals {
		if !listed[account] {
			delete(p.refusals, account)
		}
	}
	for account := range p.tried {
		if !listed[account] {
			delete(p.tried, account)
		}
	}
}

// pollingView is how quota is being read, in the pools route's answer.
type pollingView struct {
	Enabled         bool   `json:"enabled"`
	IntervalSeconds int    `json:"interval_seconds"`
	Error           string `json:"error,omitempty"`
}

func (p *quotaPoller) status() pollingView {
	interval := currentSettings().QuotaPollInterval
	if interval <= 0 {
		return pollingView{}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return pollingView{Enabled: true, IntervalSeconds: int(interval / time.Second), Error: p.problem}
}

// onOwnDomain reports whether baseURL is empty or an https URL whose host
// is one of domains or a subdomain of one.
func onOwnDomain(baseURL string, domains []string) bool {
	baseURL = strings.TrimSpace(baseURL)
	if baseURL == "" {
		return true
	}
	parsed, errParse := url.Parse(baseURL)
	if errParse != nil || parsed.Scheme != "https" {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	for _, domain := range domains {
		if host == domain || strings.HasSuffix(host, "."+domain) {
			return true
		}
	}
	return false
}

func readClaude(_ quotaAccount, call usageCall) []quotaWindow {
	body, ok := call(usageRequest{Method: http.MethodGet, URL: claudeUsageURL, Header: map[string]string{
		"Authorization":  "Bearer $TOKEN$",
		"Accept":         "application/json",
		"Anthropic-Beta": "oauth-2025-04-20",
		"User-Agent":     "claude-cli/2.1.280 (external, cli)",
	}})
	if !ok {
		return nil
	}
	return claudeQuotaFromUsage(body)
}

// claudeQuotaFromUsage reads the 5-hour and weekly limits every
// subscription has; per-model limits are left out. Newer replies list them in limits, older ones as an
// object each.
func claudeQuotaFromUsage(body []byte) []quotaWindow {
	type usageWindow struct {
		Utilization *flexFloat      `json:"utilization"`
		ResetsAt    json.RawMessage `json:"resets_at"`
	}
	var doc struct {
		Limits []struct {
			Kind     string          `json:"kind"`
			Percent  *flexFloat      `json:"percent"`
			ResetsAt json.RawMessage `json:"resets_at"`
		} `json:"limits"`
		FiveHour *usageWindow `json:"five_hour"`
		SevenDay *usageWindow `json:"seven_day"`
	}
	if json.Unmarshal(body, &doc) != nil {
		return nil
	}
	var windows []quotaWindow
	for _, slot := range []struct {
		kind    string
		object  *usageWindow
		minutes int
	}{{"session", doc.FiveHour, 5 * 60}, {"weekly_all", doc.SevenDay, 7 * 24 * 60}} {
		var used *flexFloat
		var resetsAt json.RawMessage
		if slot.object != nil {
			used, resetsAt = slot.object.Utilization, slot.object.ResetsAt
		}
		for _, limit := range doc.Limits {
			if limit.Kind == slot.kind && limit.Percent != nil {
				used, resetsAt = limit.Percent, limit.ResetsAt
				break
			}
		}
		if used == nil {
			continue
		}
		window := quotaWindow{
			ID:            windowID(slot.minutes),
			Remaining:     remainingPercent(100 - float64(*used)),
			PeriodMinutes: slot.minutes,
		}
		var reset flexInstant
		if reset.UnmarshalJSON(resetsAt) == nil {
			window.ResetAt = time.Time(reset).UnixMilli()
		}
		windows = append(windows, window)
	}
	return windows
}

func readCodex(_ quotaAccount, call usageCall) []quotaWindow {
	at := time.Now()
	body, ok := call(usageRequest{Method: http.MethodGet, URL: codexUsageURL, Header: map[string]string{
		"Authorization": "Bearer $TOKEN$",
	}})
	if !ok {
		return nil
	}
	return codexQuotaFromUsage(body, at)
}

// codexQuotaFromUsage reads the windows of Codex's main limit,
// whatever their lengths on the account's plan.
func codexQuotaFromUsage(body []byte, at time.Time) []quotaWindow {
	type usageWindow struct {
		UsedPercent       *flexFloat `json:"used_percent"`
		WindowSeconds     *flexFloat `json:"limit_window_seconds"`
		ResetAt           *flexFloat `json:"reset_at"`
		ResetAfterSeconds *flexFloat `json:"reset_after_seconds"`
	}
	var doc struct {
		RateLimit struct {
			Primary   *usageWindow `json:"primary_window"`
			Secondary *usageWindow `json:"secondary_window"`
		} `json:"rate_limit"`
	}
	if json.Unmarshal(body, &doc) != nil {
		return nil
	}
	var windows []quotaWindow
	for _, raw := range []*usageWindow{doc.RateLimit.Primary, doc.RateLimit.Secondary} {
		if raw == nil || raw.UsedPercent == nil || raw.WindowSeconds == nil || *raw.WindowSeconds < 60 {
			continue
		}
		minutes := int(*raw.WindowSeconds / 60)
		window := quotaWindow{
			ID:            windowID(minutes),
			Remaining:     remainingPercent(100 - float64(*raw.UsedPercent)),
			PeriodMinutes: minutes,
		}
		if raw.ResetAt != nil && *raw.ResetAt > 0 {
			window.ResetAt = int64(*raw.ResetAt * 1000)
		} else if raw.ResetAfterSeconds != nil && *raw.ResetAfterSeconds >= 0 {
			window.ResetAt = at.UnixMilli() + int64(*raw.ResetAfterSeconds*1000)
		}
		if len(windows) > 0 && windows[0].ID == window.ID {
			continue
		}
		windows = append(windows, window)
	}
	return windows
}

// readMeta sends the login's device token itself: $TOKEN$ stands for the API
// key minted from it, which this endpoint does not take.
func readMeta(account quotaAccount, call usageCall) []quotaWindow {
	raw, errFile := host.AuthGet(account.authIndex)
	var file struct {
		DCAToken string `json:"dca_token"`
	}
	if errFile != nil || json.Unmarshal(raw.JSON, &file) != nil {
		return nil
	}
	token := strings.TrimSpace(file.DCAToken)
	if !strings.HasPrefix(token, "dca:") {
		return nil
	}
	body, ok := call(usageRequest{Method: http.MethodPost, URL: metaQuotaURL, Body: "{}", Header: map[string]string{
		"Authorization": "Bearer " + token,
		"Accept":        "application/json",
		"Content-Type":  "application/json",
		"X-Api-Version": "1.0.0",
	}})
	if !ok {
		return nil
	}
	return metaQuotaFromUsage(body)
}

// metaQuotaFromUsage reads subs_usage only; the reply also carries the
// account's api_key and profile, which are never touched.
func metaQuotaFromUsage(body []byte) []quotaWindow {
	type usageWindow struct {
		UsedPercent  *flexFloat `json:"used_percent"`
		DurationMins *flexFloat `json:"window_duration_mins"`
		ResetsAt     *flexFloat `json:"resets_at"`
	}
	var doc struct {
		SubsUsage *struct {
			Window *usageWindow `json:"window"`
			Weekly *usageWindow `json:"weekly"`
		} `json:"subs_usage"`
	}
	if json.Unmarshal(body, &doc) != nil || doc.SubsUsage == nil {
		return nil
	}
	var windows []quotaWindow
	for _, slot := range []struct {
		raw     *usageWindow
		minutes int
	}{{doc.SubsUsage.Window, metaWindowFallbackMin}, {doc.SubsUsage.Weekly, 7 * 24 * 60}} {
		if slot.raw == nil || slot.raw.UsedPercent == nil {
			continue
		}
		minutes := slot.minutes
		if slot.raw.DurationMins != nil && *slot.raw.DurationMins >= 1 {
			minutes = int(*slot.raw.DurationMins)
		}
		window := quotaWindow{
			ID:            windowID(minutes),
			Remaining:     remainingPercent(100 - float64(*slot.raw.UsedPercent)),
			PeriodMinutes: minutes,
		}
		if slot.raw.ResetsAt != nil && *slot.raw.ResetsAt > 0 {
			window.ResetAt = int64(*slot.raw.ResetsAt * 1000)
		}
		windows = append(windows, window)
	}
	return windows
}

func readXAI(_ quotaAccount, call usageCall) []quotaWindow {
	get := func(url string) []byte {
		body, ok := call(usageRequest{Method: http.MethodGet, URL: url, Header: map[string]string{
			"Authorization":         "Bearer $TOKEN$",
			"X-Xai-Token-Auth":      "xai-grok-cli",
			"X-Grok-Client-Version": xaiGrokClientVersion,
			"Accept":                "*/*",
			"User-Agent":            "grok-pager/" + xaiGrokClientVersion + " grok-shell/" + xaiGrokClientVersion + " (macos; aarch64)",
		}})
		if !ok {
			return nil
		}
		return body
	}
	return xaiQuotaFromBilling(get(xaiBillingWeeklyURL), get(xaiBillingMonthlyURL))
}

// xaiQuotaFromBilling reads Grok's weekly credit use and monthly included
// limit. The two endpoints return one shared config shape; each window is
// read from its own endpoint, and either may be missing (an API account
// has no subscription billing and yields nothing).
func xaiQuotaFromBilling(weeklyBody, monthlyBody []byte) []quotaWindow {
	var windows []quotaWindow
	if config, ok := xaiBillingConfig(weeklyBody); ok && config.creditUsedPercent != nil {
		window := quotaWindow{
			ID:            "7d",
			Remaining:     remainingPercent(100 - *config.creditUsedPercent),
			PeriodMinutes: periodMinutes(config.periodStart, config.periodEnd, 7*24*60),
		}
		if !config.periodEnd.IsZero() {
			window.ResetAt = config.periodEnd.UnixMilli()
		}
		windows = append(windows, window)
	}
	if config, ok := xaiBillingConfig(monthlyBody); ok && config.monthlyLimit != nil && config.used != nil && *config.monthlyLimit > 0 {
		included := min(*config.used, *config.monthlyLimit)
		window := quotaWindow{
			ID:            "30d",
			Remaining:     remainingPercent(100 * (1 - included / *config.monthlyLimit)),
			PeriodMinutes: periodMinutes(config.billingStart, config.billingEnd, 30*24*60),
		}
		if !config.billingEnd.IsZero() {
			window.ResetAt = config.billingEnd.UnixMilli()
		}
		windows = append(windows, window)
	}
	return windows
}

type xaiConfig struct {
	creditUsedPercent *float64
	monthlyLimit      *float64
	used              *float64
	periodStart       time.Time
	periodEnd         time.Time
	billingStart      time.Time
	billingEnd        time.Time
}

// xaiBillingConfig accepts the endpoint's camelCase and snake_case keys,
// and cent amounts as a number, a string or {"val": ...}.
func xaiBillingConfig(body []byte) (xaiConfig, bool) {
	if len(body) == 0 {
		return xaiConfig{}, false
	}
	var doc struct {
		Config *struct {
			CreditUsagePercent  *flexFloat      `json:"creditUsagePercent"`
			CreditUsagePercentS *flexFloat      `json:"credit_usage_percent"`
			CurrentPeriod       json.RawMessage `json:"currentPeriod"`
			CurrentPeriodS      json.RawMessage `json:"current_period"`
			MonthlyLimit        *flexCents      `json:"monthlyLimit"`
			MonthlyLimitS       *flexCents      `json:"monthly_limit"`
			Used                *flexCents      `json:"used"`
			BillingStart        *flexInstant    `json:"billingPeriodStart"`
			BillingStartS       *flexInstant    `json:"billing_period_start"`
			BillingEnd          *flexInstant    `json:"billingPeriodEnd"`
			BillingEndS         *flexInstant    `json:"billing_period_end"`
		} `json:"config"`
	}
	if json.Unmarshal(body, &doc) != nil || doc.Config == nil {
		return xaiConfig{}, false
	}
	raw := doc.Config
	config := xaiConfig{
		creditUsedPercent: firstFloat(raw.CreditUsagePercent, raw.CreditUsagePercentS),
		monthlyLimit:      firstFloat(raw.MonthlyLimit, raw.MonthlyLimitS),
		used:              firstFloat(raw.Used),
		billingStart:      flexInstantValue(raw.BillingStart, raw.BillingStartS),
		billingEnd:        flexInstantValue(raw.BillingEnd, raw.BillingEndS),
	}
	period := raw.CurrentPeriod
	if len(period) == 0 {
		period = raw.CurrentPeriodS
	}
	var span struct {
		Start *flexInstant `json:"start"`
		End   *flexInstant `json:"end"`
	}
	if json.Unmarshal(period, &span) == nil {
		config.periodStart = flexInstantValue(span.Start)
		config.periodEnd = flexInstantValue(span.End)
	}
	return config, true
}

func periodMinutes(start, end time.Time, fallback int) int {
	if !start.IsZero() && end.After(start) {
		if minutes := int(end.Sub(start).Minutes() + 0.5); minutes >= 1 {
			return minutes
		}
	}
	return fallback
}

func readKimi(account quotaAccount, call usageCall) []quotaWindow {
	endpoint := kimiUsageURL
	if account.baseURL != "" && onOwnDomain(account.baseURL, []string{"kimi.ai"}) {
		endpoint = kimiAIUsageURL
	}
	body, ok := call(usageRequest{Method: http.MethodGet, URL: endpoint, Header: map[string]string{
		"Authorization": "Bearer $TOKEN$",
	}})
	if !ok {
		return nil
	}
	return kimiQuotaFromUsage(body)
}

// kimiQuotaFromUsage reads the weekly quota and the shorter rate limits.
func kimiQuotaFromUsage(body []byte) []quotaWindow {
	type amount struct {
		Used      *flexFloat `json:"used"`
		Limit     *flexFloat `json:"limit"`
		Remaining *flexFloat `json:"remaining"`
		ResetTime string     `json:"resetTime"`
	}
	var doc struct {
		Usage  amount `json:"usage"`
		Limits []struct {
			Window struct {
				Duration *flexFloat `json:"duration"`
				TimeUnit string     `json:"timeUnit"`
			} `json:"window"`
			Detail amount `json:"detail"`
		} `json:"limits"`
	}
	if json.Unmarshal(body, &doc) != nil {
		return nil
	}
	var windows []quotaWindow
	seen := make(map[string]bool)
	add := func(raw amount, minutes int) {
		id := windowID(minutes)
		if raw.Limit == nil || *raw.Limit <= 0 || seen[id] {
			return
		}
		var left float64
		switch {
		case raw.Used != nil:
			left = float64(*raw.Limit - *raw.Used)
		case raw.Remaining != nil:
			left = float64(*raw.Remaining)
		default:
			return
		}
		seen[id] = true
		windows = append(windows, quotaWindow{
			ID:            id,
			Remaining:     remainingPercent(100 * left / float64(*raw.Limit)),
			ResetAt:       resetMillis(raw.ResetTime),
			PeriodMinutes: minutes,
		})
	}
	add(doc.Usage, 7*24*60)
	for _, limit := range doc.Limits {
		unit := map[string]int{"MINUTE": 1, "HOUR": 60, "DAY": 24 * 60}[strings.TrimPrefix(limit.Window.TimeUnit, "TIME_UNIT_")]
		if limit.Window.Duration == nil {
			continue
		}
		if minutes := int(*limit.Window.Duration) * unit; minutes >= 1 {
			add(limit.Detail, minutes)
		}
	}
	return windows
}

func readAntigravity(_ quotaAccount, call usageCall) []quotaWindow {
	// Cloud Code refuses clients that are not a recent Antigravity Hub.
	body, ok := call(usageRequest{Method: http.MethodPost, URL: antigravityUsageURL, Body: "{}", Header: map[string]string{
		"Authorization": "Bearer $TOKEN$",
		"Content-Type":  "application/json",
		"User-Agent":    "antigravity/hub/2.23.0 darwin/arm64",
	}})
	if !ok {
		return nil
	}
	return antigravityQuotaFromUsage(body)
}

// antigravityQuotaFromUsage reads the quota the Gemini models share. The
// Claude and GPT models have one of their own, and an account can stand in a
// pool only once.
func antigravityQuotaFromUsage(body []byte) []quotaWindow {
	type bucket struct {
		BucketID          string     `json:"bucketId"`
		RemainingFraction *flexFloat `json:"remainingFraction"`
		ResetTime         string     `json:"resetTime"`
	}
	var doc struct {
		Groups []struct {
			Buckets []bucket `json:"buckets"`
		} `json:"groups"`
		Buckets []bucket `json:"buckets"`
	}
	if json.Unmarshal(body, &doc) != nil {
		return nil
	}
	buckets := doc.Buckets
	for _, group := range doc.Groups {
		buckets = append(buckets, group.Buckets...)
	}
	var windows []quotaWindow
	for _, slot := range []struct {
		id      string
		minutes int
	}{{"gemini-5h", 5 * 60}, {"gemini-weekly", 7 * 24 * 60}} {
		for _, raw := range buckets {
			if !strings.EqualFold(raw.BucketID, slot.id) || raw.RemainingFraction == nil {
				continue
			}
			windows = append(windows, quotaWindow{
				ID:            windowID(slot.minutes),
				Remaining:     remainingPercent(100 * float64(*raw.RemainingFraction)),
				ResetAt:       resetMillis(raw.ResetTime),
				PeriodMinutes: slot.minutes,
			})
			break
		}
	}
	return windows
}

// pluginQuotaWindows reads the quota a plugin reports for an account it
// serves. Only its windows are read: group names can hold the account's
// email.
func pluginQuotaWindows(body []byte) []quotaWindow {
	var doc struct {
		Groups []struct {
			Buckets []struct {
				Window            string     `json:"window"`
				RemainingFraction *flexFloat `json:"remainingFraction"`
				ResetTime         string     `json:"resetTime"`
			} `json:"buckets"`
		} `json:"groups"`
	}
	if json.Unmarshal(body, &doc) != nil {
		return nil
	}
	var windows []quotaWindow
	seen := make(map[string]bool)
	for _, group := range doc.Groups {
		for _, bucket := range group.Buckets {
			minutes := namedWindowMinutes(bucket.Window)
			if bucket.RemainingFraction == nil || minutes < 1 || seen[windowID(minutes)] {
				continue
			}
			seen[windowID(minutes)] = true
			windows = append(windows, quotaWindow{
				ID:            windowID(minutes),
				Remaining:     remainingPercent(100 * float64(*bucket.RemainingFraction)),
				ResetAt:       resetMillis(bucket.ResetTime),
				PeriodMinutes: minutes,
			})
		}
	}
	return windows
}

// namedWindowMinutes is the length of a window named "weekly" or "5h"; zero
// when the name says none.
func namedWindowMinutes(name string) int {
	name = strings.ToLower(strings.TrimSpace(name))
	switch name {
	case "daily", "day":
		return 24 * 60
	case "weekly", "week":
		return 7 * 24 * 60
	case "monthly", "month":
		return 30 * 24 * 60
	}
	length, errParse := time.ParseDuration(name)
	if errParse != nil {
		return 0
	}
	return int(length / time.Minute)
}

// resetMillis reads an RFC 3339 reset time; zero when there is none.
func resetMillis(value string) int64 {
	parsed, errParse := time.Parse(time.RFC3339Nano, strings.TrimSpace(value))
	if errParse != nil {
		return 0
	}
	return parsed.UnixMilli()
}

// flexFloat is a number an endpoint may send as a JSON number or a string.
type flexFloat float64

func (f *flexFloat) UnmarshalJSON(raw []byte) error {
	value, errParse := strconv.ParseFloat(strings.Trim(strings.TrimSpace(string(raw)), `"`), 64)
	if errParse != nil || math.IsNaN(value) || math.IsInf(value, 0) {
		return strconv.ErrSyntax
	}
	*f = flexFloat(value)
	return nil
}

// firstFloat returns the first of values that is set, for fields an
// endpoint sends under either of two names.
func firstFloat[T ~float64](values ...*T) *float64 {
	for _, value := range values {
		if value != nil {
			plain := float64(*value)
			return &plain
		}
	}
	return nil
}

// flexCents is a cent amount: a flexFloat, or {"val": ...}.
type flexCents float64

func (f *flexCents) UnmarshalJSON(raw []byte) error {
	var plain flexFloat
	if plain.UnmarshalJSON(raw) == nil {
		*f = flexCents(plain)
		return nil
	}
	var wrapped struct {
		Val *flexFloat `json:"val"`
	}
	if json.Unmarshal(raw, &wrapped) == nil && wrapped.Val != nil {
		*f = flexCents(*wrapped.Val)
		return nil
	}
	return strconv.ErrSyntax
}

// flexInstant is a time sent as RFC 3339 or as Unix seconds.
type flexInstant time.Time

func (f *flexInstant) UnmarshalJSON(raw []byte) error {
	text := strings.Trim(strings.TrimSpace(string(raw)), `"`)
	if parsed, errParse := time.Parse(time.RFC3339Nano, text); errParse == nil {
		*f = flexInstant(parsed)
		return nil
	}
	if seconds, errParse := strconv.ParseFloat(text, 64); errParse == nil && seconds > 0 {
		*f = flexInstant(time.UnixMilli(int64(seconds * 1000)).UTC())
		return nil
	}
	return strconv.ErrSyntax
}

func flexInstantValue(values ...*flexInstant) time.Time {
	for _, value := range values {
		if value != nil {
			return time.Time(*value)
		}
	}
	return time.Time{}
}
