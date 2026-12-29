package main

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/whexy/whexy-cpa-store/pluginkit/host"
	"github.com/whexy/whexy-cpa-store/pluginkit/manage"
)

const keyFileName = "management-key"

// savedKey is the management key quota is read with. The page's requests
// bring it, and it is kept until CLIProxyAPI refuses it. The page itself
// loads without a login, so no route may answer with it.
type savedKey struct {
	mu   sync.Mutex
	path string
	key  string
}

var managementKey savedKey

// configure points the key at dir and loads the one saved there.
func (k *savedKey) configure(dir string) {
	path := filepath.Join(dir, keyFileName)
	k.mu.Lock()
	defer k.mu.Unlock()
	if path == k.path {
		return
	}
	k.path, k.key = path, ""
	raw, errRead := os.ReadFile(path)
	if errRead != nil {
		if !errors.Is(errRead, os.ErrNotExist) {
			host.Log("warn", "read the saved management key: "+errRead.Error(), nil)
		}
		return
	}
	k.key = strings.TrimSpace(string(raw))
}

func (k *savedKey) current() string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.key
}

// save keeps key and reports whether it is a new one. A key that cannot be
// written still serves until the plugin restarts.
func (k *savedKey) save(key string) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	if key == k.key || k.path == "" {
		return false
	}
	k.key = key
	if errWrite := writeFileAtomic(k.path, []byte(key+"\n")); errWrite != nil {
		host.Log("warn", "save the management key: "+errWrite.Error(), nil)
	}
	return true
}

// drop removes key unless another one has replaced it.
func (k *savedKey) drop(key string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if key != k.key {
		return
	}
	k.key = ""
	if errRemove := os.Remove(k.path); errRemove != nil && !errors.Is(errRemove, os.ErrNotExist) {
		host.Log("warn", "remove the refused management key: "+errRemove.Error(), nil)
	}
}

// withKey offers the key of each request to the poller before answering it.
// CLIProxyAPI has accepted that key, or the request would not have arrived.
func withKey(handle manage.Handler) manage.Handler {
	return func(req manage.Request) (int, any, error) {
		quotaPolls.offerKey(requestKey(req.Headers))
		return handle(req)
	}
}

// requestKey finds the key where CLIProxyAPI's own check does.
func requestKey(headers http.Header) string {
	key := headers.Get("Authorization")
	if scheme, rest, ok := strings.Cut(key, " "); ok && strings.EqualFold(scheme, "bearer") {
		key = rest
	}
	if key == "" {
		key = headers.Get("X-Management-Key")
	}
	return strings.TrimSpace(key)
}
