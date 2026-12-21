// Node.js unit test for the optional read-only userscript. No browser needed.
// Run: node userscripts/task-summary.test.js
"use strict";
const fs = require("fs");
const path = require("path");
const vm = require("vm");
const assert = require("assert");

class Element {
  constructor(tag) {
    this.tagName = tag;
    this.id = "";
    this.className = "";
    this.style = {};
    this.children = [];
    this.parentNode = null;
    this.attrs = {};
    this._text = "";
    this._listeners = [];
  }
  setAttribute(k, v) { this.attrs[k] = String(v); }
  appendChild(c) { c.parentNode = this; this.children.push(c); return c; }
  removeChild(c) {
    const i = this.children.indexOf(c);
    if (i >= 0) this.children.splice(i, 1);
    c.parentNode = null;
  }
  get firstChild() { return this.children[0] || null; }
  get textContent() { return this._text + this.children.map((c) => c.textContent).join(""); }
  set textContent(v) { this._text = String(v); this.children = []; }
  addEventListener(type, fn) { this._listeners.push({ type, fn }); }
  removeEventListener(type, fn) {
    this._listeners = this._listeners.filter((l) => !(l.type === type && l.fn === fn));
  }
  findById(id) {
    if (this.id === id) return this;
    for (const c of this.children) {
      const found = c.findById(id);
      if (found) return found;
    }
    return null;
  }
}

function makeSandbox() {
  const body = new Element("body");
  const document = {
    readyState: "complete",
    body,
    createElement: (tag) => new Element(tag),
    getElementById: (id) => body.findById(id),
    addEventListener() {},
    removeEventListener() {},
  };
  const win = {
    _listeners: [],
    addEventListener(type, fn) {
      this._listeners.push({ type, fn });
    },
    removeEventListener(type, fn) {
      this._listeners = this._listeners.filter((l) => !(l.type === type && l.fn === fn));
    },
    dispatchEvent(ev) {
      for (const l of this._listeners.slice()) {
        if (l.type === ev.type) l.fn(ev);
      }
    },
  };
  const sandbox = { window: win, document, console, setTimeout, clearTimeout };
  sandbox.globalThis = sandbox;
  win.window = win;
  return sandbox;
}

const src = fs.readFileSync(path.join(__dirname, "task-summary.js"), "utf8");
const sandbox = makeSandbox();
const ctx = vm.createContext(sandbox);

// First load mounts one panel with unavailable values by default.
vm.runInContext(src, ctx);
let panel = sandbox.document.getElementById("gemini-workspace-task-summary");
assert.ok(panel, "panel should be mounted");
assert.strictEqual(panel.children.length > 0, true);
assert.ok(panel.textContent.includes("不可用"), "missing values must show unavailable");
assert.strictEqual(sandbox.window._listeners.length, 1, "one event listener expected");

// Repeated load must unmount old instance first: no duplicate panels/listeners.
vm.runInContext(src, ctx);
assert.strictEqual(
  sandbox.document.body.children.filter((c) => c.id === "gemini-workspace-task-summary").length,
  1,
  "reload must not duplicate panel"
);
assert.strictEqual(sandbox.window._listeners.length, 1, "reload must not duplicate listener");

// Update via CustomEvent; text is rendered safely via textContent.
sandbox.window.dispatchEvent({
  type: "gemini-workspace-status",
  detail: {
    workspace: "abc123",
    branch: "main<script>",
    changes: 2,
    last_verified: "PASS",
    tool_calls: 5,
    duration_ms: 12.4,
    output_bytes: 1024,
    isolation: "bwrap",
  },
});
panel = sandbox.document.getElementById("gemini-workspace-task-summary");
assert.ok(panel.textContent.includes("main<script>"), "branch text rendered literally");
assert.ok(panel.textContent.includes("PASS"), "verified state rendered");
assert.ok(!panel.textContent.includes("<b>"), "no HTML injection");

// Hostile control characters are escaped.
sandbox.window.dispatchEvent({
  type: "gemini-workspace-status",
  detail: { branch: "bad\u001b[31m", changes: -1, tool_calls: "NaN" },
});
panel = sandbox.document.getElementById("gemini-workspace-task-summary");
assert.ok(panel.textContent.includes("\\x1b"), "control characters escaped");
assert.ok(panel.textContent.includes("不可用"), "invalid numbers show unavailable");

// Unmount removes panel and listener; native functionality is untouched.
const handle = sandbox.window.__geminiWorkspaceTaskSummary;
assert.strictEqual(typeof handle.unmount, "function");
handle.unmount();
assert.strictEqual(sandbox.document.getElementById("gemini-workspace-task-summary"), null);
assert.strictEqual(sandbox.window._listeners.length, 0, "listeners removed on unmount");

// A third load after unmount mounts cleanly again.
vm.runInContext(src, ctx);
assert.ok(sandbox.document.getElementById("gemini-workspace-task-summary"));
console.log("userscript tests passed");
