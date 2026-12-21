"""Regression tests for Web UI token re-authentication after token rotation.

Slices the real auth/settings helpers out of ``web/static/app.js`` and drives
them under node with stubbed DOM and ``fetch`` to verify:
- a 401 with a stale token does not trigger an infinite ``api/status`` loop;
- concurrent 401s do not overwrite what the user is typing in ``#token-input``;
- background ``updateBackendStatuses()`` / ``visibilitychange`` stays quiet
  while ``state.authInvalid`` is true;
- a stale in-flight 401 finishing after a new token is saved does not reopen
  the settings dialog or invalidate the new token.
"""

from __future__ import annotations

import subprocess


PRELUDE = r"""
const assert = require("node:assert/strict");
const fs = require("node:fs");
const vm = require("node:vm");

const app = fs.readFileSync("./web/static/app.js", "utf8");

function sliceFunc(name, nextMarker) {
  const start = app.indexOf(name);
  assert.ok(start >= 0, `missing ${name}`);
  const end = app.indexOf(nextMarker, start);
  assert.ok(end > start, `missing ${nextMarker} after ${name}`);
  return app.slice(start, end);
}

const authBlock = sliceFunc("function requestToken(", "function formatTimestamp(");
const statusBlock = sliceFunc("async function updateBackendStatuses(", "// --- Impostazioni del servizio di trascrizione");

let focusCalls = 0;
let selectCalls = 0;
const elements = {
  settingsDialog: {
    open: false,
    showModal() { this.open = true; },
    close() { this.open = false; },
  },
  tokenError: { hidden: true },
  tokenInput: {
    value: "",
    focus() { focusCalls += 1; },
    select() { selectCalls += 1; },
  },
};

const state = {
  token: "old-token",
  authInvalid: false,
  backendStatuses: { signal: true, whatsapp: true, telegram: false },
  backgroundSyncTimer: 42,
};

let disconnectCalls = 0;
let clearTelegramCalls = 0;
let transcriptionConfigCalls = 0;
let serverVersionCalls = 0;
let syncTabsCalls = 0;
const fetchCalls = [];
const timeouts = [];
let fetchImpl = async () => ({ status: 401, ok: false, json: async () => ({ detail: "Unauthorized" }) });

class FakeHeaders {
  constructor(init = {}) { this.map = new Map(Object.entries(init)); }
  set(k, v) { this.map.set(k.toLowerCase(), v); }
  get(k) { return this.map.get(k.toLowerCase()); }
  delete(k) { this.map.delete(k.toLowerCase()); }
}

const ctx = {
  assert,
  elements,
  state,
  Headers: FakeHeaders,
  FormData: class FakeFormData {},
  window: {
    setTimeout(fn) { timeouts.push(fn); return timeouts.length; },
    clearTimeout() {},
  },
  fetch(path, options) {
    fetchCalls.push({ path, auth: options.headers.get("authorization") });
    return fetchImpl(path, options);
  },
  closeEmojiPicker() {},
  clearTelegramRefreshTimer() { clearTelegramCalls += 1; },
  disconnectSocket() { disconnectCalls += 1; },
  loadServerVersion() { serverVersionCalls += 1; },
  loadTranscriptionConfig() { transcriptionConfigCalls += 1; },
  syncProtocolTabs() { syncTabsCalls += 1; return false; },
  renderContacts() {},
  renderAutoTranscribeSettings() {},
  Promise,
  Error,
  setImmediate,
};

vm.createContext(ctx);
vm.runInContext(authBlock + "\n" + statusBlock, ctx);
const flush = () => new Promise((r) => setImmediate(r));
"""


def _run_node(body: str) -> None:
    completed = subprocess.run(
        [
            "node",
            "-e",
            PRELUDE
            + "\n(async () => {\n"
            + body
            + "\n})().catch((e) => { console.error(e); process.exit(1); });",
        ],
        capture_output=True,
        text=True,
        check=False,
    )
    assert completed.returncode == 0, completed.stderr


def test_401_does_not_loop_via_update_backend_statuses():
    _run_node(r"""
await assert.rejects(() => ctx.apiFetch("api/contacts"), /unauthorized/);
await flush();

// Only the original api/contacts call happened — no follow-up api/status loop.
assert.deepEqual(fetchCalls.map((c) => c.path), ["api/contacts"]);
assert.equal(state.authInvalid, true);
assert.equal(elements.settingsDialog.open, true);
assert.equal(elements.tokenError.hidden, false);
assert.equal(elements.tokenInput.value, "");
assert.equal(serverVersionCalls, 1);
assert.equal(transcriptionConfigCalls, 0);
assert.equal(disconnectCalls, 1);
assert.equal(clearTelegramCalls, 1);
assert.equal(state.backgroundSyncTimer, null);

// Scheduled focus runs and selects the stale token for easy replacement.
assert.equal(timeouts.length, 1);
timeouts.shift()();
assert.equal(focusCalls, 1);
assert.equal(selectCalls, 1);

// Switching back to the tab calls updateBackendStatuses(): must stay quiet.
await ctx.updateBackendStatuses();
assert.deepEqual(fetchCalls.map((c) => c.path), ["api/contacts"]);
""")


def test_concurrent_401_does_not_clobber_user_input_while_dialog_open():
    _run_node(r"""
// First 401 opens the dialog and clears the rejected token.
await assert.rejects(() => ctx.apiFetch("api/contacts"), /unauthorized/);
assert.equal(elements.settingsDialog.open, true);
assert.equal(elements.tokenInput.value, "");
assert.equal(timeouts.length, 1);
timeouts.shift()();
assert.equal(focusCalls, 1);

// User starts typing/pasting the new token.
elements.tokenInput.value = "new-token-in-progress";

// A second concurrent 401 arrives while the dialog is already open.
await assert.rejects(() => ctx.apiFetch("api/transcribe/settings"), /unauthorized/);

assert.equal(elements.tokenInput.value, "new-token-in-progress");
assert.equal(elements.tokenError.hidden, false);
assert.equal(timeouts.length, 0);
assert.equal(focusCalls, 1);
""")


def test_stale_inflight_401_after_token_save_does_not_reopen_dialog():
    _run_node(r"""
let resolveStale;
fetchImpl = (path) => {
  if (path === "api/contacts") {
    return new Promise((resolve) => { resolveStale = resolve; });
  }
  return Promise.resolve({
    status: 200,
    ok: true,
    json: async () => ({ signal: true, whatsapp: false, telegram: false }),
  });
};

// Start a request with the old token.
const staleReq = ctx.apiFetch("api/contacts");

// User saves the new token before the stale request responds.
state.token = "new-token";
state.authInvalid = false;
elements.settingsDialog.close();

// Now the old request returns 401.
resolveStale({ status: 401, ok: false, json: async () => ({ detail: "Unauthorized" }) });
await assert.rejects(() => staleReq, /unauthorized/);

// Must NOT invalidate the new token or reopen the dialog.
assert.equal(state.authInvalid, false);
assert.equal(elements.settingsDialog.open, false);

// updateBackendStatuses() works again with the new token.
await ctx.updateBackendStatuses();
assert.equal(fetchCalls[1].path, "api/status");
assert.equal(fetchCalls[1].auth, "Bearer new-token");
assert.deepEqual({ ...state.backendStatuses }, { signal: true, whatsapp: false, telegram: false });
""")
