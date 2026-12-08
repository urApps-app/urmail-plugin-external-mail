/**
 * @urmail/plugin-ui-sdk — Zero-dependency postMessage Bridge client for
 * opaque-origin sandboxed plugin UI iframes (v1.1).
 *
 * Licensed under the Apache License, Version 2.0.
 */
(function (global) {
  "use strict";

  var PLUGIN_UI_BRIDGE_CHANNEL = "urmail:plugin-ui-bridge";
  var DEFAULT_TIMEOUT_MS = 15000;
  var BASE_CSS_HREF = "/_plugin-sdk/ui-base.css";
  var FALLBACK_STYLE_ID = "urmail-plugin-sdk-fallback";

  function injectBaseStylesheet() {
    if (typeof document === "undefined" || !document.head) return;

    if (!document.getElementById(FALLBACK_STYLE_ID)) {
      var fallback = document.createElement("style");
      fallback.id = FALLBACK_STYLE_ID;
      fallback.textContent =
        ":root{" +
        "--bg:var(--background,#f8fafc);" +
        "--surface:var(--card,#ffffff);" +
        "--surface-muted:var(--muted,#f1f5f9);" +
        "--ink:var(--foreground,#0f172a);" +
        "--muted:var(--muted-foreground,#64748b);" +
        "--border:var(--border,#e2e8f0);" +
        "--cta:var(--primary,#0369a1);" +
        "--cta-fg:var(--primary-foreground,#ffffff);" +
        "--danger:var(--destructive,#dc2626);" +
        "--ring:var(--ring,#0369a1);" +
        "--radius:0.5rem;" +
        "--vellum-radius-sm:0.375rem;" +
        "--vellum-radius-md:0.5rem;" +
        "--vellum-radius-lg:0.75rem;" +
        "--vellum-font-family:system-ui,-apple-system,BlinkMacSystemFont,'Segoe UI',Roboto,sans-serif" +
        "}" +
        "*,*::before,*::after{box-sizing:border-box}" +
        "body{margin:0;background:var(--bg);color:var(--ink);font-family:var(--vellum-font-family);font-size:14px;line-height:1.5}";
      document.head.appendChild(fallback);
    }

    if (!document.querySelector('link[href="' + BASE_CSS_HREF + '"]')) {
      var link = document.createElement("link");
      link.rel = "stylesheet";
      link.href = BASE_CSS_HREF;
      document.head.appendChild(link);
    }
  }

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

    var bg = pick("--vellum-ground", "--background");
    var surface = pick("--vellum-surface", "--card");
    var surfaceMuted = pick("--vellum-surface-muted", "--muted", "--secondary");
    var ink = pick("--vellum-ink", "--foreground");
    var mutedFg = pick(
      "--vellum-ink-secondary",
      "--vellum-ink-muted",
      "--muted-foreground"
    );
    var border = pick("--vellum-border", "--border");
    var cta = pick("--primary", "--brand-primary", "--vellum-cta");
    var ctaFg = pick("--vellum-cta-foreground", "--primary-foreground");
    var danger = pick("--vellum-danger", "--destructive");
    var ring = pick("--ring", "--vellum-ring", "--primary", "--brand-primary");
    var accent = pick("--accent", "--vellum-accent", "--secondary");
    var radius = pick("--radius", "--vellum-radius-md", "--vellum-radius");
    var radiusSm = pick("--vellum-radius-sm", "--radius-sm", "--radius");
    var radiusMd = pick("--vellum-radius-md", "--radius", "--radius-md");
    var radiusLg = pick("--vellum-radius-lg", "--radius-lg", "--radius");
    var fontFamily = pick("--vellum-font-family", "--font-sans");

    setIfValid("--bg", bg);
    setIfValid("--background", bg);
    setIfValid("--surface", surface);
    setIfValid("--card", surface);
    setIfValid("--surface-muted", surfaceMuted);
    setIfValid("--muted", mutedFg);
    setIfValid("--muted-foreground", mutedFg);
    setIfValid("--ink", ink);
    setIfValid("--foreground", ink);
    setIfValid("--border", border);
    setIfValid("--cta", cta);
    setIfValid("--primary", cta);
    setIfValid("--cta-fg", ctaFg);
    setIfValid("--primary-foreground", ctaFg);
    setIfValid("--danger", danger);
    setIfValid("--destructive", danger);
    setIfValid("--ring", ring);
    setIfValid("--accent", accent);
    setIfValid("--radius", radius);
    setIfValid("--vellum-radius-sm", radiusSm);
    setIfValid("--vellum-radius-md", radiusMd);
    setIfValid("--vellum-radius-lg", radiusLg);
    setIfValid("--vellum-font-family", fontFamily);
    setIfValid("--font-sans", fontFamily);
  }

  function createTranslator(messages) {
    var dict = messages && typeof messages === "object" ? messages : {};
    return function t(key, fallbackOrParams, maybeParams) {
      var fallback = key;
      var params = null;
      if (typeof fallbackOrParams === "string") {
        fallback = fallbackOrParams;
        if (maybeParams && typeof maybeParams === "object") {
          params = maybeParams;
        }
      } else if (fallbackOrParams && typeof fallbackOrParams === "object") {
        params = fallbackOrParams;
      }

      var raw =
        Object.prototype.hasOwnProperty.call(dict, key) &&
        typeof dict[key] === "string" &&
        dict[key] !== ""
          ? dict[key]
          : fallback;

      if (!params) return raw;
      return raw.replace(/\{\{\s*([\w.-]+)\s*\}\}|\{\s*([\w.-]+)\s*\}/g, function (match, k1, k2) {
        var name = k1 || k2;
        if (Object.prototype.hasOwnProperty.call(params, name) && params[name] !== undefined && params[name] !== null) {
          return String(params[name]);
        }
        return match;
      });
    };
  }

  function applyDomTranslations(t, root) {
    if (typeof t !== "function") return;
    var container = root || (typeof document !== "undefined" ? document : null);
    if (!container || typeof container.querySelectorAll !== "function") return;

    var textNodes = container.querySelectorAll("[data-i18n]");
    for (var i = 0; i < textNodes.length; i++) {
      var el = textNodes[i];
      var key = el.getAttribute("data-i18n");
      if (!key) continue;
      var fallback = el.getAttribute("data-i18n-default");
      if (fallback === null) {
        fallback = el.textContent || key;
        el.setAttribute("data-i18n-default", fallback);
      }
      el.textContent = t(key, fallback);
    }

    var placeholderNodes = container.querySelectorAll("[data-i18n-placeholder]");
    for (var j = 0; j < placeholderNodes.length; j++) {
      var pEl = placeholderNodes[j];
      var pKey = pEl.getAttribute("data-i18n-placeholder");
      if (!pKey) continue;
      var pFallback = pEl.getAttribute("data-i18n-placeholder-default");
      if (pFallback === null) {
        pFallback = pEl.getAttribute("placeholder") || pKey;
        pEl.setAttribute("data-i18n-placeholder-default", pFallback);
      }
      pEl.setAttribute("placeholder", t(pKey, pFallback));
    }

    var titleNodes = container.querySelectorAll("[data-i18n-title]");
    for (var k = 0; k < titleNodes.length; k++) {
      var tEl = titleNodes[k];
      var tKey = tEl.getAttribute("data-i18n-title");
      if (!tKey) continue;
      var tFallback = tEl.getAttribute("data-i18n-title-default");
      if (tFallback === null) {
        tFallback = tEl.getAttribute("title") || tKey;
        tEl.setAttribute("data-i18n-title-default", tFallback);
      }
      tEl.setAttribute("title", t(tKey, tFallback));
    }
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

    if (opts.injectBaseCSS !== false) {
      injectBaseStylesheet();
    }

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
      t: createTranslator({}),
      messages: {},
      rpc: function (method, path, body) {
        return call("rpc", { method: method, path: path, body: body });
      },
      getThemeTokens: function () {
        return call("getThemeTokens");
      },
      getContext: function () {
        return call("getContext");
      },
      getTranslations: function (locale) {
        return call("getTranslations", locale ? { locale: locale } : {});
      },
      loadTranslations: function (locale, root) {
        return bridge.getTranslations(locale).then(function (res) {
          var messages =
            res && typeof res === "object" && res.messages && typeof res.messages === "object"
              ? res.messages
              : res && typeof res === "object"
                ? res
                : {};
          var translator = createTranslator(messages);
          bridge.messages = messages;
          bridge.t = translator;
          applyDomTranslations(translator, root);
          return {
            locale: (res && res.locale) || locale || "en",
            messages: messages,
            t: translator
          };
        }).catch(function () {
          var translator = createTranslator(bridge.messages || {});
          bridge.t = translator;
          applyDomTranslations(translator, root);
          return {
            locale: locale || "en",
            messages: bridge.messages || {},
            t: translator
          };
        });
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
    applyThemeTokens: applyThemeTokens,
    injectBaseStylesheet: injectBaseStylesheet,
    createTranslator: createTranslator,
    applyDomTranslations: applyDomTranslations
  };
})(typeof window !== "undefined" ? window : globalThis);
