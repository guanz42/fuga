// Fuga Mobile-First Evidence Console (zero-build vanilla JS, go:embed served).
(function () {
  "use strict";

  var MAX_ROWS = 500;
  var toastTimer = null;

  function el(tag, cls, text) {
    var e = document.createElement(tag);
    if (cls) e.className = cls;
    if (text != null) e.textContent = text;
    return e;
  }

  function showToast(msg) {
    var box = document.getElementById("toast");
    if (!box) return;
    box.textContent = msg;
    box.classList.add("show");
    clearTimeout(toastTimer);
    toastTimer = setTimeout(function () {
      box.classList.remove("show");
    }, 3600);
  }

  function lookup(words, key) {
    return words && Object.prototype.hasOwnProperty.call(words, key) ? words[key] : "";
  }

  function label(i18n, domain, value) {
    return lookup(i18n.labels && i18n.labels[domain], value) || value || i18n.messages.unrecorded;
  }

  // ---------- Index Page: Triage Filter Pills & Search ----------
  function initIndexFilters() {
    var filters = document.getElementById("task-filters");
    var list = document.getElementById("task-list");
    if (!filters || !list) return;

    var cards = Array.prototype.slice.call(list.querySelectorAll(".task-card"));
    var search = document.getElementById("task-search");
    var activeFilter = "all";

    // Annotate counts on filter pills
    var counts = { all: cards.length, WAITING_USER: 0, RUNNING: 0, COMPLETED: 0, FAILED: 0 };
    cards.forEach(function (c) {
      var st = c.getAttribute("data-status");
      if (counts[st] != null) counts[st]++;
    });
    filters.querySelectorAll(".pill").forEach(function (btn) {
      var f = btn.getAttribute("data-filter");
      if (counts[f] != null) {
        btn.textContent = btn.textContent + " (" + counts[f] + ")";
      }
      btn.addEventListener("click", function () {
        activeFilter = f;
        filters.querySelectorAll(".pill").forEach(function (p) { p.classList.remove("active"); });
        btn.classList.add("active");
        apply();
      });
    });

    function apply() {
      var q = search ? search.value.trim().toLowerCase() : "";
      cards.forEach(function (c) {
        var st = c.getAttribute("data-status") || "";
        var text = (c.getAttribute("data-search") || "").toLowerCase();
        var matchFilter = activeFilter === "all" || st === activeFilter;
        var matchSearch = !q || text.indexOf(q) !== -1;
        c.style.display = matchFilter && matchSearch ? "" : "none";
      });
    }
    if (search) search.addEventListener("input", apply);
  }

  // ---------- Detail Page: 4-Tab Navigation & Lazy Evidence Loaders ----------
  var loadedTabs = {};

  function loadDiffTab(taskId) {
    if (loadedTabs.diff) return;
    loadedTabs.diff = true;
    var box = document.getElementById("diff-container");
    var meta = document.getElementById("diff-meta");
    if (!box) return;
    box.textContent = "正在加载 Diff…";
    fetch("/api/tasks/" + encodeURIComponent(taskId) + "/diff", { headers: { Accept: "application/json" }, cache: "no-store" })
      .then(function (r) { return r.json(); })
      .then(function (data) {
        box.innerHTML = "";
        if (!data || !data.available || !data.files || data.files.length === 0) {
          box.appendChild(el("p", "muted", "当前尚无候选补丁 Diff（尚未生成或无代码变更）。"));
          return;
        }
        if (meta && data.stat) {
          meta.textContent = data.stat.files + " 文件 · +" + data.stat.added + " / -" + data.stat.deleted;
        }
        var chips = el("div", "diff-summary");
        data.files.forEach(function (f, idx) {
          var chip = el("a", "badge", f.path + " (+" + f.added + "/-" + f.deleted + ")");
          chip.href = "#diff-file-" + idx;
          chip.style.borderColor = "var(--border)";
          chips.appendChild(chip);
        });
        box.appendChild(chips);

        data.files.forEach(function (f, idx) {
          var det = el("details", "diff-file");
          det.id = "diff-file-" + idx;
          det.open = idx < 4;
          var sum = el("summary");
          sum.appendChild(el("span", null, f.path));
          sum.appendChild(el("span", "muted", "+" + f.added + " / -" + f.deleted));
          det.appendChild(sum);

          var code = el("pre", "diff-code");
          (f.lines || []).forEach(function (line) {
            var cls = "diff-line";
            if (line.indexOf("@@") === 0) cls += " hunk";
            else if (line.indexOf("+") === 0 && line.indexOf("+++") !== 0) cls += " add";
            else if (line.indexOf("-") === 0 && line.indexOf("---") !== 0) cls += " del";
            code.appendChild(el("div", cls, line));
          });
          if (f.truncated) {
            code.appendChild(el("div", "diff-line muted", "…（单文件行数已截断，完整补丁见主机任务目录）"));
          }
          det.appendChild(code);
          box.appendChild(det);
        });
      })
      .catch(function () {
        loadedTabs.diff = false;
        box.textContent = "加载 Diff 失败，请重试。";
      });
  }

  function loadEvidenceTab(taskId) {
    if (loadedTabs.evidence) return;
    loadedTabs.evidence = true;
    var designBox = document.getElementById("design-container");
    var logBox = document.getElementById("testlog-container");

    if (designBox) {
      fetch("/api/tasks/" + encodeURIComponent(taskId) + "/design", { headers: { Accept: "application/json" }, cache: "no-store" })
        .then(function (r) { return r.json(); })
        .then(function (d) {
          designBox.innerHTML = "";
          if (!d || !d.available || !d.content) {
            designBox.appendChild(el("p", "muted", "当前任务未启用设计阶段或尚未生成 design.md。"));
            return;
          }
          designBox.appendChild(el("div", "muted mono", "版本 v" + d.version + (d.path ? " · " + d.path : "")));
          var pre = el("pre", "doc-block", d.content);
          pre.style.marginTop = "8px";
          designBox.appendChild(pre);
        })
        .catch(function () { designBox.textContent = "加载设计文档失败。"; });
    }

    if (logBox) {
      fetch("/api/tasks/" + encodeURIComponent(taskId) + "/test-log", { headers: { Accept: "application/json" }, cache: "no-store" })
        .then(function (r) { return r.json(); })
        .then(function (t) {
          logBox.innerHTML = "";
          if (!t || !t.available || !t.log_content) {
            logBox.appendChild(el("p", "muted", "当前暂无本地验证输出日志。"));
            return;
          }
          var det = el("details");
          det.appendChild(el("summary", null, t.truncated ? "展开工程验证日志（已截取末尾 128KB）" : "展开工程验证完整日志"));
          var pre = el("pre", "doc-block", t.log_content);
          pre.style.marginTop = "8px";
          det.appendChild(pre);
          logBox.appendChild(det);
        })
        .catch(function () { logBox.textContent = "加载验证日志失败。"; });
    }
  }

  function initDetailTabs(taskId) {
    var nav = document.getElementById("detail-tabs");
    if (!nav) return;
    var btns = Array.prototype.slice.call(nav.querySelectorAll(".tab-btn"));
    var panels = Array.prototype.slice.call(document.querySelectorAll(".tab-panel"));

    function activate(tab) {
      if (["overview", "diff", "evidence", "stream"].indexOf(tab) === -1) tab = "overview";
      btns.forEach(function (b) { b.classList.toggle("active", b.getAttribute("data-tab") === tab); });
      panels.forEach(function (p) { p.classList.toggle("active", p.getAttribute("data-panel") === tab); });
      if (tab === "diff") loadDiffTab(taskId);
      if (tab === "evidence") loadEvidenceTab(taskId);
    }

    btns.forEach(function (b) {
      b.addEventListener("click", function () {
        var tab = b.getAttribute("data-tab");
        if (history && history.replaceState) history.replaceState(null, "", "#" + tab);
        activate(tab);
      });
    });

    var initial = (window.location.hash || "").replace(/^#/, "");
    activate(initial || "overview");
    window.addEventListener("hashchange", function () {
      activate((window.location.hash || "").replace(/^#/, "") || "overview");
    });
  }

  // ---------- SSE Live Event Timeline ----------
  function renderEvent(ev, i18n) {
    var line = el("div", "ev");
    var head = "[" + (ev.transition_seq != null ? ev.transition_seq : "?") + "] " +
      label(i18n, "event", ev.event) + " · " + label(i18n, "stage", ev.stage);
    line.appendChild(el("span", "muted", ev.ts ? ev.ts + "  " : ""));
    line.appendChild(el("strong", null, head));
    if (ev.task_status) {
      line.appendChild(document.createTextNode("  " + i18n.messages.taskStatus + "：" + label(i18n, "taskStatus", ev.task_status)));
    }
    if (ev.quality_status) {
      line.appendChild(document.createTextNode("  " + i18n.messages.qualityStatus + "：" + label(i18n, "qualityStatus", ev.quality_status)));
    }
    var reason = lookup(i18n.labels && i18n.labels.reason, ev.reason_code);
    var diagnosis = reason || ev.summary;
    if (diagnosis) line.appendChild(el("div", null, diagnosis));
    if (reason && ev.summary) {
      var details = el("details");
      details.appendChild(el("summary", null, i18n.messages.rawDetails));
      details.appendChild(el("pre", "doc-block", ev.summary));
      line.appendChild(details);
    }
    return line;
  }

  function makeSSEParser(onData) {
    var buf = "";
    return function (chunk) {
      buf += chunk;
      var idx;
      while ((idx = buf.indexOf("\n\n")) !== -1) {
        var frame = buf.slice(0, idx);
        buf = buf.slice(idx + 2);
        var dataLines = [];
        var id = null;
        frame.split("\n").forEach(function (line) {
          if (line.indexOf("data:") === 0) dataLines.push(line.slice(5).replace(/^ /, ""));
          else if (line.indexOf("id:") === 0) id = line.slice(3).replace(/^ /, "");
        });
        if (dataLines.length > 0) onData(dataLines.join("\n"), id);
      }
    };
  }

  function startTimeline(box, taskId, i18n) {
    var lastID = null;
    var abort = new AbortController();
    var statusDot = document.getElementById("live-status");

    function setLive(ok, txt) {
      if (!statusDot) return;
      statusDot.classList.toggle("connected", ok);
      statusDot.textContent = txt;
    }

    function connect(afterSeq) {
      var url = "/api/tasks/" + encodeURIComponent(taskId) + "/events?stream=1";
      if (afterSeq != null) url += "&after_seq=" + encodeURIComponent(afterSeq);
      fetch(url, { headers: { Accept: "text/event-stream" }, signal: abort.signal, cache: "no-store" })
        .then(function (resp) {
          if (!resp.ok || !resp.body) throw new Error("stream status " + resp.status);
          setLive(true, "实时已连接");
          var reader = resp.body.getReader();
          var decoder = new TextDecoder();
          var feed = makeSSEParser(function (data, id) {
            try {
              var ev = JSON.parse(data);
              box.appendChild(renderEvent(ev, i18n));
              while (box.childNodes.length > MAX_ROWS) box.removeChild(box.firstChild);
              box.scrollTop = box.scrollHeight;
              if (id != null) lastID = id;
            } catch (_) {}
          });
          function pump() {
            return reader.read().then(function (res) {
              if (res.done) throw new Error("stream ended");
              feed(decoder.decode(res.value, { stream: true }));
              return pump();
            });
          }
          return pump();
        })
        .catch(function () {
          if (abort.signal.aborted) return;
          setLive(false, "重连中…");
          setTimeout(function () { connect(lastID != null ? lastID : undefined); }, 2500);
        });
    }

    connect(undefined);
    window.addEventListener("beforeunload", function () { abort.abort(); });
  }

  // ---------- Actions, Preset Ignore, Confirm Dialog & Sticky Dock ----------
  function formatActionResult(i18n, action, taskId, status, ok, payload) {
    var msg = i18n.messages;
    if (!ok) {
      var code = payload && payload.code;
      var diagnosis = lookup(i18n.actionErrors, code) || lookup(i18n.http, status) || msg.failed;
      return diagnosis + "（HTTP " + status + (lookup(i18n.actionErrors, code) ? " · " + code : "") + "）";
    }
    if (!payload || payload.task_id !== taskId) return msg.invalidResponse;
    if (action === "resume" && status === 202 && payload.status === "accepted") return msg.resume + " " + payload.task_id;
    if (action === "cancel") return msg.cancel + " " + payload.task_id;
    if (action === "decision") return msg.decision;
    if (action === "ignore" && payload.finding_id) return msg.ignore + " " + payload.finding_id;
    if (action === "commit_merge" || action === "commit_branch") {
      return msg.commit + "：" + (payload.branch || "") + " (" + (payload.commit_sha || "").slice(0, 12) + ")";
    }
    if (action === "export" && payload.patch_path) {
      return msg.export + "：" + payload.patch_path;
    }
    return msg.invalidResponse;
  }

  function postAction(url, csrf, bodyParams) {
    var headers = { "Content-Type": "application/x-www-form-urlencoded", Accept: "application/json" };
    if (csrf) headers["X-Fuga-CSRF"] = csrf;
    return fetch(url, { method: "POST", headers: headers, body: bodyParams.toString() }).then(function (resp) {
      return resp.text().then(function (txt) {
        var payload = null;
        try { payload = JSON.parse(txt); } catch (_) {}
        return { status: resp.status, ok: resp.ok, payload: payload };
      });
    });
  }

  function wireAllActions(taskId, i18n) {
    var dock = document.getElementById("sticky-dock");
    var actionsBox = document.getElementById("actions");
    var csrf = (dock && dock.getAttribute("data-csrf")) || (actionsBox && actionsBox.getAttribute("data-csrf")) || "";
    var out = document.getElementById("action-result");

    // Wire preset dropdowns inside inline ignore forms
    document.querySelectorAll("select.ignore-preset").forEach(function (sel) {
      sel.addEventListener("change", function () {
        var inp = sel.form && sel.form.querySelector('input[name="reason"]');
        if (inp && sel.value) inp.value = sel.value;
      });
    });

    // Wire all .action-form forms (inline ignore + advanced panel)
    document.querySelectorAll("form.action-form").forEach(function (form) {
      form.addEventListener("submit", function (evt) {
        evt.preventDefault();
        var btn = form.querySelector('button[type="submit"]');
        if (btn) btn.disabled = true;
        var body = new URLSearchParams(new FormData(form));
        postAction(form.action, csrf, body)
          .then(function (r) {
            var text = formatActionResult(i18n, form.dataset.action, taskId, r.status, r.ok, r.payload);
            showToast(text);
            if (out) { out.style.display = "block"; out.textContent = text; }
            if (r.ok) setTimeout(function () { window.location.reload(); }, 900);
          })
          .catch(function () { showToast(i18n.messages.network); })
          .finally(function () { if (btn) btn.disabled = false; });
      });
    });

    // Confirm Dialog helper
    var dialog = document.getElementById("confirm-dialog");
    var cTitle = document.getElementById("confirm-title");
    var cText = document.getElementById("confirm-text");
    var cOk = document.getElementById("confirm-ok");
    var cCancel = document.getElementById("confirm-cancel");
    var pendingFn = null;

    if (cCancel && dialog) cCancel.addEventListener("click", function () { dialog.close(); pendingFn = null; });
    if (cOk && dialog) cOk.addEventListener("click", function () {
      var fn = pendingFn;
      pendingFn = null;
      dialog.close();
      if (fn) fn();
    });

    function runWithConfirm(title, text, fn) {
      if (!title || !dialog || !dialog.showModal) { fn(); return; }
      cTitle.textContent = title;
      cText.textContent = text || "";
      pendingFn = fn;
      dialog.showModal();
    }

    // Wire Sticky Dock quick buttons
    if (dock) {
      dock.querySelectorAll("[data-quick-action]").forEach(function (btn) {
        btn.addEventListener("click", function () {
          var act = btn.getAttribute("data-quick-action");
          var exec = function () {
            btn.disabled = true;
            var url = "/api/tasks/" + encodeURIComponent(taskId) + "/";
            var params = new URLSearchParams();
            if (csrf) params.set("csrf_token", csrf);
            if (act === "resume") url += "resume";
            else if (act === "cancel") url += "cancel";
            else if (act === "export") { url += "export"; params.set("force", "false"); }
            else if (act === "commit_merge") { url += "commit"; params.set("new_branch", "false"); }
            else if (act === "commit_branch") { url += "commit"; params.set("new_branch", "true"); }
            postAction(url, csrf, params)
              .then(function (r) {
                showToast(formatActionResult(i18n, act, taskId, r.status, r.ok, r.payload));
                if (r.ok) setTimeout(function () { window.location.reload(); }, 900);
              })
              .catch(function () { showToast(i18n.messages.network); })
              .finally(function () { btn.disabled = false; });
          };
          runWithConfirm(btn.getAttribute("data-confirm-title"), btn.getAttribute("data-confirm-text"), exec);
        });
      });
    }

    // Wire Design Feedback Dialog
    var openDec = document.getElementById("open-decision-dialog");
    var decDialog = document.getElementById("decision-dialog");
    var decCancel = document.getElementById("decision-cancel");
    var decForm = document.getElementById("decision-form");
    if (openDec && decDialog && decDialog.showModal) {
      openDec.addEventListener("click", function () { decDialog.showModal(); });
    }
    if (decCancel && decDialog) decCancel.addEventListener("click", function () { decDialog.close(); });
    if (decForm && decDialog) {
      decForm.addEventListener("submit", function (evt) {
        evt.preventDefault();
        var params = new URLSearchParams(new FormData(decForm));
        if (csrf) params.set("csrf_token", csrf);
        postAction("/api/tasks/" + encodeURIComponent(taskId) + "/decision", csrf, params)
          .then(function (r) {
            decDialog.close();
            showToast(formatActionResult(i18n, "decision", taskId, r.status, r.ok, r.payload));
            if (r.ok) setTimeout(function () { window.location.reload(); }, 900);
          })
          .catch(function () { showToast(i18n.messages.network); });
      });
    }
  }

  document.addEventListener("DOMContentLoaded", function () {
    initIndexFilters();
    var box = document.getElementById("timeline");
    if (!box) return;
    var taskId = box.getAttribute("data-task");
    var i18n = JSON.parse(box.getAttribute("data-i18n"));
    initDetailTabs(taskId);
    startTimeline(box, taskId, i18n);
    wireAllActions(taskId, i18n);
  });
})();
