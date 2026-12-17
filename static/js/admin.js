(function () {
  "use strict";

  var MMS = window.MMS;
  if (!MMS) return;

  var t = MMS.t;
  var el = MMS.el;
  var clearEl = MMS.clearEl;

  function renderSystemInfo(sys) {
    var tbody = document.getElementById("system-info-tbody");
    if (!tbody || !sys) return;
    clearEl(tbody);

    var addRow = function (label, valueNode) {
      var tr = document.createElement("tr");
      tr.appendChild(el("th", "", label));
      var td = document.createElement("td");
      if (typeof valueNode === "string") {
        td.textContent = valueNode;
      } else {
        td.appendChild(valueNode);
      }
      tr.appendChild(td);
      tbody.appendChild(tr);
    };

    addRow(t("admin.version"), (sys.version || "-") + " (" + (sys.go_version || "") + " " + (sys.os || "") + "/" + (sys.arch || "") + ")");
    addRow(t("admin.uptime"), sys.uptime || "-");
    addRow(t("index.kpi_in_progress"), String(sys.active_workers || 0));
    addRow(t("admin.goroutines"), String(sys.goroutines || 0));
    addRow(t("admin.memory_usage"), (sys.memory_alloc || 0) + " MB / " + (sys.memory_sys || 0) + " MB");
    addRow(t("admin.cpu_cores"), String(sys.num_cpu || 0));

    var imapBadge = el(
      "span",
      sys.imapsync_available ? "badge badge-success" : "badge badge-danger",
      sys.imapsync_available
        ? t("admin.imapsync_ok") + (sys.imapsync_version ? " (" + sys.imapsync_version + ")" : "")
        : t("admin.imapsync_missing")
    );
    addRow(t("admin.imapsync_status"), imapBadge);

    var encBadge = el(
      "span",
      sys.encryption_configured ? "badge badge-success" : "badge badge-warning",
      sys.encryption_configured ? t("admin.encryption_ok") : t("admin.encryption_missing")
    );
    addRow(t("admin.encryption_status"), encBadge);

    var credsBadge = el(
      "span",
      sys.default_admin_active ? "badge badge-warning" : "badge badge-success",
      sys.default_admin_active ? t("admin.admin_creds_default_warn") : t("admin.admin_creds_ok")
    );
    addRow(t("admin.admin_creds_status"), credsBadge);
  }

  function loadSystemInfo() {
    return MMS.apiFetch("/api/system")
      .then(renderSystemInfo)
      .catch(function (err) { MMS.showToast(err.message, "error"); });
  }

  function renderSessions(sessions) {
    var tbody = document.getElementById("sessions-tbody");
    if (!tbody) return;
    clearEl(tbody);

    if (!Array.isArray(sessions) || sessions.length === 0) {
      var emptyTr = document.createElement("tr");
      var td = el("td", "text-muted", t("admin.no_sessions"));
      td.colSpan = 7;
      emptyTr.appendChild(td);
      tbody.appendChild(emptyTr);
      return;
    }

    for (var i = 0; i < sessions.length; i++) {
      (function (s) {
        var tr = document.createElement("tr");
        tr.appendChild(el("td", "fw-bold", s.user));
        tr.appendChild(el("td", "mono", s.ip_address || "-"));
        tr.appendChild(el("td", "text-sm", s.user_agent || "-"));
        tr.appendChild(el("td", "tabular text-sm", MMS.formatUnixTime(s.created_at)));
        tr.appendChild(el("td", "tabular text-sm", MMS.formatUnixTime(s.last_activity)));

        var tdStatus = document.createElement("td");
        if (s.is_current) {
          tdStatus.appendChild(el("span", "badge badge-info", t("admin.session_current")));
        } else {
          tdStatus.appendChild(el("span", "badge badge-success", t("common.yes")));
        }
        tr.appendChild(tdStatus);

        var tdAct = document.createElement("td");
        if (!s.is_current) {
          var btn = el("button", "btn btn-sm btn-danger", t("admin.terminate_session"));
          btn.type = "button";
          btn.addEventListener("click", function () {
            MMS.apiFetch("/api/sessions/" + s.id + "/terminate", { method: "POST" })
              .then(function () {
                MMS.showToast(t("admin.session_terminated"), "success");
                loadSessions();
              })
              .catch(function (err) { MMS.showToast(err.message, "error"); });
          });
          tdAct.appendChild(btn);
        } else {
          tdAct.textContent = "-";
        }
        tr.appendChild(tdAct);
        tbody.appendChild(tr);
      })(sessions[i]);
    }
  }

  function loadSessions() {
    return MMS.apiFetch("/api/sessions")
      .then(function (res) { renderSessions(res.sessions); })
      .catch(function (err) { MMS.showToast(err.message, "error"); });
  }

  function renderAudit(entries) {
    var tbody = document.getElementById("audit-tbody");
    if (!tbody) return;
    clearEl(tbody);

    if (!Array.isArray(entries) || entries.length === 0) {
      var emptyTr = document.createElement("tr");
      var td = el("td", "text-muted", t("admin.no_audit"));
      td.colSpan = 5;
      emptyTr.appendChild(td);
      tbody.appendChild(emptyTr);
      return;
    }

    for (var i = 0; i < entries.length; i++) {
      var e = entries[i];
      var tr = document.createElement("tr");
      tr.appendChild(el("td", "tabular text-sm", MMS.formatUnixTime(e.created_at)));
      tr.appendChild(el("td", "fw-bold", e.user || "-"));
      tr.appendChild(el("td", "mono text-sm", e.action || "-"));
      tr.appendChild(el("td", "text-sm", e.details || "-"));
      tr.appendChild(el("td", "mono text-sm", e.ip_address || "-"));
      tbody.appendChild(tr);
    }
  }

  function loadAudit() {
    return MMS.apiFetch("/api/audit?limit=100")
      .then(function (res) { renderAudit(res.entries); })
      .catch(function (err) { MMS.showToast(err.message, "error"); });
  }

  function wirePasswordForm() {
    var form = document.getElementById("change-password-form");
    var feedback = document.getElementById("password-feedback");
    if (!form) return;

    function showFeedback(msg, isError) {
      if (!feedback) return;
      feedback.className = "alert " + (isError ? "alert-danger" : "alert-success");
      feedback.textContent = msg;
      feedback.classList.remove("hidden");
    }

    form.addEventListener("submit", function (evt) {
      evt.preventDefault();
      var currentPassword = document.getElementById("admin-current-password").value || "";
      var newPassword = document.getElementById("admin-new-password").value || "";
      var confirmPassword = document.getElementById("admin-confirm-password").value || "";

      if (newPassword !== confirmPassword) {
        showFeedback(t("admin.password_mismatch"), true);
        return;
      }
      if (newPassword.length < 8) {
        showFeedback(t("admin.password_too_short"), true);
        return;
      }

      var btn = document.getElementById("change-password-btn");
      if (btn) btn.disabled = true;

      MMS.apiFetch("/auth/password", {
        method: "POST",
        json: {
          current_password: currentPassword,
          new_password: newPassword,
          confirm_password: confirmPassword
        }
      })
        .then(function (res) {
          if (res && res.csrf_token) {
            MMS.setCSRF(res.csrf_token);
          }
          form.reset();
          var msg = (res && res.message) || t("admin.password_changed");
          showFeedback(msg, false);
          MMS.showToast(msg, "success");
          var defaultBanner = document.getElementById("default-admin-banner");
          if (defaultBanner) defaultBanner.classList.add("hidden");
          loadSystemInfo();
          loadSessions();
          loadAudit();
        })
        .catch(function (err) {
          showFeedback(err.message, true);
        })
        .finally(function () {
          if (btn) btn.disabled = false;
        });
    });
  }

  function wireButtons() {
    var refSys = document.getElementById("refresh-system-btn");
    var refSess = document.getElementById("refresh-sessions-btn");
    var refAudit = document.getElementById("refresh-audit-btn");
    var termAll = document.getElementById("terminate-all-sessions-btn");

    if (refSys) refSys.addEventListener("click", loadSystemInfo);
    if (refSess) refSess.addEventListener("click", loadSessions);
    if (refAudit) refAudit.addEventListener("click", loadAudit);
    if (termAll) {
      termAll.addEventListener("click", function () {
        if (!window.confirm(t("admin.confirm_terminate_all"))) return;
        MMS.apiFetch("/api/sessions/terminate-all", {
          method: "POST",
          json: { include_current: false }
        })
          .then(function () {
            MMS.showToast(t("admin.session_terminated"), "success");
            loadSessions();
            loadAudit();
          })
          .catch(function (err) { MMS.showToast(err.message, "error"); });
      });
    }
  }

  document.addEventListener("DOMContentLoaded", function () {
    wirePasswordForm();
    wireButtons();
    MMS.ready().then(function () {
      loadSystemInfo();
      loadSessions();
      loadAudit();
    });
  });
})();
