(function () {
  "use strict";

  var MMS = window.MMS;
  if (!MMS) return;

  var t = MMS.t;
  var el = MMS.el;
  var clearEl = MMS.clearEl;

  var domainsCache = [];

  function toggleTLSWarning(side) {
    var sel = document.getElementById("dom-" + side + "-tls");
    var warn = document.getElementById("dom-" + side + "-tls-warn");
    if (sel && warn) {
      warn.classList.toggle("hidden", sel.value !== "none");
    }
  }

  function applyProviderPreset(side) {
    var provSel = document.getElementById("dom-" + side + "-provider");
    var srvEl = document.getElementById("dom-" + side + "-server");
    var portEl = document.getElementById("dom-" + side + "-port");
    var tlsEl = document.getElementById("dom-" + side + "-tls");
    if (!provSel) return;

    var opt = provSel.options[provSel.selectedIndex];
    if (!opt) return;
    var host = opt.getAttribute("data-host") || "";
    var port = opt.getAttribute("data-port") || "993";
    var tlsMode = opt.getAttribute("data-tls-mode") || "tls";

    if (host && srvEl) srvEl.value = host;
    if (portEl && port) portEl.value = port;
    if (tlsEl && tlsMode) tlsEl.value = tlsMode;
    toggleTLSWarning(side);
  }

  function resetForm() {
    var form = document.getElementById("domain-form");
    if (form) form.reset();
    var idEl = document.getElementById("dom-id");
    if (idEl) idEl.value = "";
    var titleEl = document.getElementById("domain-form-title");
    if (titleEl) titleEl.textContent = t("domains.add_domain");
    var srcPort = document.getElementById("dom-src-port");
    var dstPort = document.getElementById("dom-dst-port");
    if (srcPort) srcPort.value = "993";
    if (dstPort) dstPort.value = "993";
    toggleTLSWarning("src");
    toggleTLSWarning("dst");
  }

  function populateForm(d) {
    if (!d) return;
    document.getElementById("dom-id").value = String(d.id);
    document.getElementById("dom-name").value = d.name || "";
    document.getElementById("dom-display-name").value = d.display_name || "";

    document.getElementById("dom-src-provider").value = d.source_provider || "Custom";
    document.getElementById("dom-src-server").value = d.source_server || "";
    document.getElementById("dom-src-port").value = String(d.source_port || 993);
    document.getElementById("dom-src-tls").value = d.source_tls_mode || "tls";
    document.getElementById("dom-src-skip-tls").checked = Boolean(d.source_skip_tls_verify);
    document.getElementById("dom-src-suffix").value = d.source_domain_suffix || "";

    document.getElementById("dom-dst-provider").value = d.dest_provider || "Custom";
    document.getElementById("dom-dst-server").value = d.dest_server || "";
    document.getElementById("dom-dst-port").value = String(d.dest_port || 993);
    document.getElementById("dom-dst-tls").value = d.dest_tls_mode || "tls";
    document.getElementById("dom-dst-skip-tls").checked = Boolean(d.dest_skip_tls_verify);
    document.getElementById("dom-dst-suffix").value = d.dest_domain_suffix || "";
    var davEl = document.getElementById("dom-dst-dav-url");
    if (davEl) davEl.value = d.dest_dav_url || "";

    toggleTLSWarning("src");
    toggleTLSWarning("dst");

    var titleEl = document.getElementById("domain-form-title");
    if (titleEl) titleEl.textContent = t("domains.edit_domain") + ": " + (d.display_name || d.name);

    var card = document.getElementById("domain-form-card");
    if (card && typeof card.scrollIntoView === "function") {
      card.scrollIntoView({ behavior: "smooth", block: "start" });
    }
  }

  function renderTestResult(domainName, res) {
    var box = document.getElementById("domain-test-result");
    if (!box) return;
    clearEl(box);

    var ok = Boolean(res && res.ok);
    var davWarn = Boolean(ok && res && res.dav && !res.dav.reachable);
    box.className = "alert " + (!ok ? "alert-danger" : (davWarn ? "alert-warning" : "alert-success"));

    var content = el("div", "alert-content");
    content.appendChild(el("div", "fw-bold", t("domains.reachability_title") + " - " + domainName + ": " + (ok ? t("domains.test_success") : t("domains.test_failed"))));

    if (res && res.source) {
      var srcText = t("index.source_label") + " (" + res.source.host + ":" + res.source.port + "): " +
        (res.source.reachable ? t("domains.test_source_ok") + " (" + res.source.latency_ms + "ms)" : (res.source.error || t("index.connection_failed")));
      content.appendChild(el("div", "text-sm", srcText));
    }
    if (res && res.destination) {
      var dstText = t("index.dest_label") + " (" + res.destination.host + ":" + res.destination.port + "): " +
        (res.destination.reachable ? t("domains.test_dest_ok") + " (" + res.destination.latency_ms + "ms)" : (res.destination.error || t("index.connection_failed")));
      content.appendChild(el("div", "text-sm", dstText));
    }
    if (res && res.dav) {
      var davTarget = res.dav.url ? " (" + res.dav.url + ")" : "";
      var davText = t("domains.dav_test_label") + davTarget + ": " +
        (res.dav.reachable ? t("domains.test_dav_ok") + " (" + res.dav.latency_ms + "ms)" : (res.dav.error || t("domains.test_dav_fail")));
      content.appendChild(el("div", "text-sm", davText));
    }

    box.appendChild(content);
    box.classList.remove("hidden");
  }

  function buildServerSummaryBox(label, server, port, tlsMode, skipTLS, suffix, davURL) {
    var box = el("div", "server-box");
    box.appendChild(el("div", "fw-bold", label));
    box.appendChild(el("div", "mono", (server || "-") + ":" + (port || 993)));
    box.appendChild(el("div", "text-sm text-muted", MMS.tlsLabel(tlsMode)));
    if (suffix) {
      box.appendChild(el("div", "text-sm mono", suffix));
    }
    if (davURL) {
      box.appendChild(el("div", "text-sm mono text-muted", davURL));
    }
    if (skipTLS) {
      box.appendChild(el("span", "badge badge-warning mt-sm", t("domains.skip_tls_verify")));
    }
    if (tlsMode === "none") {
      box.appendChild(el("span", "badge badge-danger mt-sm", t("common.tls_mode_none")));
    }
    return box;
  }

  function renderDomains(domains) {
    var list = document.getElementById("domains-list");
    if (!list) return;
    clearEl(list);

    if (!Array.isArray(domains) || domains.length === 0) {
      list.appendChild(el("div", "card card-body text-muted", t("domains.empty_domains")));
      return;
    }

    for (var i = 0; i < domains.length; i++) {
      (function (d) {
        var card = el("article", "domain-card" + (d.is_active ? " is-active" : ""));

        var head = el("div", "domain-card-head");
        var titleWrap = el("div");
        titleWrap.appendChild(el("h2", "card-title", d.display_name || d.name));
        titleWrap.appendChild(el("div", "text-sm mono text-muted", d.name));
        head.appendChild(titleWrap);

        if (d.is_active) {
          head.appendChild(el("span", "badge badge-info", t("domains.active_badge")));
        }
        card.appendChild(head);

        var servers = el("div", "domain-card-servers");
        servers.appendChild(buildServerSummaryBox(
          t("domains.source_section"),
          d.source_server,
          d.source_port,
          d.source_tls_mode,
          d.source_skip_tls_verify,
          d.source_domain_suffix
        ));
        servers.appendChild(buildServerSummaryBox(
          t("domains.dest_section"),
          d.dest_server,
          d.dest_port,
          d.dest_tls_mode,
          d.dest_skip_tls_verify,
          d.dest_domain_suffix,
          d.dest_dav_url
        ));
        card.appendChild(servers);

        var actions = el("div", "btn-row");

        if (!d.is_active) {
          var actBtn = el("button", "btn btn-sm btn-primary", t("domains.activate"));
          actBtn.type = "button";
          actBtn.addEventListener("click", function () {
            MMS.apiFetch("/api/domains/" + d.id + "/activate", { method: "POST" })
              .then(function () {
                MMS.showToast(t("domains.activated_success"), "success");
                loadDomains();
              })
              .catch(function (err) { MMS.showToast(err.message, "error"); });
          });
          actions.appendChild(actBtn);
        }

        var testBtn = el("button", "btn btn-sm", t("domains.test_connection"));
        testBtn.type = "button";
        testBtn.addEventListener("click", function () {
          testBtn.disabled = true;
          MMS.apiFetch("/api/domains/" + d.id + "/test", { method: "POST" })
            .then(function (res) {
              renderTestResult(d.name, res);
            })
            .catch(function (err) {
              MMS.showToast(err.message, "error");
            })
            .finally(function () {
              testBtn.disabled = false;
            });
        });
        actions.appendChild(testBtn);

        var editBtn = el("button", "btn btn-sm", t("common.edit"));
        editBtn.type = "button";
        editBtn.addEventListener("click", function () { populateForm(d); });
        actions.appendChild(editBtn);

        var delBtn = el("button", "btn btn-sm btn-danger", t("domains.delete_domain"));
        delBtn.type = "button";
        delBtn.addEventListener("click", function () {
          if (!window.confirm(t("domains.confirm_delete"))) return;
          MMS.apiFetch("/api/domains/" + d.id, { method: "DELETE" })
            .then(function () {
              MMS.showToast(t("domains.deleted_success"), "success");
              loadDomains();
            })
            .catch(function (err) { MMS.showToast(err.message, "error"); });
        });
        actions.appendChild(delBtn);

        card.appendChild(actions);
        list.appendChild(card);
      })(domains[i]);
    }
  }

  function loadDomains() {
    return MMS.apiFetch("/api/domains")
      .then(function (res) {
        domainsCache = Array.isArray(res.domains) ? res.domains : [];
        renderDomains(domainsCache);
        MMS.refreshGlobalDomainSelect(domainsCache, res.active_domain_id);
      })
      .catch(function (err) {
        MMS.showToast(err.message, "error");
      });
  }

  function wireForm() {
    var form = document.getElementById("domain-form");
    var newBtn = document.getElementById("domain-new-btn");
    var resetBtn = document.getElementById("domain-form-reset-btn");

    var srcProv = document.getElementById("dom-src-provider");
    var dstProv = document.getElementById("dom-dst-provider");
    var srcTLS = document.getElementById("dom-src-tls");
    var dstTLS = document.getElementById("dom-dst-tls");

    if (srcProv) srcProv.addEventListener("change", function () { applyProviderPreset("src"); });
    if (dstProv) dstProv.addEventListener("change", function () { applyProviderPreset("dst"); });
    if (srcTLS) srcTLS.addEventListener("change", function () { toggleTLSWarning("src"); });
    if (dstTLS) dstTLS.addEventListener("change", function () { toggleTLSWarning("dst"); });

    if (newBtn) {
      newBtn.addEventListener("click", function () {
        resetForm();
        var card = document.getElementById("domain-form-card");
        if (card && typeof card.scrollIntoView === "function") {
          card.scrollIntoView({ behavior: "smooth", block: "start" });
        }
      });
    }

    if (resetBtn) {
      resetBtn.addEventListener("click", resetForm);
    }

    if (form) {
      form.addEventListener("submit", function (evt) {
        evt.preventDefault();
        var idVal = (document.getElementById("dom-id").value || "").trim();
        var payload = {
          name: (document.getElementById("dom-name").value || "").trim(),
          display_name: (document.getElementById("dom-display-name").value || "").trim(),
          source_provider: document.getElementById("dom-src-provider").value,
          source_server: (document.getElementById("dom-src-server").value || "").trim(),
          source_port: parseInt(document.getElementById("dom-src-port").value || "993", 10),
          source_tls_mode: document.getElementById("dom-src-tls").value,
          source_skip_tls_verify: Boolean(document.getElementById("dom-src-skip-tls").checked),
          source_domain_suffix: (document.getElementById("dom-src-suffix").value || "").trim(),
          dest_provider: document.getElementById("dom-dst-provider").value,
          dest_server: (document.getElementById("dom-dst-server").value || "").trim(),
          dest_port: parseInt(document.getElementById("dom-dst-port").value || "993", 10),
          dest_tls_mode: document.getElementById("dom-dst-tls").value,
          dest_skip_tls_verify: Boolean(document.getElementById("dom-dst-skip-tls").checked),
          dest_domain_suffix: (document.getElementById("dom-dst-suffix").value || "").trim(),
          dest_dav_url: ((document.getElementById("dom-dst-dav-url") || {}).value || "").trim()
        };

        var saveBtn = document.getElementById("domain-save-btn");
        if (saveBtn) saveBtn.disabled = true;

        var url = idVal ? "/api/domains/" + encodeURIComponent(idVal) : "/api/domains";
        var method = idVal ? "PUT" : "POST";

        MMS.apiFetch(url, { method: method, json: payload })
          .then(function () {
            MMS.showToast(t("domains.saved_success"), "success");
            resetForm();
            loadDomains();
          })
          .catch(function (err) {
            MMS.showToast(err.message, "error");
          })
          .finally(function () {
            if (saveBtn) saveBtn.disabled = false;
          });
      });
    }
  }

  document.addEventListener("mms:domain-changed", function () {
    loadDomains();
  });

  document.addEventListener("DOMContentLoaded", function () {
    wireForm();
    MMS.ready().then(loadDomains);
  });
})();
