# Usage Dashboard

A CLIProxyAPI usage plugin that adds a Usage page to Management Center:
processed tokens and estimated cost over the past 24 hours, 7, 30 or 90 days,
grouped by model family or by account, with sessions, cache savings and a
per-model or per-day breakdown, and the quota left in each provider's
accounts. CLIProxyAPI cannot tell which client sent a request, so the page
groups by what it does know: the model and the credential that served it.

## Set up

1. Install `usage-dashboard` from Management Center → Plugin Store.
2. Open Management Center → Usage. The page uses the management key
   Management Center remembers; without one it asks, checks the key and saves
   it in the browser. It asks again only when CLIProxyAPI rejects the key.

Usage is recorded from the moment the plugin loads; there is no backfill.

## Grouping

**Family** puts every model of a vendor line together: `claude-opus-5-5` and
`claude-sonnet-5-5` are Claude, `deepseek-v4-pro` and `deepseek-v4-flash` are
DeepSeek. A routing prefix such as `opencode-go/` is ignored. Known families
are Claude, GPT (including `o3`, `codex-*`), Gemini, Gemma, Grok, DeepSeek,
Kimi, Qwen, GLM, MiniMax, Mistral, Llama, Doubao, ERNIE, Hunyuan, Nova and
Command; any other model is grouped by the first word of its ID. Add rules
with `model_families`.

**Account** is the credential that served the request: an OAuth account by
its email, an API key by its label (or "API key") and its last four
characters. An account removed from CLIProxyAPI keeps the name it had.

Each family or account keeps its colour across ranges. Past eight, the
smallest fold into Other.

## Quota

The Quota section draws one chart per provider: the pool of its longest
window, usually the weekly limit, summed over its enabled accounts, as
recorded and as projected.

Quota is read through CLIProxyAPI's management API, the way Management
Center's Quota page reads it: CLIProxyAPI asks the provider, with the
account's own credential and proxy. The figure therefore counts all use of a
subscription, also outside CLIProxyAPI.

Reading quota while no page is open takes a management key, so the plugin
saves the one the page is opened with, and drops it when CLIProxyAPI rejects
it. The key is stored unencrypted as `management-key` in the plugin's data
directory, readable only by CLIProxyAPI's user; it grants full control of
CLIProxyAPI, so protect backups of that directory. With
`quota_poll_interval: off` no key is saved.

If CLIProxyAPI does not listen on `http://127.0.0.1:8317`, set
`management_url`. When no quota can be read, the page says why.

| Accounts                           | Read from                                    |
| ---------------------------------- | -------------------------------------------- |
| Claude, Codex, Grok, Meta, Kimi    | the provider's usage endpoint                |
| Antigravity                        | the same; only the quota Gemini models share |
| OpenCode Go, Zed and other plugins | the plugin that serves the account           |

Each account is read every 2 minutes and once more within a minute of a
window's reset. An endpoint that answers 429 rests for 2 minutes, doubling up
to an hour, or for as long as it asks; one that answers 401 rests until
CLIProxyAPI stores a new credential.

When an account cannot be read, its last reading stays. After three missed
polls, and at least 10 minutes, or once its window has reset, the page says
how old the reading is. An account joins its pool with its first reading.
Some never get one: a Grok account on the paid API and a Zed account without
a spend limit have no window to read, and an account whose `base_url` is
outside the provider's own domains is not asked for.

The projection continues the burn measured over the last 5, 24, 48 or 72
hours, or the average since each window opened when less than 15 minutes of
that was recorded. It spreads the burn evenly over the accounts with quota
left, as round-robin routing does, and each reset restores its account to
100%. Future usage scales the burn.

## Data

Usage is kept as hourly totals per account and model, one file per UTC day
(`usage-<YYYY-MM-DD>.json`), written every 10 seconds and on shutdown. By
default the files go to `data/usage-dashboard` beside the plugins directory:
`plugins.dir` of the config file CLIProxyAPI was started with (`--config`,
else `config.yaml` in its working directory). With `dir: /data/plugins`, that
is `/data/data/usage-dashboard`. Set `data_dir` when CLIProxyAPI takes its
config from elsewhere (`-home-jwt`, a Postgres, git or object store), or when
only the plugins directory itself is a volume, as in CLIProxyAPI's
`docker-compose.yml`. Days past `retention_days` are deleted. The day files
also keep quota readings: one when a window of a day or longer changes or a
window resets, and one at least every 30 minutes. Prompts,
responses and client API keys are never stored, and session IDs only as
hashes.

Cost is estimated at the time of viewing from the
[models.dev](https://models.dev) price list, fetched daily and cached as
`prices.json` in the same directory. Prices are the base rates; long-context
tiers are not applied. Models missing from models.dev show no cost.

## Custom prices

The tag button on the Usage page sets your own price for a model, in USD per
million tokens. It lists every model in the kept usage, unpriced ones first,
with the models.dev rates as placeholders. A custom price replaces the
models.dev price for that exact model ID, so `opencode-go/kimi-k3` and
`kimi-k3` are priced separately, and it applies to all kept usage, past and
future. Blank cache rates use the input rate; `0` is free. Clearing a price
returns the model to models.dev.

Custom prices are kept as `custom-prices.json` beside the usage files and
apply even with `pricing: false`.

## Settings

All optional, under `plugins.configs.usage-dashboard` or in the plugin's
configuration form in Management Center:

- `data_dir`: where the usage files go.
- `retention_days`: days to keep, 1 to 400. Default 30. The 90-day range
  appears from 90.
- `pricing`: `false` turns cost estimates off. Default `true`.
- `pricing_url`: a models.dev-format catalog. Default
  `https://models.dev/api.json`.
- `management_url`: CLIProxyAPI's address as the plugin reaches it. Default
  `http://127.0.0.1:8317`.
- `quota_poll_interval`: how often quota is read, as a duration such as `5m`.
  Default `2m`, at least `1m`. `off` reads none: the recorded history stays,
  and its last readings are shown with their age.
- `model_families`: globs over the model ID mapped to a family, checked
  before the built-in list:

  ```yaml
  model_families:
    "my-coder-*": Qwen
  ```

<details>
<summary>Management API routes behind the page</summary>

All take the management key as `Authorization: Bearer <key>`. Other clients
can read the usage and the quota pools the page shows; [API.md](API.md)
describes both answers field by field.

`GET /v0/management/usage-dashboard/summary?range=24h|7d|30d|90d&group=family|account&tz=<IANA zone>`
answers the totals, one series per group, per-model rows and per-point rows
for the range. Day ranges end with today in `tz`.

`GET /v0/management/usage-dashboard/quota/pools?burn=24h&usage=1&from=<RFC 3339 time>&until=<RFC 3339 time>&step=10m&series=accounts|pool|none`
answers each provider's pool, the stats above its chart, and its recorded,
drain and projected series for the span.

`GET /v0/management/usage-dashboard/quota?from=<RFC 3339 time>` lists the
accounts of every provider whose quota is recorded that CLIProxyAPI routes
to, each with its quota readings since `from` (default 17 days ago) and the
last one before it. `read_at` is when the account was last read, also when
that brought nothing new. It, a reading's `at` and a window's `reset_at` are
Unix milliseconds.

`GET /v0/management/usage-dashboard/prices` lists every model in the kept
usage with its processed tokens, custom price and models.dev price.

`PUT /v0/management/usage-dashboard/prices` replaces all custom prices with
the body
`{"models": {"<model>": {"input": 0.6, "output": 2.5, "cache_read": 0.15}}}`;
`cache_read` and `cache_write` are optional.

</details>
