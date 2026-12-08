/**
 * @urmail/plugin-ui-sdk — Zero-dependency postMessage Bridge client for
 * opaque-origin sandboxed plugin UI iframes (v1).
 *
 * Licensed under the Apache License, Version 2.0.
 */
(function (global) {
  "use strict";

  var PLUGIN_UI_BRIDGE_CHANNEL = "urmail:plugin-ui-bridge";
  var DEFAULT_TIMEOUT_MS = 15000;

  function applyThemeMode(mode) {
    if (typeof document === "undefined" || !document.documentElement) return;
    if (typeof mode !== "string" || !mode.trim()) return;
    var normalized = mode.trim().toLowerCase();
    document.documentElement.dataset.theme = normalized;
    if (normalized === "dark") {
      document.documentElement.classList.add("dark");
    } else if (normalized === "light") {
      document.documentElement.classList.remove("dark");
    }
  }

  function applyThemeTokens(tokens) {
    if (typeof document === "undefined" || !document.documentElement) return;
    if (!tokens || typeof tokens !== "object") return;
    var root = document.documentElement.style;
    var setIfValid = function (prop, value) {
      if (typeof value === "string" && value.trim() !== "") {
        root.setProperty(prop, value.trim());
      }
    };
    var pick = function () {
      for (var i = 0; i < arguments.length; i++) {
        var val = tokens[arguments[i]];
        if (typeof val === "string" && val.trim() !== "") {
          return val.trim();
        }
      }
      return "";
    };

    setIfValid("--bg", pick("--vellum-ground", "--background"));
    setIfValid("--surface", pick("--vellum-surface", "--card"));
    setIfValid("--ink", pick("--vellum-ink", "--foreground"));
    setIfValid(
      "--muted",
      pick("--vellum-ink-secondary", "--vellum-ink-muted", "--muted-foreground")
    );
    setIfValid("--border", pick("--vellum-border", "--border"));
    setIfValid("--cta", pick("--vellum-cta", "--primary"));
    setIfValid(
      "--cta-fg",
      pick("--vellum-cta-foreground", "--primary-foreground")
    );
    setIfValid("--danger", pick("--vellum-danger", "--destructive"));
  }

  function createPluginUIBridge(options) {
    var opts = options || {};
    var timeoutMs =
      typeof opts.timeoutMs === "number" ? opts.timeoutMs : DEFAULT_TIMEOUT_MS;
    var targetOrigin = opts.targetOrigin || "*";
    var pending = new Map();
    var themeListeners = new Set();
    var sequence = 0;
    var destroyed = false;
    var autoSyncRegistered = false;

    function getTargetWindow() {
      if (opts.targetWindow) return opts.targetWindow;
      if (
        typeof window !== "undefined" &&
        window.parent &&
        window.parent !== window
      ) {
        return window.parent;
      }
      return null;
    }

    function handleMessage(event) {
      var target = getTargetWindow();
      if (target && event.source && event.source !== target) {
        return;
      }
      var data = event.data;
      if (!data || typeof data !== "object") return;

      if (
        data.channel === PLUGIN_UI_BRIDGE_CHANNEL &&
        data.event === "themeChanged"
      ) {
        var payload = {
          theme_mode: data.theme_mode,
          tokens: data.tokens
        };
        themeListeners.forEach(function (listener) {
          try {
            listener(payload);
          } catch (_) {
            // Ignore listener errors so other subscribers continue receiving updates.
          }
        });
        return;
      }

      if (typeof data.id !== "string") return;
      var entry = pending.get(data.id);
      if (!entry) return;
      pending.delete(data.id);
      if (entry.timer !== null) {
        clearTimeout(entry.timer);
      }
      if (data.error !== undefined) {
        var msg =
          typeof data.error === "string"
            ? data.error
            : (data.error && data.error.message) || "Plugin UI bridge error";
        var err = new Error(msg);
        if (typeof data.error === "object" && data.error && data.error.code) {
          err.code = data.error.code;
        }
        entry.reject(err);
        return;
      }
      entry.resolve(data.result);
    }

    if (typeof window !== "undefined") {
      window.addEventListener("message", handleMessage);
    }

    function call(method, params) {
      if (destroyed) {
        return Promise.reject(new Error("Plugin UI bridge has been destroyed"));
      }
      var target = getTargetWindow();
      if (!target) {
        return Promise.reject(
          new Error("Plugin UI bridge host window unavailable")
        );
      }
      var id = "urmail-ui-" + ++sequence + "-" + Date.now().toString(36);
      return new Promise(function (resolve, reject) {
        var timer =
          timeoutMs > 0
            ? setTimeout(function () {
                if (!pending.has(id)) return;
                pending.delete(id);
                reject(new Error("Plugin UI bridge call timed out: " + method));
              }, timeoutMs)
            : null;

        pending.set(id, {
          resolve: resolve,
          reject: reject,
          timer: timer
        });

        target.postMessage(
          {
            channel: PLUGIN_UI_BRIDGE_CHANNEL,
            id: id,
            method: method,
            params: params
          },
          targetOrigin
        );
      });
    }

    var bridge = {
      rpc: function (method, path, body) {
        return call("rpc", { method: method, path: path, body: body });
      },
      getThemeTokens: function () {
        return call("getThemeTokens");
      },
      getContext: function () {
        return call("getContext");
      },
      getLocale: function () {
        return call("getContext").then(function (ctx) {
          if (ctx && typeof ctx.locale === "string" && ctx.locale.trim()) {
            return ctx.locale.trim();
          }
          if (typeof navigator !== "undefined" && navigator.language) {
            return navigator.language;
          }
          return "en";
        });
      },
      emitAction: function (type, payload) {
        return call("emitAction", { type: type, payload: payload });
      },
      resize: function (height) {
        return call("resize", { height: height });
      },
      notify: function (level, messageKey, params) {
        return call("notify", {
          level: level,
          messageKey: messageKey,
          params: params
        });
      },
      onThemeChanged: function (listener) {
        if (typeof listener !== "function") {
          return function () {};
        }
        themeListeners.add(listener);
        return function () {
          themeListeners.delete(listener);
        };
      },
      syncThemeTokens: function (initial) {
        if (!autoSyncRegistered) {
          autoSyncRegistered = true;
          bridge.onThemeChanged(function (ev) {
            if (ev && ev.theme_mode) applyThemeMode(ev.theme_mode);
            if (ev && ev.tokens) applyThemeTokens(ev.tokens);
          });
        }
        if (initial && typeof initial === "object") {
          if (initial.theme_mode) applyThemeMode(initial.theme_mode);
          if (initial.tokens) applyThemeTokens(initial.tokens);
          return Promise.resolve(initial);
        }
        return Promise.all([
          bridge.getContext().catch(function () {
            return null;
          }),
          bridge.getThemeTokens().catch(function () {
            return null;
          })
        ]).then(function (pair) {
          var ctx = pair[0];
          var tokens = pair[1];
          if (ctx && ctx.theme_mode) applyThemeMode(ctx.theme_mode);
          if (tokens) applyThemeTokens(tokens);
          return {
            theme_mode: ctx && ctx.theme_mode,
            tokens: tokens
          };
        });
      },
      destroy: function () {
        if (destroyed) return;
        destroyed = true;
        if (typeof window !== "undefined") {
          window.removeEventListener("message", handleMessage);
        }
        themeListeners.clear();
        pending.forEach(function (entry, id) {
          if (entry.timer !== null) {
            clearTimeout(entry.timer);
          }
          entry.reject(new Error("Plugin UI bridge destroyed"));
          pending.delete(id);
        });
      }
    };

    return bridge;
  }

  global.UrmailPluginUISDK = {
    PLUGIN_UI_BRIDGE_CHANNEL: PLUGIN_UI_BRIDGE_CHANNEL,
    createPluginUIBridge: createPluginUIBridge,
    applyThemeMode: applyThemeMode,
    applyThemeTokens: applyThemeTokens
  };
})(typeof window !== "undefined" ? window : globalThis);
