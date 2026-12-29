package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

// Quota comes from CLIProxyAPI's management API, the way Management Center's
// quota page reads it: CLIProxyAPI asks the provider with the account's own
// credential and proxy, and asks the plugin that serves an account for the
// rest. No host callback offers this to a plugin, so it takes a management
// key: the one the page was opened with, see savedKey.

// cpaTimeout bounds one management call, which may wait on a provider.
const cpaTimeout = 30 * time.Second

// cpaHTTP goes straight to CLIProxyAPI: host.http.do would send the call, and
// the key in it, through the global proxy. A redirect would hand the key on.
var cpaHTTP = &http.Client{
	Timeout:       cpaTimeout,
	Transport:     &http.Transport{Proxy: nil, IdleConnTimeout: time.Minute},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

type cpaClient struct {
	baseURL, key string
}

// cpaStatusError is a management answer other than 200. It leaves the body
// out, which can quote a provider's answer.
type cpaStatusError int

func (e cpaStatusError) Error() string { return fmt.Sprintf("HTTP %d", int(e)) }

// cpaCredential is one account as the credential listing names it.
type cpaCredential struct {
	AuthIndex string `json:"auth_index"`
	Provider  string `json:"provider"`
	Disabled  bool   `json:"disabled"`
	// ModTime changes whenever CLIProxyAPI stores the credential.
	ModTime time.Time `json:"modtime"`
	// QuotaPluginID names the plugin that serves the account's quota.
	QuotaPluginID string `json:"quota_plugin_id"`
}

// usageRequest is a request CLIProxyAPI sends to a provider for an account,
// with $TOKEN$ replaced by the account's credential.
type usageRequest struct {
	AuthIndex string            `json:"auth_index"`
	Method    string            `json:"method"`
	URL       string            `json:"url"`
	Header    map[string]string `json:"header"`
	Body      string            `json:"data,omitempty"`
}

type usageAnswer struct {
	StatusCode int         `json:"status_code"`
	Header     http.Header `json:"header"`
	Body       string      `json:"body"`
}

func (c cpaClient) do(ctx context.Context, method, path string, body, out any) error {
	var payload io.Reader
	if body != nil {
		raw, errMarshal := json.Marshal(body)
		if errMarshal != nil {
			return errMarshal
		}
		payload = bytes.NewReader(raw)
	}
	req, errRequest := http.NewRequestWithContext(ctx, method, c.baseURL+"/v8/management"+path, payload)
	if errRequest != nil {
		return errRequest
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, errDo := cpaHTTP.Do(req)
	if errDo != nil {
		return errDo
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return cpaStatusError(resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func (c cpaClient) credentials(ctx context.Context) ([]cpaCredential, error) {
	var listing struct {
		Files []cpaCredential `json:"files"`
	}
	errList := c.do(ctx, http.MethodGet, "/credentials", nil, &listing)
	return listing.Files, errList
}

func (c cpaClient) usageCall(ctx context.Context, req usageRequest) (usageAnswer, error) {
	var answer usageAnswer
	errCall := c.do(ctx, http.MethodPost, "/requests/api-call", req, &answer)
	return answer, errCall
}

func (c cpaClient) pluginQuota(ctx context.Context, pluginID, authIndex string) ([]byte, error) {
	var body json.RawMessage
	errCall := c.do(ctx, http.MethodGet, "/plugins/"+url.PathEscape(pluginID)+"/quota?auth_index="+url.QueryEscape(authIndex), nil, &body)
	return body, errCall
}
