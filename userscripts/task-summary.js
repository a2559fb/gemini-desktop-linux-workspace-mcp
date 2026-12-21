/*
 * Gemini Workspace optional read-only presentation panel.
 *
 * This userscript only renders a small status panel. It does not read chat
 * content, call the network, access credentials, or change Gemini behavior.
 * Data comes from an optional read-only global or CustomEvent exposed by a
 * future local event outlet:
 *
 *   window.__geminiWorkspaceStatus = { workspace, branch, changes, ... }
 *   window.dispatchEvent(new CustomEvent("gemini-workspace-status", { detail: {...} }))
 *
 * Unknown or missing values are displayed as "不可用" (unavailable). Repeated
 * loads and hot reloads call the previous instance's unmount() first, so
 * panels and listeners are never duplicated. Disabling the script leaves
 * native Gemini Tasks functionality untouched.
 */
(function () {
  "use strict";
  var NS = "__geminiWorkspaceTaskSummary";
  var PANEL_ID = "gemini-workspace-task-summary";
  var EVENT_NAME = "gemini-workspace-status";
  var UNAVAILABLE = "不可用";

  // Clean up any previous mount first (idempotent reload/hot-reload).
  try {
    if (window[NS] && typeof window[NS].unmount === "function") {
      window[NS].unmount();
    }
  } catch (_) {}

  var mounted = false;
  var panel = null;
  var domReadyListener = null;
  var listeners = [];

  function addListener(target, type, fn) {
    if (!target || typeof target.addEventListener !== "function") return;
    target.addEventListener(type, fn);
    listeners.push({ target: target, type: type, fn: fn });
  }

  function removeAllListeners() {
    for (var i = 0; i < listeners.length; i++) {
      var l = listeners[i];
      try {
        l.target.removeEventListener(l.type, l.fn);
      } catch (_) {}
    }
    listeners = [];
  }

  function safeText(v, max) {
    if (v === null || v === undefined || v === "") return UNAVAILABLE;
    var s = String(v);
    if (s.length > max) s = s.slice(0, max) + "…";
    // Control characters are escaped for safe terminal-like display.
    return s.replace(/[\u0000-\u001f\u007f]/g, function (c) {
      return "\\x" + c.charCodeAt(0).toString(16).padStart(2, "0");
    });
  }

  function safeNumber(v) {
    return typeof v === "number" && isFinite(v) && v >= 0 ? String(Math.round(v)) : UNAVAILABLE;
  }

  function readStatus() {
    if (window.__geminiWorkspaceStatus && typeof window.__geminiWorkspaceStatus === "object") {
      return window.__geminiWorkspaceStatus;
    }
    return null;
  }

  function render(status) {
    if (!panel) return;
    while (panel.firstChild) panel.removeChild(panel.firstChild);
    var s = status && typeof status === "object" ? status : {};
    var rows = [
      ["工作区", safeText(s.workspace, 120)],
      ["分支", safeText(s.branch, 120)],
      ["修改", safeNumber(s.changes)],
      ["最近验证", safeText(s.last_verified, 80)],
      ["工具次数", safeNumber(s.tool_calls)],
      ["耗时(ms)", safeNumber(s.duration_ms)],
      ["输出字节", safeNumber(s.output_bytes)],
      ["隔离", safeText(s.isolation, 40)],
    ];
    var title = document.createElement("div");
    title.className = "gwt-title";
    title.textContent = "Gemini Workspace · 只读";
    panel.appendChild(title);
    for (var i = 0; i < rows.length; i++) {
      var row = document.createElement("div");
      row.className = "gwt-row";
      var k = document.createElement("span");
      k.className = "gwt-key";
      k.textContent = rows[i][0];
      var v = document.createElement("span");
      v.className = "gwt-value";
      v.textContent = rows[i][1];
      row.appendChild(k);
      row.appendChild(v);
      panel.appendChild(row);
    }
  }

  function mount() {
    if (mounted) return;
    if (!document || !document.body) return;
    var existing = document.getElementById(PANEL_ID);
    if (existing && existing.parentNode) existing.parentNode.removeChild(existing);
    panel = document.createElement("aside");
    panel.id = PANEL_ID;
    panel.setAttribute("aria-label", "Gemini workspace status");
    panel.style.position = "fixed";
    panel.style.right = "12px";
    panel.style.bottom = "12px";
    panel.style.zIndex = "2147483000";
    panel.style.maxWidth = "300px";
    panel.style.padding = "8px 10px";
    panel.style.font = "12px/1.5 system-ui, sans-serif";
    panel.style.background = "rgba(20,20,20,0.88)";
    panel.style.color = "#f2f2f2";
    panel.style.borderRadius = "8px";
    panel.style.pointerEvents = "none";
    document.body.appendChild(panel);
    mounted = true;
    render(readStatus());
  }

  function onStatusEvent(ev) {
    if (!ev || typeof ev !== "object") return;
    render(ev.detail);
  }

  function unmount() {
    if (panel && panel.parentNode) panel.parentNode.removeChild(panel);
    panel = null;
    mounted = false;
    removeAllListeners();
    if (domReadyListener) {
      try {
        document.removeEventListener("DOMContentLoaded", domReadyListener);
      } catch (_) {}
      domReadyListener = null;
    }
  }

  addListener(window, EVENT_NAME, onStatusEvent);

  if (document.readyState === "loading") {
    domReadyListener = function () {
      domReadyListener = null;
      mount();
    };
    document.addEventListener("DOMContentLoaded", domReadyListener);
  } else {
    mount();
  }

  // Expose only the cleanup and version handles.
  window[NS] = { version: "0.2.0", unmount: unmount };
})();
