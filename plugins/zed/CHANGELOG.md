# Changelog

## [0.3.0](https://github.com/whexy/whexy-cpa-store/compare/zed-v0.2.1...zed-v0.3.0) (2026-12-29)


### Features

* **pluginkit:** remember the management key on every plugin page

## [0.2.1](https://github.com/whexy/whexy-cpa-store/compare/zed-v0.2.0...zed-v0.2.1) (2026-12-21)


### Bug Fixes

* **zed:** prompt for sign-in when Zed rejects the saved login

## [0.2.0](https://github.com/whexy/whexy-cpa-store/compare/zed-v0.1.1...zed-v0.2.0) (2026-11-26)


### Features

* **zed:** restyle the page with Frost
* **pluginkit:** add translate for provider plugins
* **pluginkit:** refine the Frost kit from the page rollout
* **pluginkit:** style every page with Frost
* **pluginkit:** add what the first plugin migrations needed
* **pluginkit:** add a shared library for store plugins

## [0.1.1](https://github.com/whexy/whexy-cpa-store/compare/zed-v0.1.0...zed-v0.1.1) (2026-10-31)


### Bug Fixes

* **zed:** accept Codex's requests on Zed's Responses route
* **zed:** accept Claude Code's requests on Zed's Anthropic route

## 0.1.0 (2026-10-31)


### Features

* **zed:** serve a Zed account's hosted models

### Bug Fixes

* **zed:** make Refresh list read the catalog again
* **zed:** redirect a sign-in only after its callback decrypts
* **zed:** ask for thinking the way Zed's client does
* **zed:** carry a Gemini client's output limit and thinking to GPT models
* **zed:** report a revoked login as 401 on non-streaming requests
* **zed:** fold only complete responses and keep Gemini's response ID
* **zed:** keep max as an explicit Claude effort
* **zed:** address the council review
* **zed:** name model families the way CPA lists them
