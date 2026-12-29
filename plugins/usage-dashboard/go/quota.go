package main

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"github.com/whexy/whexy-cpa-store/pluginkit/host"
)

const (
	// While readings arrive, an unchanged reading is kept this often, so the
	// page spreads a drop over the time since the last one, not over the
	// hours it stood still.
	quotaHeartbeat = 30 * time.Minute
	// A change in a window this long is kept at once: the page pools these.
	// Shorter windows change with every request and wait for the heartbeat.
	quotaLongWindowMinutes = 24 * 60
	// Reset instants derived from a time left move with the answer; a reset that moves further is a new window.
	quotaResetTolerance     = 5 * time.Minute
	quotaRemainingTolerance = 0.05
	// The page's default fortnight starts three days back.
	defaultQuotaHistory = 17 * 24 * time.Hour
)

// quotaProviderKnown reports whether every account of this provider is
// expected to have quota readings, so one without any is worth naming.
func quotaProviderKnown(provider string) bool {
	_, native := quotaSources[provider]
	return native || provider == "opencode-go"
}

// quotaWindow is one rate-limit window as its provider reported it.
type quotaWindow struct {
	// ID names the window by its length, "5h" or "7d", so the same window
	// from accounts on different plans pools together.
	ID string `json:"id"`
	// Remaining is the percentage left, 0 to 100.
	Remaining float64 `json:"remaining"`
	// ResetAt is in Unix milliseconds; zero when none was named.
	ResetAt       int64 `json:"reset_at,omitempty"`
	PeriodMinutes int   `json:"period_minutes"`
}

// quotaSample is one reading of an account's windows. Older history also
// holds readings taken from response headers, in the same form.
type quotaSample struct {
	// At is when the quota was asked for, in Unix milliseconds.
	At       int64         `json:"at"`
	Account  string        `json:"account"`
	Provider string        `json:"provider"`
	Windows  []quotaWindow `json:"windows"`
}

func windowID(minutes int) string {
	switch {
	case minutes%(24*60) == 0:
		return strconv.Itoa(minutes/(24*60)) + "d"
	case minutes%60 == 0:
		return strconv.Itoa(minutes/60) + "h"
	default:
		return strconv.Itoa(minutes) + "m"
	}
}

func remainingPercent(value float64) float64 {
	return math.Round(min(max(value, 0), 100)*10) / 10
}

// quotaSampleDue reports whether next adds to an account's history whose last
// kept sample is prev.
func quotaSampleDue(prev *quotaSample, next quotaSample) bool {
	if prev == nil {
		return true
	}
	// Rounds can overlap; an earlier reading is stale.
	if next.At <= prev.At {
		return false
	}
	if time.Duration(next.At-prev.At)*time.Millisecond >= quotaHeartbeat {
		return true
	}
	if len(prev.Windows) != len(next.Windows) {
		return true
	}
	for i, window := range next.Windows {
		before := prev.Windows[i]
		if before.ID != window.ID {
			return true
		}
		if time.Duration(absInt64(window.ResetAt-before.ResetAt))*time.Millisecond > quotaResetTolerance {
			return true
		}
		if window.PeriodMinutes >= quotaLongWindowMinutes && math.Abs(window.Remaining-before.Remaining) >= quotaRemainingTolerance {
			return true
		}
	}
	return false
}

func absInt64(value int64) int64 {
	if value < 0 {
		return -value
	}
	return value
}

// sortQuotaSamples orders samples by time and drops repeats of one account's
// instant, which a spill merged twice would leave.
func sortQuotaSamples(samples []quotaSample) []quotaSample {
	sort.Slice(samples, func(i, j int) bool {
		if samples[i].At != samples[j].At {
			return samples[i].At < samples[j].At
		}
		return samples[i].Account < samples[j].Account
	})
	out := samples[:0]
	for i, sample := range samples {
		if i > 0 && sample.At == samples[i-1].At && sample.Account == samples[i-1].Account {
			continue
		}
		out = append(out, sample)
	}
	return out
}

type quotaReportView struct {
	GeneratedAt time.Time          `json:"generated_at"`
	Accounts    []quotaAccountView `json:"accounts"`
}

type quotaAccountView struct {
	Key      string `json:"key"`
	Label    string `json:"label"`
	Provider string `json:"provider"`
	// ReadAt is when the quota was last read, in Unix milliseconds. It is
	// later than the last sample when readings since brought nothing new.
	ReadAt  int64             `json:"read_at,omitempty"`
	Samples []quotaSampleView `json:"samples"`
}

type quotaSampleView struct {
	At      int64         `json:"at"`
	Windows []quotaWindow `json:"windows"`
}

// quotaReport answers the quota route from live state.
func quotaReport(fromParam string) (quotaReportView, error) {
	now := time.Now()
	from := now.Add(-defaultQuotaHistory)
	if value := strings.TrimSpace(fromParam); value != "" {
		parsed, errParse := time.Parse(time.RFC3339, value)
		if errParse != nil {
			return quotaReportView{}, fmt.Errorf("from must be an RFC 3339 time, got %q", value)
		}
		from = parsed
	}
	active := activeStore()
	if active == nil {
		return quotaReportView{}, errStoreNotRunning
	}
	samples, saved := active.quotaSnapshot(from.UnixMilli())
	entries, errList := host.AuthList()
	return buildQuotaReport(now, samples, active.lastReadings(), saved, entries, errList == nil), nil
}

// buildQuotaReport lists the accounts CLIProxyAPI routes to, each with its
// samples, including those of known providers not read yet. Without the
// host's list it lists every account that has samples.
func buildQuotaReport(now time.Time, samples []quotaSample, readings map[string]quotaSample, saved map[string]accountInfo, entries []pluginapi.HostAuthFileEntry, listed bool) quotaReportView {
	accounts := make(map[string]*quotaAccountView)
	live := make(map[string]accountInfo)
	for _, entry := range entries {
		key := strings.TrimSpace(entry.AuthIndex)
		info := accountInfoFromEntry(entry)
		if key == "" || entry.Disabled {
			continue
		}
		live[key] = info
		if !quotaProviderKnown(info.Provider) {
			continue
		}
		accounts[key] = &quotaAccountView{Key: key, Provider: info.Provider, Samples: []quotaSampleView{}}
	}
	for _, sample := range samples {
		account := accounts[sample.Account]
		if account == nil {
			info, routed := live[sample.Account]
			if listed && !routed {
				continue
			}
			if !routed {
				info.Provider = sample.Provider
			}
			account = &quotaAccountView{Key: sample.Account, Provider: info.Provider, Samples: []quotaSampleView{}}
			accounts[sample.Account] = account
		}
		account.Samples = append(account.Samples, quotaSampleView{At: sample.At, Windows: sample.Windows})
	}
	view := quotaReportView{GeneratedAt: now, Accounts: make([]quotaAccountView, 0, len(accounts))}
	for key, account := range accounts {
		account.Label = accountName(key, live, saved).Label
		account.ReadAt = readings[key].At
		view.Accounts = append(view.Accounts, *account)
	}
	sort.Slice(view.Accounts, func(i, j int) bool {
		a, b := view.Accounts[i], view.Accounts[j]
		if a.Provider != b.Provider {
			return a.Provider < b.Provider
		}
		if a.Label != b.Label {
			return a.Label < b.Label
		}
		return a.Key < b.Key
	})
	return view
}
