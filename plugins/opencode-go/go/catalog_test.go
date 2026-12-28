package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"github.com/whexy/whexy-cpa-store/pluginkit/host/hosttest"
)

// The catalog is models.dev's with the workspace config applied: the config
// disables retired-model, models.dev deprecates old-model, and the plugin
// cannot speak Gemini's endpoint.
func TestFixtureCatalog(t *testing.T) {
	cat := fixtureCatalog(t)
	if cat.Workspace != "wrk_TEST000000000000000000000" {
		t.Fatalf("workspace = %q", cat.Workspace)
	}
	var ids []string
	byID := map[string]catalogModel{}
	for _, model := range cat.Models {
		ids = append(ids, model.UpstreamID)
		byID[model.UpstreamID] = model
	}
	if strings.Join(ids, ",") != "claude-haiku-5-5,deepseek-v4-flash,elsewhere,gpt-6-luna,kimi-k3,longcat-2.5-preview-free,qwen3.8-max" {
		t.Fatalf("ids = %v (disabled, deprecated and Gemini models must be skipped)", ids)
	}
	tests := []struct {
		id       string
		protocol sdktranslator.Format
		free     bool
	}{
		{"claude-haiku-5-5", sdktranslator.FormatClaude, false},
		{"qwen3.8-max", sdktranslator.FormatClaude, false},
		{"gpt-6-luna", sdktranslator.FormatOpenAIResponse, false},
		{"deepseek-v4-flash", sdktranslator.FormatOpenAI, false},
		{"kimi-k3", sdktranslator.FormatOpenAI, false},
		{"longcat-2.5-preview-free", sdktranslator.FormatOpenAI, true},
	}
	for _, tt := range tests {
		got := byID[tt.id]
		if got.Protocol != tt.protocol || got.Free != tt.free {
			t.Fatalf("%s = %+v", tt.id, got)
		}
	}
	luna := byID["gpt-6-luna"]
	if luna.ContextLength != 1050000 || luna.InputLimit != 922000 || luna.OutputLimit != 128000 || strings.Join(luna.InputModalities, ",") != "text,image,pdf" {
		t.Fatalf("gpt-6-luna = %+v", luna)
	}
}

// models.dev's opencode provider holds the pay-as-you-go (OpenCode Zen)
// models. Models the workspace disabled, deprecated ones and the API families
// the plugin cannot serve are dropped.
func TestFixtureZenCatalog(t *testing.T) {
	cat := fixtureCatalog(t)
	byID := map[string]catalogModel{}
	var ids []string
	for _, model := range cat.Zen {
		ids = append(ids, model.UpstreamID)
		byID[model.UpstreamID] = model
	}
	if strings.Join(ids, ",") != "claude-haiku-5-5,free-chat,free-messages,free-not-live,free-responses,gpt-6-luna,kimi-k3,no-cost,paid,tiered" {
		t.Fatalf("zen ids = %v (disabled, deprecated, Gemini and Mistral models must be skipped)", ids)
	}
	tests := []struct {
		id       string
		protocol sdktranslator.Format
		free     bool
	}{
		{"free-chat", sdktranslator.FormatOpenAI, true},
		{"claude-haiku-5-5", sdktranslator.FormatClaude, false},
		{"gpt-6-luna", sdktranslator.FormatOpenAIResponse, false},
		{"kimi-k3", sdktranslator.FormatOpenAI, false},
		{"paid", sdktranslator.FormatOpenAI, false},
		{"tiered", sdktranslator.FormatOpenAI, false},
		{"no-cost", sdktranslator.FormatOpenAI, false},
	}
	for _, tt := range tests {
		got := byID[tt.id]
		if got.Family != familyZen || got.Protocol != tt.protocol || got.Free != tt.free {
			t.Fatalf("%s = %+v", tt.id, got)
		}
	}
}

// A Zen model keeps its own prefix and reaches the pay-as-you-go paths, and
// only the models the page turned on resolve at all.
func TestZenRoutes(t *testing.T) {
	cat := fixtureCatalog(t)
	cfg := settings{BaseURL: defaultBaseURL, ModelPrefix: defaultModelPrefix, ZenModels: []string{"kimi-k3", "gpt-6-luna", "claude-haiku-5-5"}}
	tests := []struct {
		model    string
		upstream string
		endpoint string
	}{
		{"opencode/kimi-k3", "kimi-k3", "https://opencode.ai/inference/openai/v1/chat/completions"},
		{"opencode/gpt-6-luna", "gpt-6-luna", "https://opencode.ai/inference/openai/v1/responses"},
		{"opencode/claude-haiku-5-5", "claude-haiku-5-5", "https://opencode.ai/inference/anthropic/v1/messages"},
	}
	for _, tt := range tests {
		model, ok := cat.find(cfg, tt.model, familyZen)
		if !ok || model.Family != familyZen {
			t.Fatalf("%s -> %+v %v", tt.model, model, ok)
		}
		route := model.route(cfg)
		if route.Endpoint != tt.endpoint || route.ID != tt.model || route.UpstreamID != tt.upstream {
			t.Fatalf("route = %+v", route)
		}
	}
	// The same upstream ID still routes to the Go gateway under its own prefix.
	if route, ok := cat.find(cfg, "opencode-go/kimi-k3", familyGo); !ok || route.Family != familyGo {
		t.Fatalf("go model = %+v %v", route, ok)
	}
	// Each family's auth resolves only its own models, so a shared bare ID
	// reaches the gateway of the auth CPA picked.
	if model, ok := cat.find(cfg, "kimi-k3", familyZen); !ok || model.Family != familyZen {
		t.Fatalf("bare kimi-k3 on the Zen auth = %+v %v", model, ok)
	}
	if model, ok := cat.find(cfg, "kimi-k3(high)", familyGo); !ok || model.Family != familyGo {
		t.Fatalf("bare kimi-k3 on the Go auth = %+v %v", model, ok)
	}
	if _, ok := cat.find(cfg, "opencode-go/kimi-k3", familyZen); ok {
		t.Fatal("the Zen auth resolved a Go model")
	}
	if _, ok := cat.find(cfg, "opencode/kimi-k3", familyGo); ok {
		t.Fatal("the Go auth resolved a Zen model")
	}
	// A Zen model the page has not turned on does not resolve.
	if _, ok := cat.find(cfg, "opencode/free-chat", familyZen); ok {
		t.Fatal("a Zen model that is not enabled resolved")
	}
	// A mirror moves both gateways, since the Zen base is the Go base without
	// its Go path.
	mirror := settings{BaseURL: "https://mirror.test/x/go", ModelPrefix: defaultModelPrefix, ZenModels: []string{"kimi-k3"}}
	model, ok := cat.find(mirror, "opencode/kimi-k3", familyZen)
	if !ok || model.route(mirror).Endpoint != "https://mirror.test/x/openai/v1/chat/completions" {
		t.Fatalf("mirrored route = %+v %v", model, ok)
	}
}

// A Zen catalog base that names no protocol family would aim the request at
// a path the gateway does not serve it from, so the model's protocol decides.
func TestZenEndpointRebasing(t *testing.T) {
	cfg := defaultSettings()
	cases := []struct {
		base     string
		protocol sdktranslator.Format
		want     string
	}{
		{"https://opencode.ai/inference/openai/v1", sdktranslator.FormatOpenAI, "https://opencode.ai/inference/openai/v1/chat/completions"},
		{"https://opencode.ai/inference/openai/v1", sdktranslator.FormatOpenAIResponse, "https://opencode.ai/inference/openai/v1/responses"},
		{"https://opencode.ai/inference/anthropic/v1", sdktranslator.FormatClaude, "https://opencode.ai/inference/anthropic/v1/messages"},
		{"https://opencode.ai/inference/v1", sdktranslator.FormatOpenAI, "https://opencode.ai/inference/openai/v1/chat/completions"},
		{"https://opencode.ai/inference/go/openai/v1", sdktranslator.FormatOpenAI, "https://opencode.ai/inference/openai/v1/chat/completions"},
		{"https://elsewhere.test/v1", sdktranslator.FormatOpenAI, "https://opencode.ai/inference/openai/v1/chat/completions"},
		{"", sdktranslator.FormatClaude, "https://opencode.ai/inference/anthropic/v1/messages"},
	}
	for _, tt := range cases {
		if got := endpointFor(cfg, familyZen, tt.protocol, tt.base); got != tt.want {
			t.Fatalf("zen %q %s -> %s, want %s", tt.base, tt.protocol, got, tt.want)
		}
	}
	// The Go gateway serves every protocol under its own subtree, so any
	// other opencode.ai base is ignored and any Go base is kept.
	if got := endpointFor(cfg, familyGo, sdktranslator.FormatClaude, "https://opencode.ai/inference/openai/v1"); got != "https://opencode.ai/inference/go/anthropic/v1/messages" {
		t.Fatalf("go foreign base -> %s", got)
	}
	if got := endpointFor(cfg, familyGo, sdktranslator.FormatClaude, "https://opencode.ai/inference/go/anthropic/v1"); got != "https://opencode.ai/inference/go/anthropic/v1/messages" {
		t.Fatalf("go own base -> %s", got)
	}
}

// Only the Zen models the page turned on are registered with CPA, each
// family's with its own auths, and every model's route stays inside its own
// gateway.
func TestZenServingIsOptIn(t *testing.T) {
	cat := fixtureCatalog(t)
	ids := func(cfg settings, family modelFamily) string {
		var out []string
		for _, info := range cat.modelInfos(cfg, family) {
			out = append(out, info.ID)
		}
		return strings.Join(out, ",")
	}
	const goIDs = "opencode-go/claude-haiku-5-5,opencode-go/deepseek-v4-flash,opencode-go/elsewhere,opencode-go/gpt-6-luna,opencode-go/kimi-k3,opencode-go/longcat-2.5-preview-free,opencode-go/qwen3.8-max"
	if got := ids(defaultSettings(), familyGo); got != goIDs {
		t.Fatalf("Go models = %s", got)
	}
	if got := ids(defaultSettings(), familyZen); got != "" {
		t.Fatalf("Zen models without any enabled = %s", got)
	}
	cfg := defaultSettings()
	cfg.ZenModels = []string{"KIMI-K3", "gpt-6-luna"}
	const zenIDs = "opencode/gpt-6-luna,opencode/kimi-k3"
	if got := ids(cfg, familyGo); got != goIDs {
		t.Fatalf("Go models with Zen enabled = %s", got)
	}
	if got := ids(cfg, familyZen); got != zenIDs {
		t.Fatalf("Zen models = %s\nwant %s", got, zenIDs)
	}
	if got := strings.Join(cat.exposedIDs(cfg, familyZen), ","); got != zenIDs {
		t.Fatalf("exposed IDs = %s\nwant %s", got, zenIDs)
	}
	for _, family := range families {
		for _, info := range cat.modelInfos(cfg, family) {
			model, ok := cat.find(cfg, info.ID, family)
			if !ok || model.Family != family {
				t.Fatalf("%s does not resolve for %s: %+v", info.ID, family, model)
			}
			root := defaultBaseURL + "/"
			if model.Family == familyZen {
				root = defaultZenBaseURL + "/"
			}
			if route := model.route(cfg); !strings.HasPrefix(route.Endpoint, root) {
				t.Fatalf("%s routes outside its gateway: %s", info.ID, route.Endpoint)
			}
		}
	}
	// Turning a Zen model off changes the Zen fingerprint alone, so the next
	// refresh rewrites the auth files and CPA registers the list again.
	before, goBefore := cat.fingerprint(cfg, familyZen), cat.fingerprint(cfg, familyGo)
	cfg.ZenModels = []string{"KIMI-K3"}
	if after := cat.fingerprint(cfg, familyZen); after == before {
		t.Fatal("fingerprint ignores the Zen model set")
	}
	if cat.fingerprint(cfg, familyGo) != goBefore {
		t.Fatal("the Go fingerprint depends on the Zen model set")
	}
}

// disable_prefix lists the models of every family under their bare ID
// only, and each family's auth still resolves its own models alone. A model
// of two families, such as kimi-k3 of Go and Zen, is registered by both
// families' auths, and CPA routes between them by priority and weight.
func TestDisablePrefixServesEveryFamilyBare(t *testing.T) {
	cat := fixtureCatalog(t)
	free, errFree := parseFreeCatalog(readFixture(t, "models_dev.json"), nil)
	if errFree != nil {
		t.Fatal(errFree)
	}
	cat.Free = free.Free
	cfg := defaultSettings()
	cfg.ZenModels = []string{"kimi-k3", "gpt-6-luna"}
	cfg.DisablePrefix = true
	for _, family := range families {
		ids := cat.exposedIDs(cfg, family)
		if len(ids) == 0 {
			t.Fatalf("%s serves nothing", family)
		}
		for _, id := range ids {
			if strings.Contains(id, "/") {
				t.Fatalf("%s lists %s", family, id)
			}
			if model, ok := cat.find(cfg, id, family); !ok || model.Family != family || model.UpstreamID != id {
				t.Fatalf("%s does not resolve for %s: %+v", id, family, model)
			}
		}
	}
	if !slices.Contains(cat.exposedIDs(cfg, familyGo), "kimi-k3") || !slices.Contains(cat.exposedIDs(cfg, familyZen), "kimi-k3") {
		t.Fatal("kimi-k3 is not listed by both Go and Zen")
	}
	if model, _ := cat.find(cfg, "kimi-k3", familyZen); model.route(cfg).Endpoint != "https://opencode.ai/inference/openai/v1/chat/completions" {
		t.Fatalf("bare kimi-k3 on the Zen auth routes to %s", model.route(cfg).Endpoint)
	}
}

func TestEmbeddedSnapshotMatchesVerifiedProtocols(t *testing.T) {
	useCatalogStore(t)
	if strings.Contains(string(modelsDevSnapshotJSON), "wrk_") || strings.Contains(string(modelsDevSnapshotJSON), "oc_sk_") {
		t.Fatal("snapshot carries workspace IDs or keys")
	}
	snapshot, errParse := parseModelsDev(modelsDevSnapshotJSON)
	if errParse != nil {
		t.Fatal(errParse)
	}
	cat := buildCatalog(snapshot, workspaceConfig{})
	if len(cat.Models) < 20 || len(cat.Zen) < 40 || cat.Workspace != "" {
		t.Fatalf("snapshot = %d Go and %d Zen models, workspace %q", len(cat.Models), len(cat.Zen), cat.Workspace)
	}
	// Protocol table verified live (knowledge: go-gateway-api.md).
	want := map[string]sdktranslator.Format{
		"deepseek-v4.1-flash":        sdktranslator.FormatOpenAI,
		"glm-5.3":                    sdktranslator.FormatOpenAI,
		"kimi-k3":                    sdktranslator.FormatOpenAI,
		"step-5-preview":             sdktranslator.FormatOpenAI,
		"gpt-6-luna":                 sdktranslator.FormatOpenAIResponse,
		"gpt-5.6-luna":               sdktranslator.FormatOpenAIResponse,
		"grok-4.7":                   sdktranslator.FormatOpenAIResponse,
		"muse-spark-1.3-contributor": sdktranslator.FormatOpenAIResponse,
		"claude-haiku-5-5":           sdktranslator.FormatClaude,
		"minimax-m3":                 sdktranslator.FormatClaude,
		"qwen3.7-plus":               sdktranslator.FormatClaude,
		"qwen3.8-max":                sdktranslator.FormatClaude,
	}
	cfg := defaultSettings()
	for id, protocol := range want {
		model, ok := cat.find(cfg, id, familyGo)
		if !ok || model.Protocol != protocol {
			t.Fatalf("%s = %+v, want %s", id, model, protocol)
		}
		if route := model.route(cfg); !strings.HasPrefix(route.Endpoint, defaultBaseURL+"/") {
			t.Fatalf("%s routes outside the Go gateway: %s", id, route.Endpoint)
		}
	}
	// The Go gateway serves Gemini on an endpoint the plugin does not speak,
	// and models.dev deprecates models OpenCode's client no longer offers.
	for _, id := range []string{"gemini-4-argon-contributor", "minimax-m2.7", "space-bunny"} {
		if _, ok := cat.find(cfg, id, familyGo); ok {
			t.Fatalf("%s is listed", id)
		}
	}
	for _, model := range cat.Zen {
		if strings.HasPrefix(model.UpstreamID, "gemini-") {
			t.Fatalf("zen lists %s", model.UpstreamID)
		}
	}
	if _, source := modelsDev.cached(); source != catalogSnapshot {
		t.Fatalf("cold models.dev cache served %s", source)
	}
	cold, source := catalogs.cached("any")
	if source != catalogDefault || len(cold.Models) != len(cat.Models) || len(cold.Zen) != len(cat.Zen) {
		t.Fatalf("cold store served %s with %d models", source, len(cold.Models))
	}
}

func TestRoutes(t *testing.T) {
	cat := fixtureCatalog(t)
	tests := []struct {
		name     string
		cfg      settings
		model    string
		endpoint string
		id       string
	}{
		{"chat default", defaultSettings(), "kimi-k3", "https://opencode.ai/inference/go/openai/v1/chat/completions", "opencode-go/kimi-k3"},
		{"responses default", defaultSettings(), "gpt-6-luna", "https://opencode.ai/inference/go/openai/v1/responses", "opencode-go/gpt-6-luna"},
		{"messages default", defaultSettings(), "claude-haiku-5-5", "https://opencode.ai/inference/go/anthropic/v1/messages", "opencode-go/claude-haiku-5-5"},
		{"custom base", settings{BaseURL: "http://mirror.test/go", ModelPrefix: "go"}, "qwen3.8-max", "http://mirror.test/go/anthropic/v1/messages", "go/qwen3.8-max"},
		{"non-Go catalog base", defaultSettings(), "elsewhere", "https://opencode.ai/inference/go/openai/v1/chat/completions", "opencode-go/elsewhere"},
		{"no prefix", settings{BaseURL: defaultBaseURL}, "kimi-k3", "https://opencode.ai/inference/go/openai/v1/chat/completions", "kimi-k3"},
		{"prefix disabled", settings{BaseURL: defaultBaseURL, ModelPrefix: "go", DisablePrefix: true}, "kimi-k3", "https://opencode.ai/inference/go/openai/v1/chat/completions", "kimi-k3"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			model, ok := cat.find(tt.cfg, tt.model, familyGo)
			if !ok {
				t.Fatalf("%s not found", tt.model)
			}
			route := model.route(tt.cfg)
			if route.Endpoint != tt.endpoint || route.ID != tt.id || route.UpstreamID != tt.model {
				t.Fatalf("route = %+v", route)
			}
		})
	}
}

func TestCatalogFindAcceptsExposedBareAndSuffixedIDs(t *testing.T) {
	cat := fixtureCatalog(t)
	cfg := defaultSettings()
	for _, requested := range []string{"opencode-go/kimi-k3", "kimi-k3", "opencode-go/kimi-k3(high)", " kimi-k3(8192) "} {
		if model, ok := cat.find(cfg, requested, familyGo); !ok || model.UpstreamID != "kimi-k3" {
			t.Fatalf("%q -> %+v %v", requested, model, ok)
		}
	}
	for _, requested := range []string{"other/kimi-k3", "kimi-k9", "retired-model"} {
		if _, ok := cat.find(cfg, requested, familyGo); ok {
			t.Fatalf("%q resolved", requested)
		}
	}
}

// disable_prefix changes the IDs CPA registers, not the ones the executor
// resolves: the configured prefix is still recognised, and no other one is.
func TestCatalogFindWithPrefixDisabled(t *testing.T) {
	cat := fixtureCatalog(t)
	cfg := settings{BaseURL: defaultBaseURL, ModelPrefix: "go", DisablePrefix: true}
	for _, requested := range []string{"kimi-k3", "kimi-k3(high)", "go/kimi-k3"} {
		if model, ok := cat.find(cfg, requested, familyGo); !ok || model.UpstreamID != "kimi-k3" {
			t.Fatalf("%q -> %+v %v", requested, model, ok)
		}
	}
	if _, ok := cat.find(cfg, "opencode-go/kimi-k3", familyGo); ok {
		t.Fatal("a prefix other than the configured one resolved")
	}
}

func TestModelInfos(t *testing.T) {
	cat := fixtureCatalog(t)
	infos := cat.modelInfos(defaultSettings(), familyGo)
	var haiku, kimi pluginapi.ModelInfo
	for _, info := range infos {
		switch info.Name {
		case "claude-haiku-5-5":
			haiku = info
		case "kimi-k3":
			kimi = info
		}
	}
	if haiku.ID != "opencode-go/claude-haiku-5-5" || haiku.DisplayName != "Claude Haiku 5.5" || haiku.OwnedBy != "opencode-go" || haiku.Object != "model" {
		t.Fatalf("haiku = %+v", haiku)
	}
	if haiku.ContextLength != 1000000 || haiku.InputTokenLimit != 1000000 || haiku.MaxCompletionTokens != 128000 || haiku.OutputTokenLimit != 128000 {
		t.Fatalf("haiku limits = %+v", haiku)
	}
	if strings.Join(kimi.SupportedInputModalities, ",") != "text,image,video" || strings.Join(kimi.SupportedOutputModalities, ",") != "text" {
		t.Fatalf("kimi modalities = %+v", kimi)
	}
}

func TestModelInfosAndExposedIDsPerMode(t *testing.T) {
	cat := fixtureCatalog(t)
	all := "claude-haiku-5-5,deepseek-v4-flash,elsewhere,gpt-6-luna,kimi-k3,longcat-2.5-preview-free,qwen3.8-max"
	prefixed := "opencode-go/" + strings.ReplaceAll(all, ",", ",opencode-go/")
	disabled := []string{"KIMI-K3", "gpt-6-luna", "not-in-catalog"}
	tests := []struct {
		name string
		cfg  settings
		want string
	}{
		{"prefixed", defaultSettings(), prefixed},
		{"bare", settings{BaseURL: defaultBaseURL, ModelPrefix: "go", DisablePrefix: true}, all},
		{"prefixed with disabled models", settings{BaseURL: defaultBaseURL, ModelPrefix: defaultModelPrefix, DisabledModels: disabled},
			"opencode-go/claude-haiku-5-5,opencode-go/deepseek-v4-flash,opencode-go/elsewhere,opencode-go/longcat-2.5-preview-free,opencode-go/qwen3.8-max"},
		{"bare with disabled models", settings{BaseURL: defaultBaseURL, ModelPrefix: defaultModelPrefix, DisablePrefix: true, DisabledModels: disabled},
			"claude-haiku-5-5,deepseek-v4-flash,elsewhere,longcat-2.5-preview-free,qwen3.8-max"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var ids []string
			for _, info := range cat.modelInfos(tt.cfg, familyGo) {
				ids = append(ids, info.ID)
			}
			if strings.Join(ids, ",") != tt.want {
				t.Fatalf("model infos = %v\nwant %s", ids, tt.want)
			}
			if got := strings.Join(cat.exposedIDs(tt.cfg, familyGo), ","); got != tt.want {
				t.Fatalf("exposed IDs = %s\nwant %s", got, tt.want)
			}
		})
	}
}

func TestFetchRequests(t *testing.T) {
	doer := &fakeDoer{respond: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		if req.URL == modelsDevURL {
			return jsonResponse(200, readFixture(t, "models_dev.json")), nil
		}
		return jsonResponse(200, readFixture(t, "config.json")), nil
	}}
	cfg := settings{BaseURL: "https://opencode.ai/inference/go", UserAgent: "ua/1"}
	config, errFetch := fetchWorkspaceConfig(context.Background(), doer, cfg, testKeyA)
	if errFetch != nil || config.Workspace != "wrk_TEST000000000000000000000" {
		t.Fatalf("config = %+v, %v", config, errFetch)
	}
	req := doer.requests[0]
	if req.Method != http.MethodGet || req.URL != "https://opencode.ai/console/api/v2/config" {
		t.Fatalf("request = %s %s", req.Method, req.URL)
	}
	if req.Headers.Get("Authorization") != "Bearer "+testKeyA || req.Headers.Get("User-Agent") != "ua/1" {
		t.Fatalf("headers = %v", req.Headers)
	}
	if got := configURL(settings{BaseURL: "http://mirror.test:8080/x/go"}); got != "http://mirror.test:8080/console/api/v2/config" {
		t.Fatalf("config url = %q", got)
	}
	// models.dev is public and the same for every credential.
	if _, errFetch := fetchModelsDev(context.Background(), doer, cfg); errFetch != nil {
		t.Fatal(errFetch)
	}
	req = doer.requests[1]
	if req.Method != http.MethodGet || req.URL != "https://models.dev/api.json" || req.Headers.Get("Authorization") != "" || req.Headers.Get("User-Agent") != "ua/1" {
		t.Fatalf("models.dev request = %s %s %v", req.Method, req.URL, req.Headers)
	}
}

func TestFetchWorkspaceConfigErrors(t *testing.T) {
	doer := &fakeDoer{respond: func(pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		resp := jsonResponse(401, []byte(`{"type":"error","error":{"type":"AuthError","message":"Invalid API key `+testKeyA+`"}}`))
		resp.Headers.Set("x-opencode-log-id", "log-x")
		return resp, nil
	}}
	_, errFetch := fetchWorkspaceConfig(context.Background(), doer, defaultSettings(), testKeyA)
	var upstream *upstreamError
	if !errors.As(errFetch, &upstream) || upstream.Status != 401 || upstream.Type != "AuthError" || upstream.LogID != "log-x" {
		t.Fatalf("err = %#v", errFetch)
	}
	if strings.Contains(errFetch.Error(), testKeyA) {
		t.Fatalf("error leaks key: %v", errFetch)
	}
	if _, errParse := parseWorkspaceConfig([]byte(`{"providers":{"opencode":{"models":{}}}}`)); errParse == nil {
		t.Fatal("a config without the Go provider was accepted")
	}
	for _, raw := range []string{`{"opencode":{"models":{"kimi-k3":{}}}}`, `{"opencode-go":{"models":{"kimi-k3":{}}}}`, `[]`} {
		if _, errParse := parseModelsDev([]byte(raw)); errParse == nil {
			t.Fatalf("models.dev %s was accepted", raw)
		}
	}
}

// A workspace config with no models changes nothing, which is what the
// Console sends a Go workspace that sets no overrides: every models.dev model
// the plugin can serve is listed.
func TestBuildCatalogWithEmptyConfig(t *testing.T) {
	config, errParse := parseWorkspaceConfig([]byte(`{"providers":{"opencode-go":{"name":"OpenCode Go","headers":{"x-opencode-org-id":"wrk_EMPTY"},"models":{}}}}`))
	if errParse != nil {
		t.Fatal(errParse)
	}
	cat := buildCatalog(fixtureModelsDev(t), config)
	ids := func(models []catalogModel) string {
		var out []string
		for _, model := range models {
			out = append(out, model.UpstreamID)
		}
		return strings.Join(out, ",")
	}
	if cat.Workspace != "wrk_EMPTY" || ids(cat.Models) != "claude-haiku-5-5,deepseek-v4-flash,elsewhere,gpt-6-luna,kimi-k3,longcat-2.5-preview-free,qwen3.8-max,retired-model" {
		t.Fatalf("go = %s, workspace %q", ids(cat.Models), cat.Workspace)
	}
	if ids(cat.Zen) != "claude-haiku-5-5,free-chat,free-messages,free-not-live,free-responses,glm-5.3,gpt-6-luna,kimi-k3,no-cost,paid,tiered" {
		t.Fatalf("zen = %s", ids(cat.Zen))
	}
}

// Each field the workspace config sets for a model replaces models.dev's,
// limits one by one and the cost whole, and a model only the config lists
// is served from the config alone.
func TestBuildCatalogAppliesConfig(t *testing.T) {
	config, errParse := parseWorkspaceConfig([]byte(`{"providers":{
		"opencode-go":{"headers":{"x-opencode-org-id":"wrk_TEST"},"models":{
			"kimi-k3":{"name":"Kimi K3 Workspace","package":"aisdk:@ai-sdk/anthropic","settings":{"baseURL":"https://opencode.ai/inference/go/anthropic/v1"},"limit":{"output":64000},"capabilities":{"input":["text"]}},
			"gpt-6-luna":{"package":"aisdk:@ai-sdk/openai-compatible"},
			"deepseek-v4-flash":{"cost":[{"input":0,"output":0,"cache":{"read":0}},{"input":0,"output":0,"tier":{"type":"context","size":200000}}]},
			"longcat-2.5-preview-free":{"cost":{"input":1,"output":2}},
			"qwen3.8-max":{"disabled":true},
			"old-model":{"name":"Old Model"},
			"console-only":{"name":"Console Only","limit":{"context":1000,"output":100}},
			"image-only":{"capabilities":{"output":["image"]}}
		}},
		"opencode":{"package":"aisdk:@ai-sdk/openai-compatible","models":{"gpt-6-luna":{}}}
	}}`))
	if errParse != nil {
		t.Fatal(errParse)
	}
	cat := buildCatalog(fixtureModelsDev(t), config)
	cfg := defaultSettings()
	cfg.ZenModels = []string{"gpt-6-luna", "claude-haiku-5-5"}
	model := func(id string, family modelFamily) catalogModel {
		t.Helper()
		found, ok := cat.find(cfg, id, family)
		if !ok {
			t.Fatalf("%s %s is not listed", family, id)
		}
		return found
	}

	kimi := model("kimi-k3", familyGo)
	if kimi.Name != "Kimi K3 Workspace" || kimi.Protocol != sdktranslator.FormatClaude || kimi.ContextLength != 1048576 || kimi.OutputLimit != 64000 ||
		strings.Join(kimi.InputModalities, ",") != "text" || strings.Join(kimi.OutputModalities, ",") != "text" {
		t.Fatalf("kimi-k3 = %+v", kimi)
	}
	if got := kimi.route(cfg).Endpoint; got != "https://opencode.ai/inference/go/anthropic/v1/messages" {
		t.Fatalf("kimi-k3 routes to %s", got)
	}
	if luna := model("gpt-6-luna", familyGo); luna.Protocol != sdktranslator.FormatOpenAI || luna.route(cfg).Endpoint != "https://opencode.ai/inference/go/openai/v1/chat/completions" {
		t.Fatalf("gpt-6-luna = %+v", luna)
	}
	// A cost tier's size is not a price.
	if !model("deepseek-v4-flash", familyGo).Free || model("longcat-2.5-preview-free", familyGo).Free {
		t.Fatal("the config's prices did not replace models.dev's")
	}
	if _, ok := cat.find(cfg, "qwen3.8-max", familyGo); ok {
		t.Fatal("a model the config disables is listed")
	}
	// A model only the config lists, or one models.dev deprecates, takes the
	// provider's package and base.
	for _, id := range []string{"console-only", "old-model"} {
		if got := model(id, familyGo); got.Protocol != sdktranslator.FormatOpenAI || got.BaseURL != "https://opencode.ai/inference/go/openai/v1" {
			t.Fatalf("%s = %+v", id, got)
		}
	}
	if only := model("console-only", familyGo); only.Name != "Console Only" || only.ContextLength != 1000 || only.OutputLimit != 100 {
		t.Fatalf("console-only = %+v", only)
	}
	if _, ok := cat.find(cfg, "image-only", familyGo); ok {
		t.Fatal("a model without text output is listed")
	}
	// A provider package replaces the own package of the models the config
	// lists, and only theirs.
	if got := model("gpt-6-luna", familyZen); got.Protocol != sdktranslator.FormatOpenAI {
		t.Fatalf("zen gpt-6-luna = %+v", got)
	}
	if got := model("claude-haiku-5-5", familyZen); got.Protocol != sdktranslator.FormatClaude {
		t.Fatalf("zen claude-haiku-5-5 = %+v", got)
	}
}

// The Go gateway serves Gemini models on an endpoint the plugin does not
// speak, so they are dropped there as on Zen, whatever the config names.
func TestGeminiIsDroppedOnGo(t *testing.T) {
	config, errParse := parseWorkspaceConfig([]byte(`{"providers":{"opencode-go":{"models":{"gemini-4-argon-contributor":{"name":"Argon"}}}}}`))
	if errParse != nil {
		t.Fatal(errParse)
	}
	cat := buildCatalog(fixtureModelsDev(t), config)
	for _, family := range []modelFamily{familyGo, familyZen} {
		for _, id := range []string{"gemini-4-argon-contributor", "gemini-3.5-flash"} {
			if model, ok := cat.find(defaultSettings(), id, family); ok {
				t.Fatalf("%s lists %+v", family, model)
			}
		}
	}
	for pkg, want := range map[string]bool{
		"aisdk:@ai-sdk/google":       false,
		"@ai-sdk/google":             false,
		"@ai-sdk/mistral":            false,
		"":                           false,
		"aisdk:@ai-sdk/anthropic":    true,
		"@ai-sdk/openai":             true,
		" @ai-sdk/openai-compatible": true,
	} {
		if _, ok := protocolForPackage(pkg); ok != want {
			t.Fatalf("%q served = %v", pkg, ok)
		}
	}
}

// models.dev is read once per TTL for every credential. A failed read keeps
// the last catalog read, then the embedded snapshot, and so does a read that
// lists no Go model, which would otherwise empty the Go list.
func TestModelsDevStoreFallbacks(t *testing.T) {
	fixture := readFixture(t, "models_dev.json")
	var answer func() (pluginapi.HTTPResponse, error)
	doer := &fakeDoer{respond: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		if req.URL != modelsDevURL {
			t.Errorf("unexpected request %s", req.URL)
		}
		return answer()
	}}
	ok := func() (pluginapi.HTTPResponse, error) { return jsonResponse(200, fixture), nil }
	now := time.Date(2026, 10, 22, 0, 0, 0, 0, time.UTC)
	store := newModelsDevStore()
	store.now = func() time.Time { return now }
	cfg := defaultSettings()

	answer = func() (pluginapi.HTTPResponse, error) {
		return pluginapi.HTTPResponse{}, errors.New("connection refused")
	}
	doc, source, errFetch := store.get(context.Background(), doer, cfg)
	if source != catalogSnapshot || errFetch == nil || len(doc.Go.Models) < 20 {
		t.Fatalf("cold + failing = %s %v", source, errFetch)
	}
	answer = ok
	if doc, source, errFetch := store.get(context.Background(), doer, cfg); source != catalogFresh || errFetch != nil || len(doc.Go.Models) != 10 {
		t.Fatalf("first = %s %v", source, errFetch)
	}
	if _, source, _ := store.get(context.Background(), doer, cfg); source != catalogCached || len(doer.requests) != 2 {
		t.Fatalf("within ttl = %s after %d requests", source, len(doer.requests))
	}
	now = now.Add(catalogTTL)
	for _, failure := range []func() (pluginapi.HTTPResponse, error){
		func() (pluginapi.HTTPResponse, error) { return jsonResponse(503, nil), nil },
		func() (pluginapi.HTTPResponse, error) {
			return jsonResponse(200, []byte(`{"opencode":{"models":{"kimi-k3":{}}}}`)), nil
		},
	} {
		answer = failure
		if doc, source, errFetch := store.get(context.Background(), doer, cfg); source != catalogStale || errFetch == nil || len(doc.Go.Models) != 10 {
			t.Fatalf("expired + failing = %s %v", source, errFetch)
		}
	}
	answer = ok
	if _, source, _ := store.get(context.Background(), doer, cfg); source != catalogFresh {
		t.Fatalf("recovered = %s", source)
	}
}

// The workspace config is read per credential. A failed read keeps the
// credential's previous config, then the last config any credential read,
// then none, each applied to models.dev's current catalog.
func TestCatalogStoreFallbacks(t *testing.T) {
	config := readFixture(t, "config.json")
	failing := false
	doer := &fakeDoer{respond: func(pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		if failing {
			return pluginapi.HTTPResponse{}, errors.New("connection refused")
		}
		return jsonResponse(200, config), nil
	}}
	now := time.Date(2026, 10, 12, 0, 0, 0, 0, time.UTC)
	store := newCatalogStore()
	store.now = func() time.Time { return now }
	cfg := defaultSettings()
	base := fixtureModelsDev(t)
	keyA := keyCredential(keyEntry{ID: keyIDFor(testKeyA), APIKey: testKeyA})
	keyB := keyCredential(keyEntry{ID: keyIDFor(testKeyB), APIKey: testKeyB})
	listsRetired := func(cat catalog) bool {
		_, ok := cat.find(cfg, "retired-model", familyGo)
		return ok
	}

	if _, source, errFetch := store.forKey(context.Background(), doer, cfg, keyA, base); source != catalogFresh || errFetch != nil {
		t.Fatalf("first = %s %v", source, errFetch)
	}
	if _, source, _ := store.forKey(context.Background(), doer, cfg, keyA, base); source != catalogCached || len(doer.requests) != 1 {
		t.Fatalf("within ttl = %s after %d requests", source, len(doer.requests))
	}
	now = now.Add(catalogTTL)
	failing = true
	cat, source, errFetch := store.forKey(context.Background(), doer, cfg, keyA, base)
	if source != catalogStale || errFetch == nil || cat.Workspace != "wrk_TEST000000000000000000000" || listsRetired(cat) {
		t.Fatalf("expired + failing = %s %v", source, errFetch)
	}
	if cat, source, _ := store.forKey(context.Background(), doer, cfg, keyB, base); source != catalogLastGood || listsRetired(cat) {
		t.Fatalf("new key while failing = %s", source)
	}
	if cat, source, _ := newCatalogStore().forKey(context.Background(), doer, cfg, keyB, base); source != catalogDefault || cat.Workspace != "" || !listsRetired(cat) {
		t.Fatalf("cold store while failing = %s", source)
	}
	failing = false
	if _, source, _ := store.forKey(context.Background(), doer, cfg, keyA, base); source != catalogFresh {
		t.Fatalf("recovered = %s", source)
	}
}

// Each source falls back on its own: while models.dev fails, the workspace
// config just read applies to the last models.dev catalog read; while the
// Console fails, the credential's last config applies to models.dev's new
// catalog.
func TestCatalogForKeepsEachSourcesFallback(t *testing.T) {
	useCatalogStore(t)
	cfg := defaultSettings()
	cred := keyCredential(keyEntry{ID: keyIDFor(testKeyA), APIKey: testKeyA})
	var doc map[string]any
	if errUnmarshal := json.Unmarshal(readFixture(t, "models_dev.json"), &doc); errUnmarshal != nil {
		t.Fatal(errUnmarshal)
	}
	added := doc["opencode-go"].(map[string]any)["models"].(map[string]any)
	added["new-model"] = map[string]any{"name": "New", "limit": map[string]any{"context": 1000, "output": 100}}
	newer := mustJSON(t, doc)
	failModelsDev, failConfig := true, false
	modelsDevBody := readFixture(t, "models_dev.json")
	doer := &fakeDoer{respond: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		if req.URL == modelsDevURL {
			if failModelsDev {
				return jsonResponse(503, nil), nil
			}
			return jsonResponse(200, modelsDevBody), nil
		}
		if failConfig {
			return jsonResponse(503, []byte(`{"type":"error","error":{"type":"Down","message":"down"}}`)), nil
		}
		return jsonResponse(200, readFixture(t, "config.json")), nil
	}}
	has := func(cat catalog, id string) bool {
		_, ok := cat.find(cfg, id, familyGo)
		return ok
	}

	cat, source, errFetch := catalogFor(context.Background(), doer, cfg, cred, familyGo)
	if source != catalogSnapshot || errFetch == nil || !strings.Contains(errFetch.Error(), "models.dev") || cat.Workspace != "wrk_TEST000000000000000000000" || len(cat.Models) < 20 {
		t.Fatalf("models.dev down = %s %v, %d models", source, errFetch, len(cat.Models))
	}

	failModelsDev = false
	if cat, source, errFetch := catalogFor(context.Background(), doer, cfg, cred, familyGo); source != catalogCached || errFetch != nil || has(cat, "retired-model") || has(cat, "new-model") || len(cat.Models) != 7 {
		t.Fatalf("both up = %s %v", source, errFetch)
	}

	modelsDev.now = func() time.Time { return time.Now().Add(catalogTTL) }
	catalogs.now = modelsDev.now
	modelsDevBody, failConfig = newer, true
	cat, source, errFetch = catalogFor(context.Background(), doer, cfg, cred, familyGo)
	if source != catalogStale || errFetch == nil || !has(cat, "new-model") || has(cat, "retired-model") || cat.Workspace != "wrk_TEST000000000000000000000" {
		t.Fatalf("Console down = %s %v", source, errFetch)
	}
	if route, ok := lookupModel("opencode-go/new-model", cred.ID, familyGo); !ok || route.Protocol != sdktranslator.FormatOpenAI {
		t.Fatalf("lookup = %+v %v", route, ok)
	}
}

func TestModelsForAuthThroughHost(t *testing.T) {
	useSettings(t, defaultSettings())
	useCatalogStore(t)
	useModelsDev(t)
	fake := hosttest.Install(t)
	config := readFixture(t, "config.json")
	fake.Handle(pluginabi.MethodHostHTTPDo, func(payload json.RawMessage) (any, error) {
		var req hostHTTPRequest
		_ = json.Unmarshal(payload, &req)
		if req.HostCallbackID != "cb-m" || req.Headers.Get("Authorization") != "Bearer "+testKeyB {
			t.Errorf("request = %+v", req)
		}
		return pluginapi.HTTPResponse{StatusCode: 200, Body: config}, nil
	})
	keyB := parseAuths(pluginapi.AuthParseRequest{FileName: "opencode-go.json", RawJSON: multiKeyFile(t)}).Auths[1]
	req := mustJSON(t, rpcAuthModelRequest{
		AuthModelRequest: pluginapi.AuthModelRequest{
			AuthID:       keyB.ID,
			AuthProvider: "opencode-go",
			StorageJSON:  hostStorageJSON(t, keyB.StorageJSON, nil),
			Attributes:   keyB.Attributes,
		},
		HostCallbackID: "cb-m",
	})
	raw, errHandle := handleMethod(pluginabi.MethodModelForAuth, req)
	if errHandle != nil {
		t.Fatal(errHandle)
	}
	resp := decodeResult[pluginapi.ModelResponse](t, raw)
	if resp.Provider != "opencode-go" || len(resp.Models) != 7 {
		t.Fatalf("resp = %+v", resp)
	}
	for _, model := range resp.Models {
		if !strings.HasPrefix(model.ID, "opencode-go/") {
			t.Fatalf("unprefixed model %q", model.ID)
		}
	}
	route, ok := lookupModel("opencode-go/gpt-6-luna", keyIDFor(testKeyB), familyGo)
	if !ok || route.Protocol != sdktranslator.FormatOpenAIResponse || route.UpstreamID != "gpt-6-luna" {
		t.Fatalf("lookup = %+v %v", route, ok)
	}
}

// model.for_auth drops disabled_models in both modes. With the prefix
// disabled it also drops the models 0.2.0 disabled through exact prefixed
// oauth-excluded-models entries, which CPA no longer matches; with the prefix
// on, CPA applies those entries itself.
func TestModelsForAuthDropsDisabledModels(t *testing.T) {
	useTestCatalog(t)
	excluded := map[string][]string{
		" OpenCode-Go ": {"opencode-go/KIMI-K3", "go/qwen3.8-max", "opencode-go/claude-*", "deepseek-v4-flash", "opencode-go/"},
		"codex":         {"opencode-go/elsewhere"},
	}
	registered := func(cfg settings) string {
		t.Helper()
		useSettings(t, cfg)
		raw, errHandle := handleMethod(pluginabi.MethodModelForAuth, mustJSON(t, rpcAuthModelRequest{AuthModelRequest: pluginapi.AuthModelRequest{
			StorageJSON: []byte(`{"type":"opencode-go","api_key":"` + testKeyA + `"}`),
			Host:        pluginapi.HostConfigSummary{ExcludedModels: excluded},
		}}))
		if errHandle != nil {
			t.Fatal(errHandle)
		}
		var ids []string
		for _, model := range decodeResult[pluginapi.ModelResponse](t, raw).Models {
			ids = append(ids, model.ID)
		}
		reg, _ := catalogs.registeredFor(keyIDFor(testKeyA), familyGo)
		if strings.Join(reg.ids, ",") != strings.Join(ids, ",") {
			t.Fatalf("recorded %v, registered %v", reg.ids, ids)
		}
		return strings.Join(ids, ",")
	}
	on := settings{BaseURL: defaultBaseURL, ModelPrefix: "go", DisabledModels: []string{"gpt-6-luna"}}
	if got := registered(on); got != "go/claude-haiku-5-5,go/deepseek-v4-flash,go/elsewhere,go/kimi-k3,go/longcat-2.5-preview-free,go/qwen3.8-max" {
		t.Fatalf("prefix on: %s", got)
	}
	off := on
	off.DisablePrefix = true
	if got := registered(off); got != "claude-haiku-5-5,deepseek-v4-flash,elsewhere,longcat-2.5-preview-free" {
		t.Fatalf("prefix off: %s", got)
	}
}

// Each family's auth registers its own models: the Go auth every Go model,
// the Zen auth the Zen models the page turned on.
func TestModelsForAuthPerFamily(t *testing.T) {
	useTestCatalog(t)
	cfg := defaultSettings()
	cfg.ZenModels = []string{"kimi-k3", "gpt-6-luna"}
	useSettings(t, cfg)
	auths := parseAuths(pluginapi.AuthParseRequest{FileName: "k.json", RawJSON: []byte(`{"type":"opencode-go","api_key":"` + testKeyA + `","zen":true}`)}).Auths
	if len(auths) != 2 {
		t.Fatalf("auths = %+v", auths)
	}
	for _, auth := range auths {
		raw, errHandle := handleMethod(pluginabi.MethodModelForAuth, mustJSON(t, rpcAuthModelRequest{AuthModelRequest: pluginapi.AuthModelRequest{
			AuthID: auth.ID, StorageJSON: auth.StorageJSON, Attributes: auth.Attributes,
		}}))
		if errHandle != nil {
			t.Fatal(errHandle)
		}
		family := authFamily(auth.Attributes)
		var ids []string
		for _, model := range decodeResult[pluginapi.ModelResponse](t, raw).Models {
			ids = append(ids, model.ID)
		}
		want := strings.Join(fixtureCatalog(t).exposedIDs(cfg, family), ",")
		if strings.Join(ids, ",") != want {
			t.Fatalf("%s registered %v, want %s", family, ids, want)
		}
		if reg, ok := catalogs.registeredFor(keyIDFor(testKeyA), family); !ok || strings.Join(reg.ids, ",") != want {
			t.Fatalf("%s recorded %+v", family, reg)
		}
	}
	if got, _ := catalogs.registeredFor(keyIDFor(testKeyA), familyZen); strings.Join(got.ids, ",") != "opencode/gpt-6-luna,opencode/kimi-k3" {
		t.Fatalf("zen registered %v", got.ids)
	}
}

// fixtureCatalog is testdata/models_dev.json with testdata/config.json
// applied.
func fixtureCatalog(t *testing.T) catalog {
	t.Helper()
	return buildCatalog(fixtureModelsDev(t), fixtureConfig(t))
}

func fixtureModelsDev(t *testing.T) *modelsDevCatalog {
	t.Helper()
	doc, errParse := parseModelsDev(readFixture(t, "models_dev.json"))
	if errParse != nil {
		t.Fatal(errParse)
	}
	return doc
}

func fixtureConfig(t *testing.T) workspaceConfig {
	t.Helper()
	config, errParse := parseWorkspaceConfig(readFixture(t, "config.json"))
	if errParse != nil {
		t.Fatal(errParse)
	}
	return config
}

// An auth CPA loaded with an earlier plugin version, one without a family
// or one with 0.5.0's Bare ID aliases, makes the plugin have CPA parse the
// files again, once per process.
func TestModelsForAuthReparsesAuthsOfAnEarlierVersion(t *testing.T) {
	useTestCatalog(t)
	useSettings(t, defaultSettings())
	reparses := 0
	previous := reparseLater
	reparseLater = func() { reparses++ }
	staleReparsed.Store(false)
	t.Cleanup(func() {
		reparseLater = previous
		staleReparsed.Store(false)
	})
	ask := func(attributes map[string]string) {
		t.Helper()
		if _, errHandle := handleMethod(pluginabi.MethodModelForAuth, mustJSON(t, rpcAuthModelRequest{AuthModelRequest: pluginapi.AuthModelRequest{
			StorageJSON: []byte(`{"type":"opencode-go","api_key":"` + testKeyA + `"}`),
			Attributes:  attributes,
		}})); errHandle != nil {
			t.Fatal(errHandle)
		}
	}
	ask(map[string]string{"path": "/auths/k.json", "family": "go"})
	ask(map[string]string{"key_id": keyIDFor(testKeyA)})
	if reparses != 0 {
		t.Fatalf("current auths caused %d reparses", reparses)
	}
	for _, stale := range []map[string]string{
		{"path": "/auths/k.json"},
		{"path": "/auths/k.json", "family": "zen", "model_aliases": `[{"name":"opencode/kimi-k3","alias":"kimi-k3","fork":true}]`},
	} {
		staleReparsed.Store(false)
		reparses = 0
		ask(stale)
		ask(map[string]string{"path": "/auths/other.json"})
		if reparses != 1 {
			t.Fatalf("%v: %d reparses, want 1", stale, reparses)
		}
	}
}

func TestModelsForAuthFallsBackAndLogs(t *testing.T) {
	useSettings(t, defaultSettings())
	useCatalogStore(t)
	fake := hosttest.Install(t)
	fake.Handle(pluginabi.MethodHostHTTPDo, func(json.RawMessage) (any, error) {
		return pluginapi.HTTPResponse{StatusCode: 503, Body: []byte("upstream down")}, nil
	})
	req := mustJSON(t, rpcAuthModelRequest{AuthModelRequest: pluginapi.AuthModelRequest{
		StorageJSON: []byte(`{"type":"opencode-go","api_key":"` + testKeyA + `"}`),
	}})
	raw, _ := handleMethod(pluginabi.MethodModelForAuth, req)
	if resp := decodeResult[pluginapi.ModelResponse](t, raw); len(resp.Models) < 20 {
		t.Fatalf("snapshot fallback served %d models", len(resp.Models))
	}
	logs := fake.Logs()
	if len(logs) != 1 || !strings.Contains(logs[0].Message, "snapshot") {
		t.Fatalf("logs = %s", logs)
	}
}

func TestModelsForAuthWithLoginKeysCacheByWorkspace(t *testing.T) {
	useSettings(t, defaultSettings())
	store := useCatalogStore(t)
	useModelsDev(t)
	fake := hosttest.Install(t)
	config := readFixture(t, "config.json")
	var bearers []string
	fake.Handle(pluginabi.MethodHostHTTPDo, func(payload json.RawMessage) (any, error) {
		var req hostHTTPRequest
		_ = json.Unmarshal(payload, &req)
		bearers = append(bearers, req.Headers.Get("Authorization"))
		return pluginapi.HTTPResponse{StatusCode: 200, Body: config}, nil
	})
	models := func(login []byte) []pluginapi.ModelInfo {
		t.Helper()
		auth := parsedAuths("opencode-go-oauth-"+testOrgID+".json", string(login))[0]
		raw, _ := handleMethod(pluginabi.MethodModelForAuth, mustJSON(t, rpcAuthModelRequest{AuthModelRequest: pluginapi.AuthModelRequest{
			AuthID:      auth.ID,
			StorageJSON: hostStorageJSON(t, auth.StorageJSON, auth.Metadata),
			Attributes:  auth.Attributes,
			Metadata:    auth.Metadata,
		}}))
		return decodeResult[pluginapi.ModelResponse](t, raw).Models
	}
	if got := models(loginFileJSON(t, testAccessToken, testRefreshToken, testLoginExpiry, nil)); len(got) != 7 {
		t.Fatalf("models = %d", len(got))
	}
	if _, cached := store.ownCatalog("login:" + testOrgID); !cached || len(bearers) != 1 || bearers[0] != "Bearer "+testAccessToken {
		t.Fatalf("cache %v after %v", cached, bearers)
	}
	if got := models(loginFileJSON(t, testAccessToken2, testRefreshToken2, testLoginExpiry, nil)); len(got) != 7 || len(bearers) != 1 {
		t.Fatalf("rotated tokens refetched: %v", bearers)
	}
	expired := loginFileJSON(t, testAccessToken2, testRefreshToken2, time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC), nil)
	if got := models(expired); len(got) != 7 || len(bearers) != 1 {
		t.Fatalf("expired login: %d models after %v", len(got), bearers)
	}
}

func TestModelsForAuthWithoutKeyReturnsNoModels(t *testing.T) {
	req := mustJSON(t, rpcAuthModelRequest{AuthModelRequest: pluginapi.AuthModelRequest{
		StorageJSON: []byte(`{"type":"opencode-go","keys":[]}`),
	}})
	raw, _ := handleMethod(pluginabi.MethodModelForAuth, req)
	if resp := decodeResult[pluginapi.ModelResponse](t, raw); resp.Provider != "opencode-go" || len(resp.Models) != 0 {
		t.Fatalf("resp = %+v", resp)
	}
}

func TestCatalogReasoningOptions(t *testing.T) {
	doc, err := parseModelsDev([]byte(`{
  "opencode-go":{"npm":"@ai-sdk/openai-compatible","models":{
   "flash":{"reasoning_options":[{"type":"effort","values":["low","high","max"]}]},
   "binary":{"reasoning_options":[{"type":"effort","values":["none","high"]}]},
   "toggle":{"reasoning_options":[{"type":"toggle"}]},
   "unlisted":{}
  }},
  "opencode":{"npm":"@ai-sdk/openai-compatible","models":{
   "shared":{"cost":{"input":0,"output":0},"reasoning_options":[
    {"type":"toggle"},{"type":"effort","values":["low","high","xhigh"]},
    {"type":"budget_tokens","min":1024,"max":262144}
   ]}
  }}
 }`))
	if err != nil {
		t.Fatal(err)
	}
	cfg := defaultSettings()
	cfg.ZenModels = []string{"shared"}
	cat := buildCatalog(doc, workspaceConfig{})
	free, err := doc.freeCatalog(nil)
	if err != nil {
		t.Fatal(err)
	}
	cat.Free = free.Free
	for _, tc := range []struct {
		family   modelFamily
		id       string
		levels   string
		zero     bool
		min, max int
	}{
		{familyGo, "flash", "low,high,max", false, 0, 0},
		{familyGo, "binary", "none,high", true, 0, 0},
		{familyGo, "toggle", "", true, 0, 0},
		{familyGo, "unlisted", "", false, 0, 0},
		{familyZen, "shared", "low,high,xhigh", true, 1024, 262144},
		{familyFree, "shared", "low,high,xhigh", true, 1024, 262144},
	} {
		t.Run(string(tc.family)+"/"+tc.id, func(t *testing.T) {
			for _, model := range cat.modelInfos(cfg, tc.family) {
				if model.Name != tc.id {
					continue
				}
				got := model.Thinking
				if got == nil || strings.Join(got.Levels, ",") != tc.levels || got.ZeroAllowed != tc.zero || got.Min != tc.min || got.Max != tc.max {
					t.Fatalf("thinking = %+v, want %+v", got, tc)
				}
				return
			}
			t.Fatal("model missing")
		})
	}
	before := cat.fingerprint(cfg, familyGo)
	doc.Go.Models["flash"].ReasoningOptions[0].Values[0] = "minimal"
	if buildCatalog(doc, workspaceConfig{}).fingerprint(cfg, familyGo) == before {
		t.Fatal("effort change did not trigger registration")
	}
}
