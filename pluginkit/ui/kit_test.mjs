// Tests kit.js without a DOM, as page logic tests load it. Run by TestKitScript.
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { test } from "node:test";
import vm from "node:vm";

const source = readFileSync(new URL("kit.js", import.meta.url), "utf8");

function memoryStorage(entries = {}) {
  const data = new Map(Object.entries(entries));
  return {
    getItem: (key) => (data.has(key) ? data.get(key) : null),
    setItem: (key, value) => data.set(key, String(value)),
    removeItem: (key) => data.delete(key),
  };
}

// load evaluates kit.js in a fresh context whose fetch answers from respond.
function load({ local = {}, session = {}, respond } = {}) {
  const calls = [];
  const context = vm.createContext({
    localStorage: memoryStorage(local),
    sessionStorage: memoryStorage(session),
    fetch: async (url, init) => {
      calls.push({ url, init });
      const { status = 200, body } = respond(url, init);
      return {
        status,
        ok: status >= 200 && status < 300,
        text: async () =>
          body === undefined
            ? ""
            : typeof body === "string"
              ? body
              : JSON.stringify(body),
      };
    },
  });
  vm.runInContext(source, context);
  return { kit: context.kit, calls, context };
}

test("without a DOM the kit exposes its helpers and empty paths", () => {
  const { kit } = load();
  assert.equal(kit.paths.plugin, "/v0/management/");
  assert.equal(typeof kit.h, "function");
  assert.ok(Object.isFrozen(kit));
});

const SAVED_KEY = "whexy-cpa-store.management-key";

// loadPrompt evaluates kit.js with a stand-in for the page's #auth form.
function loadPrompt(options) {
  const page = load(options);
  const elements = {
    auth: {
      hidden: true,
      addEventListener: (_, listener) => (page.submit = listener),
    },
    "auth-key": { value: "", focus() {} },
    "auth-error": { hidden: true, textContent: "" },
  };
  page.context.document = { getElementById: (id) => elements[id] };
  page.elements = elements;
  page.enter = (key) => {
    elements["auth-key"].value = key;
    return page.submit({ preventDefault() {} });
  };
  return page;
}

test("a typed key is saved only once it is verified", async () => {
  const answers = { wrong: 401, banned: 403, right: 200 };
  const page = loadPrompt({
    respond: (_, init) => ({
      status: answers[init.headers.Authorization.slice("Bearer ".length)],
      body: { error: "from CPA" },
    }),
  });
  const { kit, calls, context, elements } = page;
  let ready = 0;
  kit.auth.init(() => ready++);
  assert.equal(elements.auth.hidden, false);

  for (const [key, message] of [
    ["wrong", /rejected/],
    ["banned", /from CPA/],
  ]) {
    calls.length = 0;
    await page.enter(key);
    assert.equal(calls.length, 1, "a wrong key is sent once");
    assert.match(elements["auth-error"].textContent, message);
    assert.equal(context.localStorage.getItem(SAVED_KEY), null);
    assert.equal(kit.auth.key, "");
    assert.equal(ready, 0);
  }

  await page.enter(" right ");
  assert.equal(ready, 1);
  assert.equal(elements.auth.hidden, true);
  assert.equal(elements["auth-key"].value, "");
  assert.equal(context.localStorage.getItem(SAVED_KEY), "right");
});

test("a saved key is used without asking and wins over Management Center's", () => {
  const { kit, elements } = loadPrompt({
    local: {
      [SAVED_KEY]: "typed",
      "cli-proxy-auth": '{"state":{"managementKey":"mc"}}',
    },
  });
  let ready = 0;
  kit.auth.init(() => ready++);
  assert.equal(ready, 1);
  assert.equal(elements.auth.hidden, true);
  assert.equal(kit.auth.key, "typed");
});

test("a rejected saved key gives way to Management Center's", async () => {
  const { kit, calls, context } = load({
    local: {
      [SAVED_KEY]: "old",
      "cli-proxy-auth": '{"state":{"managementKey":"mc"}}',
    },
    respond: (_, init) =>
      init.headers.Authorization === "Bearer mc"
        ? { body: { ok: true } }
        : { status: 401 },
  });
  kit.auth.onRejected(() => assert.fail("asked although a key is valid"));
  kit.auth.resolve();
  const answers = await Promise.all([kit.api("/a"), kit.api("/b")]);
  assert.ok(answers.every((answer) => answer.ok));
  assert.equal(calls.length, 4);
  assert.equal(kit.auth.key, "mc");
  assert.equal(context.localStorage.getItem(SAVED_KEY), null);
});

test("a key is kept while CPA fails or blocks the address", async () => {
  for (const status of [403, 500, 502]) {
    const { kit, context } = load({
      local: { [SAVED_KEY]: "k" },
      respond: () => ({ status }),
    });
    kit.auth.resolve();
    await assert.rejects(kit.api("/status"), kit.ApiError);
    assert.equal(kit.auth.key, "k");
    assert.equal(context.localStorage.getItem(SAVED_KEY), "k");
  }
});

test("rejecting an old key leaves one another page saved", async () => {
  const { kit, context } = load({
    local: { [SAVED_KEY]: "old" },
    respond: (_, init) =>
      init.headers.Authorization === "Bearer new"
        ? { body: { ok: true } }
        : { status: 401 },
  });
  kit.auth.resolve();
  context.localStorage.setItem(SAVED_KEY, "new");
  assert.ok((await kit.api("/status")).ok);
  assert.equal(context.localStorage.getItem(SAVED_KEY), "new");
});

test("Management Center's key is used until it is rejected", async () => {
  const { kit, calls } = load({
    local: { "cli-proxy-auth": '{"state":{"managementKey":" mc "}}' },
    respond: () => ({ status: 401, body: { error: "bad" } }),
  });
  assert.equal(kit.auth.resolve(), "mc");
  const rejected = [];
  kit.auth.onRejected((message) => rejected.push(message));
  await assert.rejects(kit.api("/status"), kit.AuthError);
  assert.equal(calls[0].init.headers.Authorization, "Bearer mc");
  assert.equal(rejected.length, 1);
  assert.equal(kit.auth.key, "");
  assert.equal(kit.auth.resolve(), "", "a rejected key is not offered again");
});

test("request encodes bodies and maps failures", async () => {
  const answers = {
    "/missing": { status: 404, body: { error: "not_found" } },
    "/elsewhere": { status: 404 },
    "/proxied": {
      status: 404,
      body: { error: "not_found", message: "No matching proxy route" },
    },
    "/html": { body: "<!doctype html><title>Sign in</title>" },
    "/empty": {},
    "/no-content": { status: 204 },
    "/broken": { status: 500, body: { error: "it broke" } },
    "/bare": { status: 502 },
    "/config": {
      status: 422,
      body: { error: "invalid_config", message: "rules must be a list" },
    },
  };
  const { kit, calls } = load({
    local: { [SAVED_KEY]: "k" },
    respond: (url) =>
      answers[url.slice(url.lastIndexOf("/"))] ?? { body: { saved: true } },
  });
  kit.auth.resolve();
  assert.deepEqual(
    { ...(await kit.api("/rules", { method: "PUT", body: { a: 1 } })) },
    { saved: true },
  );
  assert.equal(calls[0].init.body, '{"a":1}');
  assert.equal(calls[0].init.headers["Content-Type"], "application/json");
  assert.equal(calls[0].init.credentials, "omit");
  assert.deepEqual(await kit.cpa("/missing", { missing: [] }), []);
  for (const path of ["/elsewhere", "/proxied"])
    await assert.rejects(kit.cpa(path, { missing: [] }), (err) => {
      assert.equal(err.status, 404);
      return true;
    });
  for (const path of ["/html", "/empty", "/no-content"])
    await assert.rejects(kit.cpa(path, { missing: [] }), /without JSON/);
  await assert.rejects(kit.api("/broken"), (err) => {
    assert.ok(err instanceof kit.ApiError);
    assert.equal(err.status, 500);
    assert.equal(err.message, "it broke");
    return true;
  });
  await assert.rejects(kit.api("/bare"), /answered HTTP 502/);
  await assert.rejects(kit.cpa("/config"), /^Error: rules must be a list$/);
});

test("request without a key fails before fetching", async () => {
  const { kit, calls } = load({ respond: () => ({}) });
  await assert.rejects(kit.api("/status"), kit.AuthError);
  assert.equal(calls.length, 0);
});
