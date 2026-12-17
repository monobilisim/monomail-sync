(function () {
  "use strict";

  var THEME_KEY = "mms_theme";

  function getStoredTheme() {
    try {
      var v = window.localStorage.getItem(THEME_KEY);
      if (v === "dark" || v === "light") {
        return v;
      }
    } catch (_) {
      // Ignore storage errors in restricted contexts.
    }
    return "light";
  }

  function applyTheme(theme) {
    var norm = theme === "dark" ? "dark" : "light";
    document.documentElement.setAttribute("data-theme", norm);
    try {
      window.localStorage.setItem(THEME_KEY, norm);
    } catch (_) {
      // Ignore storage errors.
    }
    updateThemeButtonLabel(norm);
  }

  function updateThemeButtonLabel(theme) {
    var btn = document.getElementById("theme-toggle-btn");
    if (!btn) return;
    var key = theme === "dark" ? "common.theme_light" : "common.theme_dark";
    btn.textContent = t(key);
  }

  applyTheme(getStoredTheme());

  var state = {
    lang: (document.querySelector('meta[name="app-lang"]') || {}).content || "en",
    strings: {},
    readyPromise: null
  };

  function getCSRF() {
    var meta = document.querySelector('meta[name="csrf-token"]');
    return meta ? meta.getAttribute("content") || "" : "";
  }

  function setCSRF(token) {
    if (!token) return;
    var meta = document.querySelector('meta[name="csrf-token"]');
    if (meta) {
      meta.setAttribute("content", token);
    }
    var inputs = document.querySelectorAll('input[name="csrf_token"]');
    for (var i = 0; i < inputs.length; i++) {
      inputs[i].value = token;
    }
  }

  function t(key) {
    if (state.strings && Object.prototype.hasOwnProperty.call(state.strings, key)) {
      return state.strings[key];
    }
    return key;
  }

  function ready() {
    if (!state.readyPromise) {
      state.readyPromise = fetch("/api/i18n?lang=" + encodeURIComponent(state.lang), {
        credentials: "same-origin",
        headers: { "Accept": "application/json" }
      })
        .then(function (res) {
          if (!res.ok) throw new Error("i18n load failed");
          return res.json();
        })
        .then(function (data) {
          if (data && data.strings) {
            state.strings = data.strings;
          }
          if (data && data.lang) {
            state.lang = data.lang;
          }
          updateThemeButtonLabel(getStoredTheme());
          return state.strings;
        })
        .catch(function () {
          return state.strings;
        });
    }
    return state.readyPromise;
  }

  function apiFetch(url, options) {
    var opts = options ? Object.assign({}, options) : {};
    opts.credentials = "same-origin";
    var method = (opts.method || "GET").toUpperCase();
    var headers = Object.assign({ "Accept": "application/json" }, opts.headers || {});
    if (method !== "GET" && method !== "HEAD") {
      headers["X-CSRF-Token"] = getCSRF();
    }
    if (opts.json !== undefined) {
      headers["Content-Type"] = "application/json";
      opts.body = JSON.stringify(opts.json);
      delete opts.json;
    }
    opts.headers = headers;

    return fetch(url, opts).then(function (res) {
      var contentType = (res.headers.get("Content-Type") || "").toLowerCase();
      if (contentType.indexOf("application/json") !== -1) {
        return res.json().then(function (data) {
          if (!res.ok) {
            var err = new Error((data && data.error) || res.statusText || "Request failed");
            err.status = res.status;
            err.data = data;
            throw err;
          }
          return data;
        });
      }
      if (!res.ok) {
        var err2 = new Error(res.statusText || "Request failed");
        err2.status = res.status;
        throw err2;
      }
      return res.text();
    });
  }

  function showToast(message, type) {
    var container = document.getElementById("toast-container");
    if (!container || !message) return;
    var el = document.createElement("div");
    el.className = "toast" + (type === "success" ? " toast--success" : type === "error" ? " toast--error" : "");
    el.textContent = message;
    container.appendChild(el);
    window.setTimeout(function () {
      if (el.parentNode) {
        el.parentNode.removeChild(el);
      }
    }, 4500);
  }

  function formatUnixTime(ts) {
    if (!ts || ts <= 0) return "-";
    try {
      var d = new Date(ts * 1000);
      return d.toLocaleString(state.lang === "tr" ? "tr-TR" : "en-US");
    } catch (_) {
      return String(ts);
    }
  }

  function tlsLabel(mode) {
    if (mode === "starttls") return t("common.tls_mode_starttls");
    if (mode === "none") return t("common.tls_mode_none");
    if (mode === "ews") return t("common.tls_mode_ews");
    return t("common.tls_mode_tls");
  }

  function clearEl(node) {
    while (node && node.firstChild) {
      node.removeChild(node.firstChild);
    }
  }

  function el(tag, className, text) {
    var node = document.createElement(tag);
    if (className) node.className = className;
    if (text !== undefined && text !== null) node.textContent = String(text);
    return node;
  }

  function updateDomainBannerFromDomain(domain) {
    var banner = document.getElementById("active-domain-banner");
    if (!banner || !domain) return;

    banner.dataset.activeDomainId = String(domain.id);
    banner.dataset.activeDomainName = domain.name || "";
    banner.dataset.sourceServer = domain.source_server || "";
    banner.dataset.sourcePort = String(domain.source_port || 993);
    banner.dataset.sourceTls = domain.source_tls_mode || "tls";
    banner.dataset.sourceSkipTls = String(Boolean(domain.source_skip_tls_verify));
    banner.dataset.sourceSuffix = domain.source_domain_suffix || "";
    banner.dataset.destServer = domain.dest_server || "";
    banner.dataset.destPort = String(domain.dest_port || 993);
    banner.dataset.destTls = domain.dest_tls_mode || "tls";
    banner.dataset.destSkipTls = String(Boolean(domain.dest_skip_tls_verify));
    banner.dataset.destSuffix = domain.dest_domain_suffix || "";

    var titleEl = document.getElementById("banner-domain-title");
    if (titleEl) {
      titleEl.textContent = domain.display_name
        ? domain.display_name + " (" + domain.name + ")"
        : domain.name;
    }

    var pathEl = document.getElementById("banner-domain-path");
    if (pathEl) {
      clearEl(pathEl);
      var srcSpan = el("span", "", (domain.source_server || "") + ":" + (domain.source_port || 993) + " (" + tlsLabel(domain.source_tls_mode) + ")");
      var arrow = el("span", "domain-path-arrow", "->");
      arrow.setAttribute("aria-hidden", "true");
      var dstSpan = el("span", "", (domain.dest_server || "") + ":" + (domain.dest_port || 993) + " (" + tlsLabel(domain.dest_tls_mode) + ")");
      pathEl.appendChild(srcSpan);
      pathEl.appendChild(arrow);
      pathEl.appendChild(dstSpan);
    }

    var selectEl = document.getElementById("global-domain-switch");
    if (selectEl) {
      selectEl.value = String(domain.id);
    }

    var placeholderBanner = document.getElementById("setup-placeholder-banner");
    var isPlaceholder =
      (domain.source_server || "").toLowerCase() === "imap.example.com" ||
      (domain.dest_server || "").toLowerCase() === "imap.example.com";
    if (placeholderBanner) {
      placeholderBanner.classList.toggle("hidden", !isPlaceholder);
    }
  }

  function refreshGlobalDomainSelect(domains, activeID) {
    var selectEl = document.getElementById("global-domain-switch");
    if (!selectEl || !Array.isArray(domains)) return;
    clearEl(selectEl);
    var activeDom = null;
    for (var i = 0; i < domains.length; i++) {
      var d = domains[i];
      var opt = document.createElement("option");
      opt.value = String(d.id);
      opt.textContent = d.display_name ? d.display_name + " (" + d.name + ")" : d.name;
      if (d.id === activeID || d.is_active) {
        opt.selected = true;
        activeDom = d;
      }
      selectEl.appendChild(opt);
    }
    if (activeDom) {
      updateDomainBannerFromDomain(activeDom);
    }
  }

  function wireGlobalControls() {
    updateThemeButtonLabel(getStoredTheme());

    var themeBtn = document.getElementById("theme-toggle-btn");
    if (themeBtn) {
      themeBtn.addEventListener("click", function () {
        var current = document.documentElement.getAttribute("data-theme") === "dark" ? "dark" : "light";
        applyTheme(current === "dark" ? "light" : "dark");
      });
    }

    var langButtons = document.querySelectorAll("[data-lang-btn]");
    for (var i = 0; i < langButtons.length; i++) {
      langButtons[i].addEventListener("click", function (evt) {
        var nextLang = evt.currentTarget.getAttribute("data-lang-btn");
        if (!nextLang || nextLang === state.lang) return;
        apiFetch("/api/language", {
          method: "POST",
          json: { lang: nextLang }
        })
          .then(function () {
            window.location.reload();
          })
          .catch(function (err) {
            showToast(err.message, "error");
          });
      });
    }

    var domainSwitch = document.getElementById("global-domain-switch");
    if (domainSwitch) {
      domainSwitch.addEventListener("change", function (evt) {
        var targetID = evt.target.value;
        if (!targetID) return;
        apiFetch("/api/domains/" + encodeURIComponent(targetID) + "/activate", {
          method: "POST"
        })
          .then(function (data) {
            if (data && data.domain) {
              updateDomainBannerFromDomain(data.domain);
              showToast(t("domains.activated_success"), "success");
              document.dispatchEvent(new CustomEvent("mms:domain-changed", { detail: data.domain }));
            } else {
              window.location.reload();
            }
          })
          .catch(function (err) {
            showToast(err.message, "error");
          });
      });
    }
  }

  document.addEventListener("DOMContentLoaded", function () {
    wireGlobalControls();
    ready();
  });

  window.MMS = {
    ready: ready,
    t: t,
    lang: function () { return state.lang; },
    getCSRF: getCSRF,
    setCSRF: setCSRF,
    apiFetch: apiFetch,
    showToast: showToast,
    formatUnixTime: formatUnixTime,
    tlsLabel: tlsLabel,
    clearEl: clearEl,
    el: el,
    updateDomainBannerFromDomain: updateDomainBannerFromDomain,
    refreshGlobalDomainSelect: refreshGlobalDomainSelect
  };
})();
