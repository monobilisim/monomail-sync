(function () {
  "use strict";

  var MMS = window.MMS;
  if (!MMS) return;

  var t = MMS.t;
  var el = MMS.el;
  var clearEl = MMS.clearEl;

  var state = {
    activeDomainId: null,
    activeDomain: null,
    scope: "active",
    statusFilter: "",
    searchQuery: "",
    page: 1,
    pageSize: 15,
    totalPages: 1,
    tasks: [],
    selectedTaskIDs: new Set(),
    expandedTaskIDs: new Set(),
    previewRows: [],
    previewParsedMap: {},
    currentBulkJobID: null,
    currentBulkJob: null,
    lastSinglePayload: null,
    lastSingleTaskID: null,
    sseDisconnectedOnce: false,
    modalTaskID: null
  };

  function readBannerDomain() {
    var banner = document.getElementById("active-domain-banner");
    if (!banner) return;
    var rawID = banner.dataset.activeDomainId;
    state.activeDomainId = rawID ? parseInt(rawID, 10) : null;
    state.activeDomain = {
      id: state.activeDomainId,
      name: banner.dataset.activeDomainName || "",
      source_server: banner.dataset.sourceServer || "",
      source_port: parseInt(banner.dataset.sourcePort || "993", 10),
      source_tls_mode: banner.dataset.sourceTls || "tls",
      source_skip_tls_verify: banner.dataset.sourceSkipTls === "true",
      source_domain_suffix: banner.dataset.sourceSuffix || "",
      dest_server: banner.dataset.destServer || "",
      dest_port: parseInt(banner.dataset.destPort || "993", 10),
      dest_tls_mode: banner.dataset.destTls || "tls",
      dest_skip_tls_verify: banner.dataset.destSkipTls === "true",
      dest_domain_suffix: banner.dataset.destSuffix || ""
    };
    updateSuffixBadges();
  }

  function updateSuffixBadges() {
    var srcSuffixEl = document.getElementById("single-src-suffix");
    var dstSuffixEl = document.getElementById("single-dst-suffix");
    var dom = state.activeDomain;
    if (srcSuffixEl) {
      var ss = dom ? dom.source_domain_suffix : "";
      srcSuffixEl.textContent = ss;
      srcSuffixEl.classList.toggle("hidden", !ss);
    }
    if (dstSuffixEl) {
      var ds = dom ? dom.dest_domain_suffix : "";
      dstSuffixEl.textContent = ds;
      dstSuffixEl.classList.toggle("hidden", !ds);
    }
  }

  function wireTabs() {
    var tabSingle = document.getElementById("tab-btn-single");
    var tabBulk = document.getElementById("tab-btn-bulk");
    var panelSingle = document.getElementById("panel-single");
    var panelBulk = document.getElementById("panel-bulk");
    if (!tabSingle || !tabBulk || !panelSingle || !panelBulk) return;

    function selectTab(name) {
      var isSingle = name === "single";
      tabSingle.classList.toggle("is-active", isSingle);
      tabSingle.setAttribute("aria-selected", String(isSingle));
      tabBulk.classList.toggle("is-active", !isSingle);
      tabBulk.setAttribute("aria-selected", String(!isSingle));
      panelSingle.classList.toggle("hidden", !isSingle);
      panelBulk.classList.toggle("hidden", isSingle);
      if (!isSingle) {
        loadBulkJobs();
      }
    }

    tabSingle.addEventListener("click", function () { selectTab("single"); });
    tabBulk.addEventListener("click", function () { selectTab("bulk"); });
  }

  function wireTLSWarnings(prefix) {
    var srcSel = document.getElementById(prefix + "-src-tls");
    var srcWarn = document.getElementById(prefix + "-src-tls-warn");
    var dstSel = document.getElementById(prefix + "-dst-tls");
    var dstWarn = document.getElementById(prefix + "-dst-tls-warn");
    if (srcSel && srcWarn) {
      srcSel.addEventListener("change", function () {
        srcWarn.classList.toggle("hidden", srcSel.value !== "none");
      });
    }
    if (dstSel && dstWarn) {
      dstSel.addEventListener("change", function () {
        dstWarn.classList.toggle("hidden", dstSel.value !== "none");
      });
    }
  }

  function effectiveSourceTLSMode(prefix) {
    var details = document.getElementById(prefix + "-override-details");
    var sel = document.getElementById(prefix + "-src-tls");
    if (details && details.open && sel && sel.value) {
      return sel.value;
    }
    return (state.activeDomain && state.activeDomain.source_tls_mode) || "tls";
  }

  function updateSyncScopeVisibility(prefix) {
    var box = document.getElementById(prefix + "-sync-scope");
    if (!box) return;
    var isEWS = effectiveSourceTLSMode(prefix) === "ews";
    var wasHidden = box.classList.contains("hidden");
    box.classList.toggle("hidden", !isEWS);
    if (isEWS && wasHidden) {
      var mailCb = document.getElementById(prefix + "-scope-mail");
      var calCb = document.getElementById(prefix + "-scope-calendar");
      var contactsCb = document.getElementById(prefix + "-scope-contacts");
      if (mailCb) mailCb.checked = true;
      if (calCb) calCb.checked = true;
      if (contactsCb) contactsCb.checked = true;
    }
  }

  function readSyncScopePayload(prefix) {
    if (effectiveSourceTLSMode(prefix) !== "ews") {
      return {
        sync_mail: true,
        sync_calendar: false,
        sync_contacts: false
      };
    }
    var mailCb = document.getElementById(prefix + "-scope-mail");
    var calCb = document.getElementById(prefix + "-scope-calendar");
    var contactsCb = document.getElementById(prefix + "-scope-contacts");
    return {
      sync_mail: Boolean(mailCb && mailCb.checked),
      sync_calendar: Boolean(calCb && calCb.checked),
      sync_contacts: Boolean(contactsCb && contactsCb.checked)
    };
  }

  function wireScopeControls(prefix) {
    var details = document.getElementById(prefix + "-override-details");
    var sel = document.getElementById(prefix + "-src-tls");
    if (details) {
      details.addEventListener("toggle", function () {
        updateSyncScopeVisibility(prefix);
      });
    }
    if (sel) {
      sel.addEventListener("change", function () {
        updateSyncScopeVisibility(prefix);
      });
    }
    updateSyncScopeVisibility(prefix);
  }

  function readOverridePayload(prefix) {
    var details = document.getElementById(prefix + "-override-details");
    var payload = {};
    if (!details || !details.open) {
      return payload;
    }
    var srcSrv = (document.getElementById(prefix + "-src-server") || {}).value || "";
    var srcPort = parseInt(((document.getElementById(prefix + "-src-port") || {}).value || "0"), 10);
    var srcTLS = (document.getElementById(prefix + "-src-tls") || {}).value || "";
    var srcSkip = document.getElementById(prefix + "-src-skip-tls");

    var dstSrv = (document.getElementById(prefix + "-dst-server") || {}).value || "";
    var dstPort = parseInt(((document.getElementById(prefix + "-dst-port") || {}).value || "0"), 10);
    var dstTLS = (document.getElementById(prefix + "-dst-tls") || {}).value || "";
    var dstSkip = document.getElementById(prefix + "-dst-skip-tls");

    if (srcSrv.trim()) payload.source_server = srcSrv.trim();
    if (srcPort > 0) payload.source_port = srcPort;
    if (srcTLS) payload.source_tls_mode = srcTLS;
    if (srcSkip && (srcSkip.checked || srcSrv.trim() || srcTLS)) {
      payload.source_skip_tls_verify = Boolean(srcSkip.checked);
    }

    if (dstSrv.trim()) payload.destination_server = dstSrv.trim();
    if (dstPort > 0) payload.dest_port = dstPort;
    if (dstTLS) payload.dest_tls_mode = dstTLS;
    if (dstSkip && (dstSkip.checked || dstSrv.trim() || dstTLS)) {
      payload.dest_skip_tls_verify = Boolean(dstSkip.checked);
    }
    return payload;
  }

  function buildSinglePayload() {
    var base = {
      domain_id: state.activeDomainId || null,
      source_account: (document.getElementById("single-src-account").value || "").trim(),
      source_password: document.getElementById("single-src-password").value || "",
      destination_account: (document.getElementById("single-dst-account").value || "").trim(),
      destination_password: document.getElementById("single-dst-password").value || ""
    };
    return Object.assign(base, readOverridePayload("single"), readSyncScopePayload("single"));
  }

  function setValStep(id, status, msg) {
    var box = document.getElementById(id);
    var msgEl = document.getElementById(id + "-msg");
    if (!box || !msgEl) return;
    box.classList.remove("is-ok", "is-fail");
    if (status === "ok") box.classList.add("is-ok");
    if (status === "fail") box.classList.add("is-fail");
    msgEl.textContent = msg;
  }

  function renderFolderComparison(data) {
    var wrap = document.getElementById("folder-comparison-wrap");
    var tbody = document.getElementById("folder-comparison-tbody");
    if (!wrap || !tbody) return;
    clearEl(tbody);

    var folders = (data && Array.isArray(data.folders)) ? data.folders : [];
    if (folders.length === 0) {
      var emptyRow = document.createElement("tr");
      var td = el("td", "text-muted", t("index.no_folders"));
      td.colSpan = 6;
      emptyRow.appendChild(td);
      tbody.appendChild(emptyRow);
      wrap.classList.remove("hidden");
      return;
    }

    for (var i = 0; i < folders.length; i++) {
      var f = folders[i];
      var row = document.createElement("tr");
      row.appendChild(el("td", "mono", f.folder));
      row.appendChild(el("td", "tabular", String(f.source_messages || 0)));
      row.appendChild(el("td", "tabular", (f.source_size_mb || 0) + " MB"));
      row.appendChild(el("td", "tabular", String(f.dest_messages || 0)));
      row.appendChild(el("td", "tabular", (f.dest_size_mb || 0) + " MB"));
      row.appendChild(el("td", "tabular", String(f.diff_messages || 0)));
      tbody.appendChild(row);
    }

    if (data.source || data.destination) {
      var totTr = document.createElement("tr");
      totTr.className = "fw-bold";
      var srcTotalMsgs = data.source ? data.source.total_messages : 0;
      var srcTotalMB = data.source ? data.source.total_size_mb : 0;
      var dstTotalMsgs = data.destination ? data.destination.total_messages : 0;
      var dstTotalMB = data.destination ? data.destination.total_size_mb : 0;
      totTr.appendChild(el("td", "", t("index.total")));
      totTr.appendChild(el("td", "tabular", String(srcTotalMsgs)));
      totTr.appendChild(el("td", "tabular", srcTotalMB + " MB"));
      totTr.appendChild(el("td", "tabular", String(dstTotalMsgs)));
      totTr.appendChild(el("td", "tabular", dstTotalMB + " MB"));
      totTr.appendChild(el("td", "tabular", String(srcTotalMsgs - dstTotalMsgs)));
      tbody.appendChild(totTr);
    }

    wrap.classList.remove("hidden");
  }

  function runSingleStats(payload) {
    setValStep("val-step-stats", "pending", t("index.stats_loading"));
    return MMS.apiFetch("/api/validate/stats", {
      method: "POST",
      json: payload
    })
      .then(function (res) {
        if (res.source_error || res.dest_error) {
          var errMsg = [res.source_error, res.dest_error].filter(Boolean).join(" | ");
          setValStep("val-step-stats", "fail", errMsg || t("index.stats_error"));
        } else {
          setValStep("val-step-stats", "ok", t("index.stats_success"));
        }
        renderFolderComparison(res);
      })
      .catch(function (err) {
        setValStep("val-step-stats", "fail", err.message || t("index.stats_error"));
      });
  }

  function wireSingleSync() {
    var validateBtn = document.getElementById("single-validate-btn");
    var form = document.getElementById("single-sync-form");
    var resetBtn = document.getElementById("single-reset-btn");

    if (validateBtn) {
      validateBtn.addEventListener("click", function () {
        var payload = buildSinglePayload();
        var area = document.getElementById("single-validation-area");
        var compWrap = document.getElementById("folder-comparison-wrap");
        if (area) area.classList.remove("hidden");
        if (compWrap) compWrap.classList.add("hidden");

        if (!payload.source_account || !payload.source_password || !payload.destination_account || !payload.destination_password) {
          setValStep("val-step-source", "fail", t("index.missing_field"));
          setValStep("val-step-dest", "fail", t("index.missing_field"));
          setValStep("val-step-stats", "fail", t("index.missing_field"));
          return;
        }

        validateBtn.disabled = true;
        setValStep("val-step-source", "pending", t("index.source_connecting"));
        setValStep("val-step-dest", "pending", t("index.dest_waiting"));
        setValStep("val-step-stats", "pending", "-");

        var srcReq = Object.assign({}, payload, { side: "source" });
        MMS.apiFetch("/api/validate/step", { method: "POST", json: srcReq })
          .then(function (srcRes) {
            if (!srcRes.valid) {
              setValStep("val-step-source", "fail", srcRes.error || t("index.connection_failed"));
              setValStep("val-step-dest", "fail", t("index.dest_skipped"));
              setValStep("val-step-stats", "fail", t("index.dest_skipped"));
              return null;
            }
            var srcMsg = t("index.source_success") + " (" + srcRes.account + ")";
            var ewsCounts = [];
            if (typeof srcRes.calendar_count === "number") {
              ewsCounts.push(srcRes.calendar_count + " " + t("index.events_unit"));
            }
            if (typeof srcRes.contacts_count === "number") {
              ewsCounts.push(srcRes.contacts_count + " " + t("index.contacts_unit"));
            }
            if (ewsCounts.length > 0) {
              srcMsg += " · " + ewsCounts.join(" · ");
            }
            setValStep("val-step-source", "ok", srcMsg);
            setValStep("val-step-dest", "pending", t("index.dest_connecting"));
            var dstReq = Object.assign({}, payload, { side: "destination" });
            return MMS.apiFetch("/api/validate/step", { method: "POST", json: dstReq });
          })
          .then(function (dstRes) {
            if (!dstRes) return null;
            if (!dstRes.valid) {
              setValStep("val-step-dest", "fail", dstRes.error || dstRes.dav_error || t("index.connection_failed"));
              setValStep("val-step-stats", "fail", t("index.dest_skipped"));
              return null;
            }
            setValStep("val-step-dest", "ok", t("index.dest_success") + " (" + dstRes.account + ")");
            if (payload.sync_mail === false) {
              setValStep("val-step-stats", "ok", t("index.dest_skipped"));
              return null;
            }
            return runSingleStats(payload);
          })
          .catch(function (err) {
            setValStep("val-step-source", "fail", err.message);
          })
          .finally(function () {
            validateBtn.disabled = false;
          });
      });
    }

    if (form) {
      form.addEventListener("submit", function (evt) {
        evt.preventDefault();
        var payload = buildSinglePayload();
        var syncBtn = document.getElementById("single-sync-btn");
        if (syncBtn) syncBtn.disabled = true;

        MMS.apiFetch("/api/tasks", { method: "POST", json: payload })
          .then(function (res) {
            state.lastSinglePayload = payload;
            state.lastSingleTaskID = res && res.task ? res.task.id : null;
            MMS.showToast(t("index.sync_added"), "success");
            loadTasks();
          })
          .catch(function (err) {
            MMS.showToast(err.message, "error");
          })
          .finally(function () {
            if (syncBtn) syncBtn.disabled = false;
          });
      });
    }

    if (resetBtn) {
      resetBtn.addEventListener("click", function () {
        if (form) form.reset();
        state.lastSinglePayload = null;
        state.lastSingleTaskID = null;
        var details = document.getElementById("single-override-details");
        if (details) details.open = false;
        updateSyncScopeVisibility("single");
        var area = document.getElementById("single-validation-area");
        var compWrap = document.getElementById("folder-comparison-wrap");
        if (area) area.classList.add("hidden");
        if (compWrap) compWrap.classList.add("hidden");
      });
    }
  }

  // CSV / delimiter parser aligned with backend splitBulkLine
  function parseCSVLine(line, sep) {
    var fields = [];
    var cur = "";
    var inQuotes = false;
    for (var i = 0; i < line.length; i++) {
      var ch = line[i];
      if (ch === '"') {
        if (inQuotes && line[i + 1] === '"') {
          cur += '"';
          i++;
        } else {
          inQuotes = !inQuotes;
        }
      } else if (ch === sep && !inQuotes) {
        fields.push(cur.trim());
        cur = "";
      } else {
        cur += ch;
      }
    }
    fields.push(cur.trim());
    return fields;
  }

  function splitBulkLineJS(line) {
    if (line.indexOf(",") !== -1) return parseCSVLine(line, ",");
    if (line.indexOf(";") !== -1) return parseCSVLine(line, ";");
    if (line.indexOf(":") !== -1) return line.split(":");
    return [line];
  }

  function parseBulkTextForCredentials(rawText) {
    var lines = (rawText || "").replace(/\r\n/g, "\n").replace(/\r/g, "\n").split("\n");
    var map = {};
    var idx = 0;
    for (var i = 0; i < lines.length; i++) {
      var trimmed = lines[i].trim();
      if (!trimmed) continue;
      var fields = splitBulkLineJS(trimmed);
      if (idx === 0 && fields.length >= 4) {
        var f0 = (fields[0] || "").trim().toLowerCase();
        var f1 = (fields[1] || "").trim().toLowerCase();
        if ((f0 === "source_user" || f0 === "source_account" || f0 === "source") &&
            (f1 === "source_pass" || f1 === "source_password" || f1 === "password")) {
          continue;
        }
      }
      idx++;
      if (fields.length >= 4) {
        map[idx] = {
          index: idx,
          source_account: (fields[0] || "").trim(),
          source_password: fields[1] || "",
          destination_account: (fields[2] || "").trim(),
          destination_password: fields[3] || ""
        };
      }
    }
    return map;
  }

  function getSelectedBulkRows() {
    var checks = document.querySelectorAll(".bulk-preview-row-cb");
    var rows = [];
    for (var i = 0; i < checks.length; i++) {
      if (!checks[i].checked || checks[i].disabled) continue;
      var idx = parseInt(checks[i].getAttribute("data-row-index"), 10);
      if (state.previewParsedMap[idx]) {
        rows.push(state.previewParsedMap[idx]);
      }
    }
    return rows;
  }

  function updateBulkButtonsState() {
    var selected = getSelectedBulkRows();
    var startBtn = document.getElementById("bulk-start-btn");
    var preBtn = document.getElementById("bulk-prevalidate-btn");
    if (startBtn) startBtn.disabled = selected.length === 0;
    if (preBtn) {
      preBtn.classList.toggle("hidden", state.previewRows.length === 0);
      preBtn.disabled = selected.length === 0;
    }
  }

  function renderBulkPreview(res) {
    var area = document.getElementById("bulk-preview-area");
    var summary = document.getElementById("bulk-preview-summary");
    var tbody = document.getElementById("bulk-preview-tbody");
    var selectAll = document.getElementById("bulk-preview-select-all");
    if (!area || !tbody) return;

    clearEl(tbody);
    state.previewRows = (res && Array.isArray(res.rows)) ? res.rows : [];

    if (summary) {
      summary.textContent =
        t("index.preview_valid_count") + ": " + (res.valid_count || 0) +
        " | " +
        t("index.preview_invalid_count") + ": " + (res.invalid_count || 0);
    }

    for (var i = 0; i < state.previewRows.length; i++) {
      var r = state.previewRows[i];
      var row = document.createElement("tr");
      row.setAttribute("data-preview-idx", String(r.index));

      var tdCb = document.createElement("td");
      var cb = document.createElement("input");
      cb.type = "checkbox";
      cb.className = "bulk-preview-row-cb";
      cb.setAttribute("data-row-index", String(r.index));
      cb.checked = Boolean(r.valid);
      cb.disabled = !r.valid;
      cb.addEventListener("change", updateBulkButtonsState);
      tdCb.appendChild(cb);
      row.appendChild(tdCb);

      row.appendChild(el("td", "tabular", String(r.index)));
      row.appendChild(el("td", "mono", r.source_account || "-"));
      row.appendChild(el("td", "mono", r.destination_account || "-"));

      var tdStatus = document.createElement("td");
      tdStatus.className = "preview-status-cell";
      tdStatus.appendChild(el("span", r.valid ? "badge badge-success" : "badge badge-danger", r.valid ? t("index.row_valid") : t("index.row_invalid")));
      row.appendChild(tdStatus);

      var notes = [];
      if (r.error) notes.push(r.error);
      if (Array.isArray(r.warnings)) {
        for (var w = 0; w < r.warnings.length; w++) notes.push(r.warnings[w]);
      }
      var tdNotes = el("td", "preview-notes-cell text-sm", notes.join("; "));
      row.appendChild(tdNotes);

      tbody.appendChild(row);
    }

    if (selectAll) {
      selectAll.checked = (res.valid_count || 0) > 0;
    }
    area.classList.remove("hidden");
    updateBulkButtonsState();
  }

  function jobStatusLabel(status) {
    var key = "index.job_status_" + (status || "queued");
    return t(key);
  }

  function jobStatusBadgeClass(status) {
    switch (status) {
      case "completed": return "badge badge-success";
      case "running": return "badge badge-info";
      case "partial_failed": return "badge badge-warning";
      case "failed": return "badge badge-danger";
      case "cancelled": return "badge";
      default: return "badge";
    }
  }

  function taskStatusLabel(status) {
    switch (status) {
      case "In Progress": return t("index.status_in_progress");
      case "Pending": return t("index.status_pending");
      case "Done": return t("index.status_done");
      case "Error": return t("index.status_error");
      case "Cancelled": return t("index.status_cancelled");
      default: return status || "-";
    }
  }

  function taskStatusBadgeClass(status) {
    switch (status) {
      case "Done": return "badge badge-success";
      case "In Progress": return "badge badge-info";
      case "Error": return "badge badge-danger";
      default: return "badge";
    }
  }

  function tr(key, fallback) {
    var val = t(key);
    return (val && val !== key) ? val : (fallback || key);
  }

  function stepLabel(phase) {
    if (!phase) return "-";
    return t("steps." + phase);
  }

  function renderBulkLiveJob(job) {
    var card = document.getElementById("bulk-live-card");
    var empty = document.getElementById("bulk-live-empty");
    if (!card || !empty) return;
    if (!job) {
      card.classList.add("hidden");
      empty.classList.remove("hidden");
      return;
    }

    state.currentBulkJobID = job.id;
    state.currentBulkJob = job;
    empty.classList.add("hidden");
    card.classList.remove("hidden");

    var title = document.getElementById("bulk-live-title");
    var statusBadge = document.getElementById("bulk-live-status");
    var counts = document.getElementById("bulk-live-counts");
    var prog = document.getElementById("bulk-live-progress");
    var tbody = document.getElementById("bulk-live-tbody");

    if (title) title.textContent = (job.name || "#" + job.id) + (job.domain_name ? " (" + job.domain_name + ")" : "");
    if (statusBadge) {
      statusBadge.className = jobStatusBadgeClass(job.status);
      statusBadge.textContent = jobStatusLabel(job.status);
    }
    var finished = (job.completed_items || 0) + (job.failed_items || 0) + (job.cancelled_items || 0);
    var total = job.total_items || 0;
    var pct = total > 0 ? Math.round((finished / total) * 100) : 0;
    if (counts) {
      counts.textContent = t("index.overall_progress") + ": " + finished + " / " + total +
        " (" + t("index.kpi_completed") + ": " + (job.completed_items || 0) +
        ", " + t("index.kpi_failed") + ": " + (job.failed_items || 0) + ")";
    }
    if (prog) {
      prog.value = pct;
      prog.classList.remove("is-done", "is-warning", "is-error");
      if (job.status === "completed") prog.classList.add("is-done");
      else if (job.status === "partial_failed") prog.classList.add("is-warning");
      else if (job.status === "failed") prog.classList.add("is-error");
    }

    if (tbody) {
      clearEl(tbody);
      var tasks = Array.isArray(job.tasks) ? job.tasks : [];
      for (var i = 0; i < tasks.length; i++) {
        var tk = tasks[i];
        var row = document.createElement("tr");
        row.appendChild(el("td", "tabular", "#" + tk.id));
        row.appendChild(el("td", "mono", tk.source_account));
        row.appendChild(el("td", "mono", tk.destination_account));

        var tdSt = document.createElement("td");
        tdSt.appendChild(el("span", taskStatusBadgeClass(tk.status), taskStatusLabel(tk.status)));
        row.appendChild(tdSt);

        var tdPr = document.createElement("td");
        var p = document.createElement("progress");
        p.className = "progress-bar";
        p.max = 100;
        p.value = tk.status === "Done" ? 100 : (tk.progress_percent || 0);
        if (tk.status === "Done") p.classList.add("is-done");
        if (tk.status === "Error") p.classList.add("is-error");
        tdPr.appendChild(p);
        tdPr.appendChild(el("div", "text-sm tabular", (tk.status === "Done" ? 100 : (tk.progress_percent || 0)) + "% - " + stepLabel(tk.phase)));
        row.appendChild(tdPr);

        var detailParts = [];
        if (tk.current_folder) detailParts.push("[" + tk.current_folder + "]");
        var tkHint = tk.error_category ? tr("errors.hint_" + tk.error_category, tk.error_hint) : (tk.error_hint || "");
        if (tkHint) detailParts.push(tkHint);
        row.appendChild(el("td", "text-sm", detailParts.join(" ") || "-"));
        tbody.appendChild(row);
      }
    }
  }

  function loadBulkStatus(jobID) {
    if (!jobID) return Promise.resolve();
    return MMS.apiFetch("/api/bulk/status?id=" + encodeURIComponent(jobID))
      .then(function (job) {
        renderBulkLiveJob(job);
      })
      .catch(function () {});
  }

  function loadBulkJobs() {
    var domParam = state.scope === "active" && state.activeDomainId ? String(state.activeDomainId) : "all";
    return MMS.apiFetch("/api/bulk/jobs?domain_id=" + encodeURIComponent(domParam) + "&limit=20")
      .then(function (res) {
        var jobs = (res && Array.isArray(res.jobs)) ? res.jobs : [];
        var sel = document.getElementById("bulk-recent-select");
        if (sel) {
          clearEl(sel);
          for (var i = 0; i < jobs.length; i++) {
            var j = jobs[i];
            var opt = document.createElement("option");
            opt.value = String(j.id);
            opt.textContent = "#" + j.id + " - " + (j.name || jobStatusLabel(j.status)) + " (" + j.completed_items + "/" + j.total_items + ")";
            if (state.currentBulkJobID === j.id || (!state.currentBulkJobID && i === 0)) {
              opt.selected = true;
            }
            sel.appendChild(opt);
          }
        }
        if (jobs.length === 0) {
          renderBulkLiveJob(null);
          return;
        }
        var targetID = state.currentBulkJobID || jobs[0].id;
        return loadBulkStatus(targetID);
      })
      .catch(function () {});
  }

  function wireBulkMigration() {
    var sampleBtn = document.getElementById("bulk-sample-btn");
    var fileInput = document.getElementById("bulk-file-input");
    var textArea = document.getElementById("bulk-accounts-text");
    var previewBtn = document.getElementById("bulk-preview-btn");
    var prevalidateBtn = document.getElementById("bulk-prevalidate-btn");
    var startBtn = document.getElementById("bulk-start-btn");
    var selectAllCb = document.getElementById("bulk-preview-select-all");
    var recentSel = document.getElementById("bulk-recent-select");

    if (sampleBtn && textArea) {
      sampleBtn.addEventListener("click", function () {
        textArea.value = "ali,Sifre123!,ali,YeniSifre123!\nayse,Sifre456!,ayse,YeniSifre456!";
      });
    }

    if (fileInput && textArea) {
      fileInput.addEventListener("change", function () {
        var file = fileInput.files && fileInput.files[0];
        if (!file) return;
        var reader = new FileReader();
        reader.onload = function (e) {
          textArea.value = (e.target && e.target.result) || "";
          if (previewBtn) previewBtn.click();
        };
        reader.readAsText(file);
      });
    }

    if (selectAllCb) {
      selectAllCb.addEventListener("change", function () {
        var checks = document.querySelectorAll(".bulk-preview-row-cb");
        for (var i = 0; i < checks.length; i++) {
          if (!checks[i].disabled) {
            checks[i].checked = selectAllCb.checked;
          }
        }
        updateBulkButtonsState();
      });
    }

    if (previewBtn && textArea) {
      previewBtn.addEventListener("click", function () {
        var raw = textArea.value || "";
        if (!raw.trim()) {
          MMS.showToast(t("index.preview_empty"), "error");
          return;
        }
        state.previewParsedMap = parseBulkTextForCredentials(raw);
        previewBtn.disabled = true;
        MMS.apiFetch("/api/bulk/preview", {
          method: "POST",
          json: {
            domain_id: state.activeDomainId || null,
            accounts: raw
          }
        })
          .then(renderBulkPreview)
          .catch(function (err) {
            MMS.showToast(err.message, "error");
          })
          .finally(function () {
            previewBtn.disabled = false;
          });
      });
    }

    if (prevalidateBtn) {
      prevalidateBtn.addEventListener("click", function () {
        var rows = getSelectedBulkRows();
        if (rows.length === 0) return;
        prevalidateBtn.disabled = true;
        var payload = Object.assign({
          domain_id: state.activeDomainId || null,
          rows: rows
        }, readOverridePayload("bulk"), readSyncScopePayload("bulk"));

        MMS.apiFetch("/api/bulk/validate", { method: "POST", json: payload })
          .then(function (res) {
            var items = (res && Array.isArray(res.results)) ? res.results : [];
            for (var i = 0; i < items.length; i++) {
              var it = items[i];
              var row = document.querySelector('#bulk-preview-tbody tr[data-preview-idx="' + it.index + '"]');
              if (!row) continue;
              var stCell = row.querySelector(".preview-status-cell");
              var ntCell = row.querySelector(".preview-notes-cell");
              if (stCell) {
                clearEl(stCell);
                stCell.appendChild(el("span", it.valid ? "badge badge-success" : "badge badge-danger", it.valid ? t("index.row_valid") : t("index.row_invalid")));
              }
              if (ntCell) {
                var msgs = [];
                msgs.push(t("index.source_label") + ": " + (it.source_valid ? t("common.yes") : (it.source_error || t("common.no"))));
                msgs.push(t("index.dest_label") + ": " + (it.dest_valid ? t("common.yes") : (it.dest_error || t("common.no"))));
                ntCell.textContent = msgs.join(" | ");
              }
            }
            MMS.showToast(t("index.bulk_action_done"), "success");
          })
          .catch(function (err) {
            MMS.showToast(err.message, "error");
          })
          .finally(function () {
            prevalidateBtn.disabled = false;
          });
      });
    }

    if (startBtn) {
      startBtn.addEventListener("click", function () {
        var rows = getSelectedBulkRows();
        if (rows.length === 0) return;
        startBtn.disabled = true;
        var jobName = (document.getElementById("bulk-job-name") || {}).value || "";
        var payload = Object.assign({
          name: jobName.trim(),
          domain_id: state.activeDomainId || null,
          rows: rows
        }, readOverridePayload("bulk"), readSyncScopePayload("bulk"));

        MMS.apiFetch("/api/bulk", { method: "POST", json: payload })
          .then(function (res) {
            MMS.showToast(t("index.sync_added"), "success");
            if (res && res.job) {
              renderBulkLiveJob(res.job);
            } else if (res && res.id) {
              state.currentBulkJobID = res.id;
            }
            loadBulkJobs();
            loadTasks();
          })
          .catch(function (err) {
            MMS.showToast(err.message, "error");
          })
          .finally(function () {
            updateBulkButtonsState();
          });
      });
    }

    if (recentSel) {
      recentSel.addEventListener("change", function () {
        var id = parseInt(recentSel.value, 10);
        if (id > 0) {
          loadBulkStatus(id);
        }
      });
    }
  }

  function renderKPIs(stats) {
    if (!stats) return;
    var set = function (id, val) {
      var n = document.getElementById(id);
      if (n) n.textContent = String(val);
    };
    set("kpi-total", stats.total_tasks || 0);
    set("kpi-in-progress", stats.in_progress_tasks || 0);
    set("kpi-completed", stats.completed_tasks || 0);
    set("kpi-failed", stats.failed_tasks || 0);
    var rate = Number(stats.success_rate || 0);
    if (!Number.isFinite(rate)) rate = 0;
    set("kpi-success-rate", rate.toFixed(1) + "%");
  }

  function renderStepper(container, steps, taskPhase) {
    clearEl(container);
    var list = Array.isArray(steps) ? steps : [];
    for (var i = 0; i < list.length; i++) {
      var st = list[i];
      var cls = "step-item";
      if (st.status === "completed") cls += " is-completed";
      else if (st.status === "running") cls += " is-running";
      else if (st.status === "failed") cls += " is-failed";
      else if (st.status === "skipped") cls += " is-skipped";

      var box = el("div", cls);
      var label;
      if (st.key === "result") {
        if (taskPhase === "completed" || taskPhase === "failed" || taskPhase === "cancelled") {
          label = tr("steps." + taskPhase, st.label);
        } else if (st.status === "completed") {
          label = tr("steps.completed", st.label);
        } else if (st.status === "failed") {
          label = tr("steps.failed", st.label);
        } else {
          label = MMS.lang() === "tr" ? "Sonuç" : "Result";
        }
      } else {
        label = tr("steps." + st.key, st.label || st.key);
      }
      box.appendChild(el("div", "step-name", label));
      if (st.detail) {
        box.appendChild(el("div", "step-detail", st.detail));
      }
      if (st.timestamp > 0) {
        box.appendChild(el("div", "step-detail tabular", MMS.formatUnixTime(st.timestamp)));
      }
      container.appendChild(box);
    }
  }

  function renderErrorCallout(container, task) {
    clearEl(container);
    var hintText = task.error_category
      ? tr("errors.hint_" + task.error_category, task.error_hint)
      : (task.error_hint || "");
    if (!hintText && !task.error_detail) {
      container.classList.add("hidden");
      return;
    }
    container.classList.remove("hidden");
    var catKey = "errors.cat_" + (task.error_category || "unknown");
    var head = el("div", "fw-bold");
    head.appendChild(el("span", "badge badge-danger", t(catKey)));
    container.appendChild(head);

    if (hintText) {
      var hintLine = el("div");
      hintLine.appendChild(el("strong", "", t("index.error_hint_label") + ": "));
      hintLine.appendChild(document.createTextNode(hintText));
      container.appendChild(hintLine);
    }
    if (task.error_detail) {
      var detLine = el("div", "mono text-sm");
      detLine.appendChild(el("strong", "", t("index.error_detail_label") + ": "));
      detLine.appendChild(document.createTextNode(task.error_detail));
      container.appendChild(detLine);
    }
  }

  function updateBulkSelectionBar() {
    var bar = document.getElementById("queue-bulk-bar");
    var countEl = document.getElementById("queue-selected-count");
    var selectAll = document.getElementById("queue-select-all");
    if (countEl) countEl.textContent = String(state.selectedTaskIDs.size);
    if (bar) bar.classList.toggle("hidden", state.selectedTaskIDs.size === 0);

    if (selectAll) {
      var visibleCount = state.tasks.length;
      var checkedVisible = 0;
      for (var i = 0; i < state.tasks.length; i++) {
        if (state.selectedTaskIDs.has(state.tasks[i].id)) checkedVisible++;
      }
      selectAll.checked = visibleCount > 0 && checkedVisible === visibleCount;
    }
  }

  function formatETA(secs) {
    if (!secs || secs <= 0) return "";
    if (secs < 60) return secs + "s";
    var mins = Math.floor(secs / 60);
    var remSecs = secs % 60;
    if (mins < 60) return mins + "m " + remSecs + "s";
    var hrs = Math.floor(mins / 60);
    var remMins = mins % 60;
    return hrs + "h " + remMins + "m";
  }

  function buildProgressText(tk) {
    var pct = tk.status === "Done" ? 100 : (tk.progress_percent || 0);
    var parts = [pct + "%", stepLabel(tk.phase)];
    if (tk.current_folder) {
      var fInfo = "[" + tk.current_folder + "]";
      if (tk.folders_total > 0) {
        fInfo += " " + (tk.folders_done || 0) + "/" + tk.folders_total;
      }
      parts.push(fInfo);
    }
    var hasScopeSummary = Boolean(tk.sync_calendar || tk.sync_contacts || tk.sync_mail === false);
    if (tk.status === "Done" && hasScopeSummary) {
      if (tk.sync_mail) {
        parts.push((tk.messages_copied || 0) + " " + t("index.messages_unit"));
      }
      if (tk.sync_calendar) {
        parts.push((tk.calendar_events_copied || 0) + " " + t("index.events_unit"));
      }
      if (tk.sync_contacts) {
        parts.push((tk.contacts_copied || 0) + " " + t("index.contacts_unit"));
      }
    } else {
      if (tk.msgs_total > 0) {
        parts.push((tk.msgs_done || 0) + "/" + tk.msgs_total);
      } else if (tk.messages_copied > 0) {
        parts.push(tk.messages_copied + " " + t("index.messages_unit"));
      }
      if (tk.calendar_events_copied > 0) {
        parts.push(tk.calendar_events_copied + " " + t("index.events_unit"));
      }
      if (tk.contacts_copied > 0) {
        parts.push(tk.contacts_copied + " " + t("index.contacts_unit"));
      }
    }
    if (tk.bytes_copied) parts.push(tk.bytes_copied);
    if (tk.speed) parts.push(tk.speed);
    if (tk.eta_seconds > 0) parts.push("ETA " + formatETA(tk.eta_seconds));
    return parts.join(" · ");
  }

  function renderQueue() {
    var tbody = document.getElementById("queue-tbody");
    if (!tbody) return;
    clearEl(tbody);

    if (state.tasks.length === 0) {
      var emptyTr = document.createElement("tr");
      var emptyTd = el("td", "text-muted", t("index.empty_queue"));
      emptyTd.colSpan = 8;
      emptyTr.appendChild(emptyTd);
      tbody.appendChild(emptyTr);
      updateBulkSelectionBar();
      return;
    }

    for (var i = 0; i < state.tasks.length; i++) {
      (function (tk) {
        var row = document.createElement("tr");
        row.setAttribute("data-task-id", String(tk.id));

        var tdCb = document.createElement("td");
        var cb = document.createElement("input");
        cb.type = "checkbox";
        cb.className = "queue-row-cb";
        cb.checked = state.selectedTaskIDs.has(tk.id);
        cb.setAttribute("aria-label", "#" + tk.id);
        cb.addEventListener("change", function () {
          if (cb.checked) state.selectedTaskIDs.add(tk.id);
          else state.selectedTaskIDs.delete(tk.id);
          updateBulkSelectionBar();
        });
        tdCb.appendChild(cb);
        row.appendChild(tdCb);

        row.appendChild(el("td", "tabular", "#" + tk.id));
        row.appendChild(el("td", "text-sm", tk.domain_name || "-"));

        var tdSrc = document.createElement("td");
        tdSrc.appendChild(el("div", "mono", tk.source_account));
        tdSrc.appendChild(el("div", "text-sm text-muted", (tk.source_server || "") + ":" + (tk.source_port || 993)));
        row.appendChild(tdSrc);

        var tdDst = document.createElement("td");
        tdDst.appendChild(el("div", "mono", tk.destination_account));
        tdDst.appendChild(el("div", "text-sm text-muted", (tk.destination_server || "") + ":" + (tk.dest_port || 993)));
        row.appendChild(tdDst);

        var tdStatus = document.createElement("td");
        tdStatus.appendChild(el("span", taskStatusBadgeClass(tk.status), taskStatusLabel(tk.status)));
        if (tk.sync_calendar || tk.sync_contacts || tk.sync_mail === false) {
          var scopeWrap = el("div", "scope-badges mt-sm");
          if (tk.sync_mail) scopeWrap.appendChild(el("span", "badge badge-scope", t("index.scope_mail")));
          if (tk.sync_calendar) scopeWrap.appendChild(el("span", "badge badge-scope", t("index.scope_calendar")));
          if (tk.sync_contacts) scopeWrap.appendChild(el("span", "badge badge-scope", t("index.scope_contacts")));
          tdStatus.appendChild(scopeWrap);
        }
        row.appendChild(tdStatus);

        var tdProg = document.createElement("td");
        var prog = document.createElement("progress");
        prog.className = "progress-bar";
        prog.max = 100;
        prog.value = tk.status === "Done" ? 100 : (tk.progress_percent || 0);
        if (tk.status === "Done") prog.classList.add("is-done");
        if (tk.status === "Error") prog.classList.add("is-error");
        tdProg.appendChild(prog);
        tdProg.appendChild(el("div", "text-sm tabular mt-sm", buildProgressText(tk)));
        if (tk.status === "Error" && tk.error_hint) {
          tdProg.appendChild(el("div", "text-sm badge badge-danger mt-sm", t("errors.cat_" + (tk.error_category || "unknown"))));
        }
        row.appendChild(tdProg);

        var tdAct = document.createElement("td");
        var btnGroup = el("div", "btn-row");

        var stepsBtn = el("button", "btn btn-sm", t("index.btn_steps"));
        stepsBtn.type = "button";
        stepsBtn.addEventListener("click", function () {
          if (state.expandedTaskIDs.has(tk.id)) state.expandedTaskIDs.delete(tk.id);
          else state.expandedTaskIDs.add(tk.id);
          renderQueue();
        });
        btnGroup.appendChild(stepsBtn);

        var logBtn = el("button", "btn btn-sm", t("index.btn_log"));
        logBtn.type = "button";
        logBtn.addEventListener("click", function () { openTaskModal(tk.id); });
        btnGroup.appendChild(logBtn);

        if (tk.status === "In Progress" || tk.status === "Pending") {
          var cancelBtn = el("button", "btn btn-sm btn-warning", t("index.btn_cancel"));
          cancelBtn.type = "button";
          cancelBtn.addEventListener("click", function () { cancelTask(tk.id); });
          btnGroup.appendChild(cancelBtn);
        } else {
          var retryBtn = el("button", "btn btn-sm btn-primary", t("index.btn_retry"));
          retryBtn.type = "button";
          retryBtn.addEventListener("click", function () { retryTask(tk.id); });
          btnGroup.appendChild(retryBtn);

          var delBtn = el("button", "btn btn-sm btn-danger", t("index.btn_delete"));
          delBtn.type = "button";
          delBtn.addEventListener("click", function () { deleteTask(tk.id); });
          btnGroup.appendChild(delBtn);
        }

        tdAct.appendChild(btnGroup);
        row.appendChild(tdAct);
        tbody.appendChild(row);

        if (state.expandedTaskIDs.has(tk.id)) {
          var detTr = document.createElement("tr");
          detTr.setAttribute("data-task-detail-id", String(tk.id));
          var detTd = el("td", "row-detail-cell");
          detTd.colSpan = 8;

          var stepperWrap = el("div", "stepper");
          renderStepper(stepperWrap, tk.steps, tk.phase);
          detTd.appendChild(stepperWrap);

          if (tk.error_hint || tk.error_detail) {
            var errBox = el("div", "error-callout");
            renderErrorCallout(errBox, tk);
            detTd.appendChild(errBox);
          }

          detTr.appendChild(detTd);
          tbody.appendChild(detTr);
        }
      })(state.tasks[i]);
    }

    updateBulkSelectionBar();
  }

  function updatePagination(res) {
    state.totalPages = res.total_pages || 1;
    var info = document.getElementById("queue-page-info");
    var prevBtn = document.getElementById("queue-prev-btn");
    var nextBtn = document.getElementById("queue-next-btn");
    if (info) {
      info.textContent = state.page + " / " + state.totalPages + " (" + t("index.total") + ": " + (res.total || 0) + ")";
    }
    if (prevBtn) prevBtn.disabled = state.page <= 1;
    if (nextBtn) nextBtn.disabled = state.page >= state.totalPages;
  }

  function loadTasks() {
    var params = new URLSearchParams();
    params.set("domain_id", state.scope === "active" && state.activeDomainId ? String(state.activeDomainId) : "all");
    if (state.statusFilter) params.set("status", state.statusFilter);
    if (state.searchQuery) params.set("q", state.searchQuery);
    params.set("page", String(state.page));
    params.set("page_size", String(state.pageSize));

    return MMS.apiFetch("/api/tasks?" + params.toString())
      .then(function (res) {
        state.tasks = Array.isArray(res.tasks) ? res.tasks : [];
        if (res.page && res.page > 0) state.page = res.page;
        if (res.stats) renderKPIs(res.stats);
        renderQueue();
        updatePagination(res);
      })
      .catch(function (err) {
        MMS.showToast(err.message, "error");
      });
  }

  function cancelTask(id) {
    MMS.apiFetch("/api/tasks/" + id + "/cancel", { method: "POST" })
      .then(function () {
        MMS.showToast(t("index.task_cancelled"), "success");
        loadTasks();
      })
      .catch(function (err) { MMS.showToast(err.message, "error"); });
  }

  function retryTask(id) {
    MMS.apiFetch("/api/tasks/" + id + "/retry", { method: "POST" })
      .then(function () {
        MMS.showToast(t("index.task_retried"), "success");
        loadTasks();
      })
      .catch(function (err) { MMS.showToast(err.message, "error"); });
  }

  function deleteTask(id) {
    if (!window.confirm(t("index.confirm_delete"))) return;
    MMS.apiFetch("/api/tasks/" + id, { method: "DELETE" })
      .then(function () {
        state.selectedTaskIDs.delete(id);
        MMS.showToast(t("index.task_deleted"), "success");
        loadTasks();
      })
      .catch(function (err) { MMS.showToast(err.message, "error"); });
  }

  function runBulkQueueAction(action) {
    var ids = Array.from(state.selectedTaskIDs);
    if (ids.length === 0) return;
    if (action === "delete" && !window.confirm(t("index.confirm_bulk_delete"))) return;

    var resultsBanner = document.getElementById("queue-bulk-results");
    if (resultsBanner) resultsBanner.classList.add("hidden");

    MMS.apiFetch("/api/tasks/bulk", {
      method: "POST",
      json: { action: action, task_ids: ids }
    })
      .then(function (res) {
        var items = (res && Array.isArray(res.results)) ? res.results : [];
        var okCount = 0;
        var detailMsgs = [];
        var failCount = 0;
        for (var i = 0; i < items.length; i++) {
          var it = items[i];
          if (it.ok) {
            okCount++;
            if (action === "delete") state.selectedTaskIDs.delete(it.id);
            if (action === "validate") {
              detailMsgs.push("#" + it.id + ": " + t("index.source_label") + " " + t("common.yes") + ", " + t("index.dest_label") + " " + t("common.yes"));
            }
          } else {
            failCount++;
            detailMsgs.push("#" + it.id + ": " + (it.error || t("common.no")));
          }
        }
        if (action !== "validate" && action !== "delete") {
          state.selectedTaskIDs.clear();
        }
        if (resultsBanner) {
          clearEl(resultsBanner);
          resultsBanner.className = "alert mt-sm " + (failCount > 0 ? "alert-warning" : "alert-success");
          var summaryLine = el("div", "fw-bold", t("index.bulk_action_done") + " (" + okCount + "/" + items.length + ")");
          resultsBanner.appendChild(summaryLine);
          if (detailMsgs.length > 0) {
            resultsBanner.appendChild(el("div", "text-sm", detailMsgs.join(" | ")));
          }
          resultsBanner.classList.remove("hidden");
        }
        loadTasks();
      })
      .catch(function (err) {
        MMS.showToast(err.message, "error");
      });
  }

  function openTaskModal(id) {
    state.modalTaskID = id;
    var modal = document.getElementById("task-modal");
    var titleEl = document.getElementById("task-modal-title");
    var stepsEl = document.getElementById("task-modal-steps");
    var errEl = document.getElementById("task-modal-error");
    var logEl = document.getElementById("task-modal-log");
    if (!modal) return;

    if (titleEl) titleEl.textContent = t("index.log_modal_title") + " (#" + id + ")";
    if (logEl) logEl.textContent = t("common.loading");
    if (errEl) errEl.classList.add("hidden");
    if (stepsEl) clearEl(stepsEl);
    modal.classList.remove("hidden");

    MMS.apiFetch("/api/tasks/" + id + "/log")
      .then(function (res) {
        if (stepsEl) renderStepper(stepsEl, res.steps, res.phase);
        if (errEl) renderErrorCallout(errEl, res);
        if (logEl) logEl.textContent = res.log ? res.log : t("index.log_empty");
      })
      .catch(function (err) {
        if (logEl) logEl.textContent = err.message;
      });
  }

  function closeTaskModal() {
    var modal = document.getElementById("task-modal");
    if (modal) modal.classList.add("hidden");
    state.modalTaskID = null;
  }

  function wireQueueControls() {
    var scopeActive = document.getElementById("scope-active-btn");
    var scopeAll = document.getElementById("scope-all-btn");
    if (scopeActive && scopeAll) {
      var setScope = function (sc) {
        state.scope = sc;
        state.page = 1;
        scopeActive.classList.toggle("is-active", sc === "active");
        scopeAll.classList.toggle("is-active", sc === "all");
        loadTasks();
        loadBulkJobs();
      };
      scopeActive.addEventListener("click", function () { setScope("active"); });
      scopeAll.addEventListener("click", function () { setScope("all"); });
    }

    var setStatusFilter = function (st) {
      state.statusFilter = st;
      state.page = 1;
      var pills = document.querySelectorAll("#queue-status-pills .pill-btn");
      for (var i = 0; i < pills.length; i++) {
        pills[i].classList.toggle("is-active", pills[i].getAttribute("data-status-filter") === st);
      }
      var kpis = document.querySelectorAll(".kpi-card[data-kpi-filter]");
      for (var j = 0; j < kpis.length; j++) {
        kpis[j].classList.toggle("is-selected", kpis[j].getAttribute("data-kpi-filter") === st);
      }
      loadTasks();
    };

    var pills = document.querySelectorAll("#queue-status-pills .pill-btn");
    for (var i = 0; i < pills.length; i++) {
      pills[i].addEventListener("click", function (evt) {
        setStatusFilter(evt.currentTarget.getAttribute("data-status-filter") || "");
      });
    }

    var kpis = document.querySelectorAll(".kpi-card[data-kpi-filter]");
    for (var j = 0; j < kpis.length; j++) {
      kpis[j].addEventListener("click", function (evt) {
        setStatusFilter(evt.currentTarget.getAttribute("data-kpi-filter") || "");
      });
    }

    var searchInput = document.getElementById("queue-search");
    var searchTimer = null;
    if (searchInput) {
      searchInput.addEventListener("input", function () {
        window.clearTimeout(searchTimer);
        searchTimer = window.setTimeout(function () {
          state.searchQuery = searchInput.value.trim();
          state.page = 1;
          loadTasks();
        }, 250);
      });
    }

    var refreshBtn = document.getElementById("queue-refresh-btn");
    if (refreshBtn) refreshBtn.addEventListener("click", loadTasks);

    var selectAllCb = document.getElementById("queue-select-all");
    if (selectAllCb) {
      selectAllCb.addEventListener("change", function () {
        for (var k = 0; k < state.tasks.length; k++) {
          if (selectAllCb.checked) state.selectedTaskIDs.add(state.tasks[k].id);
          else state.selectedTaskIDs.delete(state.tasks[k].id);
        }
        renderQueue();
      });
    }

    var bulkBtns = document.querySelectorAll("#queue-bulk-bar [data-bulk-action]");
    for (var b = 0; b < bulkBtns.length; b++) {
      bulkBtns[b].addEventListener("click", function (evt) {
        runBulkQueueAction(evt.currentTarget.getAttribute("data-bulk-action"));
      });
    }

    var prevBtn = document.getElementById("queue-prev-btn");
    var nextBtn = document.getElementById("queue-next-btn");
    if (prevBtn) {
      prevBtn.addEventListener("click", function () {
        if (state.page > 1) { state.page--; loadTasks(); }
      });
    }
    if (nextBtn) {
      nextBtn.addEventListener("click", function () {
        if (state.page < state.totalPages) { state.page++; loadTasks(); }
      });
    }

    var modalClose = document.getElementById("task-modal-close");
    var modalBackdrop = document.getElementById("task-modal");
    if (modalClose) modalClose.addEventListener("click", closeTaskModal);
    if (modalBackdrop) {
      modalBackdrop.addEventListener("click", function (evt) {
        if (evt.target === modalBackdrop) closeTaskModal();
      });
    }
    document.addEventListener("keydown", function (evt) {
      if (evt.key === "Escape") closeTaskModal();
    });
  }

  function applyTaskUpdate(data) {
    if (!data) return;
    var id = data.id || data.task_id;
    if (!id) return;

    if (data.deleted) {
      state.selectedTaskIDs.delete(id);
      state.tasks = state.tasks.filter(function (tk) { return tk.id !== id; });
      renderQueue();
      return;
    }

    var found = false;
    for (var i = 0; i < state.tasks.length; i++) {
      if (state.tasks[i].id === id) {
        found = true;
        var tk = state.tasks[i];
        if (data.status) tk.status = data.status;
        if (data.phase) tk.phase = data.phase;
        if (typeof data.percent === "number") tk.progress_percent = data.percent;
        if (typeof data.progress_percent === "number") tk.progress_percent = data.progress_percent;
        if (data.current_folder !== undefined) tk.current_folder = data.current_folder;
        if (typeof data.folders_done === "number") tk.folders_done = data.folders_done;
        if (typeof data.folders_total === "number") tk.folders_total = data.folders_total;
        if (typeof data.msgs_done === "number") tk.msgs_done = data.msgs_done;
        if (typeof data.msgs_total === "number") tk.msgs_total = data.msgs_total;
        if (data.speed !== undefined) tk.speed = data.speed;
        if (data.bytes_copied !== undefined) tk.bytes_copied = data.bytes_copied;
        if (typeof data.eta_seconds === "number") tk.eta_seconds = data.eta_seconds;
        if (typeof data.messages_copied === "number") tk.messages_copied = data.messages_copied;
        if (typeof data.calendar_events_copied === "number") tk.calendar_events_copied = data.calendar_events_copied;
        if (typeof data.contacts_copied === "number") tk.contacts_copied = data.contacts_copied;
        if (data.error_category !== undefined) tk.error_category = data.error_category;
        if (data.error_detail !== undefined) tk.error_detail = data.error_detail;
        if (data.error_hint !== undefined) tk.error_hint = data.error_hint;
        if (Array.isArray(data.steps) && data.steps.length > 0) tk.steps = data.steps;
        break;
      }
    }

    if (found) {
      renderQueue();
    } else if (data.status === "Pending" || data.status === "In Progress") {
      loadTasks();
    }

    if (state.currentBulkJob && Array.isArray(state.currentBulkJob.tasks)) {
      var touchedBulk = false;
      for (var j = 0; j < state.currentBulkJob.tasks.length; j++) {
        if (state.currentBulkJob.tasks[j].id === id) {
          touchedBulk = true;
          var btk = state.currentBulkJob.tasks[j];
          if (data.status) btk.status = data.status;
          if (data.phase) btk.phase = data.phase;
          if (typeof data.percent === "number") btk.progress_percent = data.percent;
          if (typeof data.progress_percent === "number") btk.progress_percent = data.progress_percent;
          if (data.current_folder !== undefined) btk.current_folder = data.current_folder;
          if (data.error_hint !== undefined) btk.error_hint = data.error_hint;
          break;
        }
      }
      if (touchedBulk) renderBulkLiveJob(state.currentBulkJob);
    }

    if (id === state.lastSingleTaskID && data.status === "Done" && state.lastSinglePayload) {
      var compWrap = document.getElementById("folder-comparison-wrap");
      if (compWrap && !compWrap.classList.contains("hidden")) {
        runSingleStats(state.lastSinglePayload);
      }
    }
  }

  function connectSSE() {
    if (typeof window.EventSource !== "function") return;
    var badge = document.getElementById("sse-badge");
    var es = new window.EventSource("/api/events");

    es.onopen = function () {
      if (badge) {
        badge.className = "badge badge-success";
        badge.textContent = t("index.sse_connected");
      }
      if (state.sseDisconnectedOnce) {
        state.sseDisconnectedOnce = false;
        loadTasks();
        if (state.currentBulkJobID) loadBulkStatus(state.currentBulkJobID);
      }
    };

    es.onerror = function () {
      state.sseDisconnectedOnce = true;
      if (badge) {
        badge.className = "badge badge-warning";
        badge.textContent = t("index.sse_reconnecting");
      }
    };

    es.addEventListener("task_update", function (evt) {
      try {
        state.lastTaskEventAt = Date.now();
        applyTaskUpdate(JSON.parse(evt.data));
      } catch (_) {}
    });

    var bulkRefreshTimer = null;
    function scheduleBulkJobsRefresh(immediate) {
      if (bulkRefreshTimer) {
        window.clearTimeout(bulkRefreshTimer);
        bulkRefreshTimer = null;
      }
      if (immediate) {
        loadBulkJobs();
        return;
      }
      bulkRefreshTimer = window.setTimeout(function () {
        bulkRefreshTimer = null;
        loadBulkJobs();
      }, 300);
    }

    es.addEventListener("bulk_update", function (evt) {
      try {
        var job = JSON.parse(evt.data);
        if (job) {
          var sel = document.getElementById("bulk-recent-select");
          if (sel) {
            var opt = sel.querySelector('option[value="' + job.id + '"]');
            if (opt) {
              opt.textContent = "#" + job.id + " - " + (job.name || jobStatusLabel(job.status)) + " (" + (job.completed_items || 0) + "/" + (job.total_items || 0) + ")";
            }
          }
          if (!state.currentBulkJobID || state.currentBulkJobID === job.id) {
            renderBulkLiveJob(job);
          }
          var isTerminal = job.status === "completed" || job.status === "partial_failed" || job.status === "failed" || job.status === "cancelled";
          scheduleBulkJobsRefresh(isTerminal);
        }
      } catch (_) {}
    });

    es.addEventListener("stats_update", function (evt) {
      try {
        var payload = JSON.parse(evt.data);
        if (state.scope === "all") {
          MMS.apiFetch("/api/stats?domain_id=all").then(renderKPIs).catch(function () {});
        } else if (payload && payload.domain_id && payload.domain_id === state.activeDomainId) {
          renderKPIs(payload.stats);
        }
      } catch (_) {}
    });
  }

  document.addEventListener("mms:domain-changed", function (evt) {
    var dom = evt.detail;
    if (dom) {
      state.activeDomainId = dom.id;
      state.activeDomain = dom;
      updateSuffixBadges();
    } else {
      readBannerDomain();
    }
    updateSyncScopeVisibility("single");
    updateSyncScopeVisibility("bulk");
    state.previewRows = [];
    var previewArea = document.getElementById("bulk-preview-area");
    var previewTbody = document.getElementById("bulk-preview-tbody");
    if (previewArea) previewArea.classList.add("hidden");
    if (previewTbody) clearEl(previewTbody);
    updateBulkButtonsState();
    state.page = 1;
    state.currentBulkJobID = null;
    loadTasks();
    loadBulkJobs();
  });

  document.addEventListener("DOMContentLoaded", function () {
    readBannerDomain();
    wireTabs();
    wireTLSWarnings("single");
    wireTLSWarnings("bulk");
    wireScopeControls("single");
    wireScopeControls("bulk");
    wireSingleSync();
    wireBulkMigration();
    wireQueueControls();

    MMS.ready().then(function () {
      loadTasks();
      loadBulkJobs();
      connectSSE();
      window.setInterval(function () {
        if (document.hidden) return;
        var hasActive = false;
        for (var i = 0; i < state.tasks.length; i++) {
          if (state.tasks[i].status === "In Progress" || state.tasks[i].status === "Pending") {
            hasActive = true;
            break;
          }
        }
        if (!hasActive) return;
        if (Date.now() - (state.lastTaskEventAt || 0) >= 4000) {
          loadTasks();
        }
      }, 4000);
    });
  });
})();
