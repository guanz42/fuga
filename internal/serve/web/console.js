// Fuga Standalone Mobile PWA Workbench — Core Console, Safe Markdown, Diff & Live SSE (zero-build vanilla JS).
(function () {
  "use strict";

  var MAX_ROWS = 500;
  var toastTimer = null;
  var diffCache = {};
  var globalListeners = [];
  var globalSSEStarted = false;

  function el(tag, cls, text) {
    var e = document.createElement(tag);
    if (cls) e.className = cls;
    if (text != null) e.textContent = text;
    return e;
  }

  function clearNode(node) {
    while (node && node.firstChild) node.removeChild(node.firstChild);
  }

  function showToast(msg) {
    var box = document.getElementById("toast");
    if (!box) return;
    box.textContent = msg;
    box.classList.add("show");
    clearTimeout(toastTimer);
    toastTimer = setTimeout(function () {
      box.classList.remove("show");
    }, 3800);
  }

  function getCSRF() {
    return (document.body && document.body.getAttribute("data-csrf")) || "";
  }

  function requestJSON(method, url, csrf, bodyObj) {
    var headers = { Accept: "application/json" };
    if (csrf) headers["X-Fuga-CSRF"] = csrf;
    var opts = { method: method, headers: headers, cache: "no-store" };
    if (bodyObj !== undefined) {
      headers["Content-Type"] = "application/json";
      opts.body = JSON.stringify(bodyObj);
    }
    return fetch(url, opts).then(function (resp) {
      return resp.text().then(function (txt) {
        var payload = null;
        try { payload = JSON.parse(txt); } catch (_) {}
        return { status: resp.status, ok: resp.ok, payload: payload };
      });
    });
  }

  // ---------- Safe Zero-XSS DOM Markdown Renderer ----------
  function appendInlineMarkdown(parent, text) {
    var pattern = /(`[^`]+`|\*\*[^*]+\*\*|\[[^\]]+\]\((?:https?:\/\/|#)[A-Za-z0-9._~:/?#[\]@!$&'()*+,;=%-]+\))/g;
    var last = 0;
    var m;
    while ((m = pattern.exec(text)) !== null) {
      if (m.index > last) {
        parent.appendChild(document.createTextNode(text.slice(last, m.index)));
      }
      var tok = m[0];
      if (tok.charAt(0) === "`") {
        parent.appendChild(el("code", "md-inline mono", tok.slice(1, -1)));
      } else if (tok.slice(0, 2) === "**") {
        parent.appendChild(el("strong", null, tok.slice(2, -2)));
      } else if (tok.charAt(0) === "[") {
        var closeBracket = tok.indexOf("](");
        var lbl = tok.slice(1, closeBracket);
        var href = tok.slice(closeBracket + 2, -1);
        var a = el("a", null, lbl);
        a.href = href;
        if (href.indexOf("http") === 0) {
          a.target = "_blank";
          a.rel = "noopener noreferrer";
        }
        parent.appendChild(a);
      }
      last = pattern.lastIndex;
    }
    if (last < text.length) {
      parent.appendChild(document.createTextNode(text.slice(last)));
    }
  }

  function renderMarkdown(container, rawText, tocContainer) {
    if (!container) return;
    clearNode(container);
    if (tocContainer) {
      clearNode(tocContainer);
      tocContainer.style.display = "none";
    }
    var src = String(rawText || "").replace(/\r\n/g, "\n");
    if (!src.trim()) {
      container.appendChild(el("p", "muted", "暂无内容。"));
      return;
    }

    var lines = src.split("\n");
    var i = 0;
    var secIdx = 0;
    var headings = [];

    while (i < lines.length) {
      var line = lines[i];

      // Fenced code block
      if (/^```/.test(line.trim())) {
        var codeLines = [];
        i++;
        while (i < lines.length && !/^```/.test(lines[i].trim())) {
          codeLines.push(lines[i]);
          i++;
        }
        if (i < lines.length) i++;
        container.appendChild(el("pre", "doc-block mono", codeLines.join("\n")));
        continue;
      }

      // Blank line
      if (!line.trim()) {
        i++;
        continue;
      }

      // Heading (# .. ####)
      var hm = /^(#{1,4})\s+(.+)$/.exec(line);
      if (hm) {
        var level = hm[1].length;
        var hText = hm[2].trim();
        secIdx++;
        var hId = "md-sec-" + secIdx;
        var hEl = el("h" + level);
        hEl.id = hId;
        appendInlineMarkdown(hEl, hText);
        container.appendChild(hEl);
        if (level <= 2) headings.push({ id: hId, text: hText });
        i++;
        continue;
      }

      // Table
      if (line.indexOf("|") !== -1 && i + 1 < lines.length && /^\s*\|?[\s:-]+\|[\s|:-]*$/.test(lines[i + 1])) {
        var wrap = el("div", "md-table-wrap");
        var tbl = el("table", "md-table");
        var parseRow = function (rowStr) {
          var s = rowStr.trim();
          if (s.charAt(0) === "|") s = s.slice(1);
          if (s.charAt(s.length - 1) === "|") s = s.slice(0, -1);
          return s.split("|").map(function (c) { return c.trim(); });
        };
        var thead = el("thead");
        var trHead = el("tr");
        parseRow(line).forEach(function (cell) {
          var th = el("th");
          appendInlineMarkdown(th, cell);
          trHead.appendChild(th);
        });
        thead.appendChild(trHead);
        tbl.appendChild(thead);
        i += 2;
        var tbody = el("tbody");
        while (i < lines.length && lines[i].trim() && lines[i].indexOf("|") !== -1) {
          var tr = el("tr");
          parseRow(lines[i]).forEach(function (cell) {
            var td = el("td");
            appendInlineMarkdown(td, cell);
            tr.appendChild(td);
          });
          tbody.appendChild(tr);
          i++;
        }
        tbl.appendChild(tbody);
        wrap.appendChild(tbl);
        container.appendChild(wrap);
        continue;
      }

      // Blockquote
      if (/^>\s?/.test(line)) {
        var bqLines = [];
        while (i < lines.length && /^>\s?/.test(lines[i])) {
          bqLines.push(lines[i].replace(/^>\s?/, ""));
          i++;
        }
        var bq = el("blockquote");
        appendInlineMarkdown(bq, bqLines.join(" "));
        container.appendChild(bq);
        continue;
      }

      // Unordered or ordered list
      var ulMatch = /^\s*[-*+]\s+(.+)$/.exec(line);
      var olMatch = /^\s*\d+\.\s+(.+)$/.exec(line);
      if (ulMatch || olMatch) {
        var isOrdered = !!olMatch;
        var listEl = el(isOrdered ? "ol" : "ul");
        while (i < lines.length) {
          var mItem = isOrdered ? /^\s*\d+\.\s+(.+)$/.exec(lines[i]) : /^\s*[-*+]\s+(.+)$/.exec(lines[i]);
          if (!mItem) break;
          var li = el("li");
          appendInlineMarkdown(li, mItem[1]);
          listEl.appendChild(li);
          i++;
        }
        container.appendChild(listEl);
        continue;
      }

      // Paragraph
      var pLines = [];
      while (
        i < lines.length &&
        lines[i].trim() &&
        !/^```/.test(lines[i].trim()) &&
        !/^#{1,4}\s+/.test(lines[i]) &&
        !/^>\s?/.test(lines[i]) &&
        !/^\s*[-*+]\s+/.test(lines[i]) &&
        !/^\s*\d+\.\s+/.test(lines[i])
      ) {
        pLines.push(lines[i].trim());
        i++;
      }
      if (pLines.length > 0) {
        var p = el("p");
        appendInlineMarkdown(p, pLines.join(" "));
        container.appendChild(p);
      } else {
        i++;
      }
    }

    if (tocContainer && headings.length >= 2) {
      headings.forEach(function (h) {
        var link = el("a", "md-toc-link", h.text);
        link.href = "#" + h.id;
        tocContainer.appendChild(link);
      });
      tocContainer.style.display = "flex";
    }
  }

  // ---------- Global SSE Multiplexer (/api/events/stream) ----------
  function makeSSEParser(onFrame) {
    var buf = "";
    return function (chunk) {
      buf += chunk;
      var idx;
      while ((idx = buf.indexOf("\n\n")) !== -1) {
        var frame = buf.slice(0, idx);
        buf = buf.slice(idx + 2);
        var dataLines = [];
        var id = null;
        var evType = "message";
        frame.split("\n").forEach(function (line) {
          if (line.indexOf("data:") === 0) dataLines.push(line.slice(5).replace(/^ /, ""));
          else if (line.indexOf("id:") === 0) id = line.slice(3).replace(/^ /, "");
          else if (line.indexOf("event:") === 0) evType = line.slice(6).replace(/^ /, "");
        });
        if (dataLines.length > 0) onFrame(dataLines.join("\n"), id, evType);
      }
    };
  }

  function startGlobalSSE() {
    if (globalSSEStarted) return;
    var dot = document.getElementById("global-live-dot");
    if (!dot) return;
    globalSSEStarted = true;

    var abort = new AbortController();
    function setDot(ok, txt) {
      dot.classList.toggle("connected", ok);
      dot.textContent = txt;
    }

    function connect() {
      fetch("/api/events/stream", { headers: { Accept: "text/event-stream" }, signal: abort.signal, cache: "no-store" })
        .then(function (resp) {
          if (!resp.ok || !resp.body) throw new Error("global stream " + resp.status);
          setDot(true, "实时在线");
          var reader = resp.body.getReader();
          var decoder = new TextDecoder();
          var feed = makeSSEParser(function (data) {
            try {
              var ev = JSON.parse(data);
              globalListeners.forEach(function (fn) {
                try { fn(ev); } catch (_) {}
              });
            } catch (_) {}
          });
          function pump() {
            return reader.read().then(function (res) {
              if (res.done) throw new Error("eof");
              feed(decoder.decode(res.value, { stream: true }));
              return pump();
            });
          }
          return pump();
        })
        .catch(function () {
          if (abort.signal.aborted) return;
          setDot(false, "重连中");
          setTimeout(connect, 3000);
        });
    }

    connect();
    window.addEventListener("beforeunload", function () { abort.abort(); });
  }

  function subscribeGlobalSSE(fn) {
    globalListeners.push(fn);
    startGlobalSSE();
  }

  // ---------- 6-Digit PWA Pairing Modal ----------
  function initPairingDialog() {
    var openBtn = document.getElementById("open-pair-btn");
    var dialog = document.getElementById("pair-dialog");
    if (!openBtn || !dialog || !dialog.showModal) return;

    var pinBox = document.getElementById("pair-pin-code");
    var metaBox = document.getElementById("pair-pin-meta");
    var refreshBtn = document.getElementById("pair-refresh-btn");
    var closeBtn = document.getElementById("pair-close-btn");

    function mintPIN() {
      if (refreshBtn) refreshBtn.disabled = true;
      requestJSON("POST", "/api/auth/pair-pin", getCSRF(), {})
        .then(function (r) {
          if (!r.ok || !r.payload || !r.payload.pin) {
            pinBox.textContent = "不可用";
            metaBox.textContent = "回环免密模式无需配对码";
            return;
          }
          var p = String(r.payload.pin);
          pinBox.textContent = p.slice(0, 3) + " " + p.slice(3);
          metaBox.textContent = "单次有效 · 有效期约 " + Math.max(1, Math.round((r.payload.ttl_sec || 300) / 60)) + " 分钟";
        })
        .catch(function () {
          metaBox.textContent = "生成配对码失败，请检查网络连接";
        })
        .finally(function () {
          if (refreshBtn) refreshBtn.disabled = false;
        });
    }

    openBtn.addEventListener("click", function () {
      dialog.showModal();
      mintPIN();
    });
    if (refreshBtn) refreshBtn.addEventListener("click", mintPIN);
    if (closeBtn) closeBtn.addEventListener("click", function () { dialog.close(); });
  }

  // ---------- Index Page: Triage Filter Pills, Search & Live Updates ----------
  function initIndexFilters() {
    var filters = document.getElementById("task-filters");
    var list = document.getElementById("task-list");
    if (!filters || !list) return;

    var cards = Array.prototype.slice.call(list.querySelectorAll(".task-card"));
    var search = document.getElementById("task-search");
    var activeFilter = "all";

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

    var reloadTimer = null;
    subscribeGlobalSSE(function (gev) {
      if (gev.kind === "task_pulse" && gev.task_id && gev.pulse) {
        var strip = list.querySelector('[data-pulse-for="' + gev.task_id + '"]');
        if (strip) {
          clearNode(strip);
          strip.appendChild(el("span", "pulse-dot"));
          strip.appendChild(el("span", null, gev.pulse.activity || "运行中"));
          strip.appendChild(el("span", "muted mono", "· " + (gev.pulse.tool_calls || 0) + " 次工具 · " + (gev.pulse.elapsed_sec || 0) + "s"));
        }
        return;
      }
      if (gev.kind === "task_event" || gev.kind === "studio_updated") {
        if (search && document.activeElement === search) return;
        clearTimeout(reloadTimer);
        reloadTimer = setTimeout(function () { window.location.reload(); }, 700);
      }
    });
  }

  // ---------- Shared Diff Fetcher, Line-Number Viewer & Inline Finding Snippets ----------
  function fetchTaskDiff(taskId) {
    if (!diffCache[taskId]) {
      diffCache[taskId] = fetch("/api/tasks/" + encodeURIComponent(taskId) + "/diff", {
        headers: { Accept: "application/json" },
        cache: "no-store",
      }).then(function (r) { return r.json(); });
    }
    return diffCache[taskId];
  }

  function isDiffWrapped() {
    try {
      var v = localStorage.getItem("fuga_diff_wrap");
      if (v === null) return window.innerWidth < 680;
      return v === "1";
    } catch (_) {
      return true;
    }
  }

  function buildDiffRows(fileObj, highlightLine, windowRadius) {
    var hunks = fileObj.hunks;
    var rows = [];
    if (hunks && hunks.length > 0) {
      rows = hunks;
    } else {
      (fileObj.lines || []).forEach(function (raw) {
        var kind = "ctx";
        if (raw.indexOf("@@") === 0) kind = "hunk";
        else if (raw.indexOf("+") === 0 && raw.indexOf("+++") !== 0) kind = "add";
        else if (raw.indexOf("-") === 0 && raw.indexOf("---") !== 0) kind = "del";
        rows.push({ kind: kind, text: raw, old_line: 0, new_line: 0 });
      });
    }

    var startIdx = 0;
    var endIdx = rows.length;
    if (windowRadius && rows.length > 0) {
      var center = -1;
      if (highlightLine > 0) {
        for (var i = 0; i < rows.length; i++) {
          if (rows[i].new_line === highlightLine || rows[i].old_line === highlightLine) {
            center = i;
            break;
          }
        }
      }
      if (center === -1) {
        for (var j = 0; j < rows.length; j++) {
          if (rows[j].kind === "add" || rows[j].kind === "del") {
            center = j;
            break;
          }
        }
      }
      if (center === -1) center = 0;
      startIdx = Math.max(0, center - windowRadius);
      endIdx = Math.min(rows.length, center + windowRadius + 1);
    }

    var pre = el("div", "diff-code" + (isDiffWrapped() ? " wrap-lines" : ""));
    for (var k = startIdx; k < endIdx; k++) {
      var h = rows[k];
      var rowCls = "diff-row";
      if (h.kind === "add" || h.kind === "del" || h.kind === "hunk") rowCls += " " + h.kind;
      if (highlightLine > 0 && (h.new_line === highlightLine || h.old_line === highlightLine)) {
        rowCls += " focus-line";
      }
      var row = el("div", rowCls);
      row.appendChild(el("span", "diff-ln", h.old_line > 0 ? String(h.old_line) : ""));
      row.appendChild(el("span", "diff-ln", h.new_line > 0 ? String(h.new_line) : ""));
      row.appendChild(el("span", "diff-txt", h.text));
      pre.appendChild(row);
    }
    return pre;
  }

  function hydrateFindingSnippets(taskId) {
    var items = Array.prototype.slice.call(document.querySelectorAll(".finding-item[data-finding-file]"));
    var openItems = items.filter(function (it) {
      return it.getAttribute("data-finding-disp") === "OPEN" && it.getAttribute("data-finding-file");
    });
    if (openItems.length === 0) return;

    fetchTaskDiff(taskId)
      .then(function (data) {
        if (!data || !data.available || !data.files) return;
        openItems.forEach(function (it) {
          var fPath = it.getAttribute("data-finding-file");
          var fLine = parseInt(it.getAttribute("data-finding-line") || "0", 10) || 0;
          var target = it.querySelector("[data-snippet-target]");
          if (!target) return;
          var matchIdx = -1;
          for (var i = 0; i < data.files.length; i++) {
            if (data.files[i].path === fPath || data.files[i].path.slice(-fPath.length) === fPath) {
              matchIdx = i;
              break;
            }
          }
          if (matchIdx === -1) return;
          clearNode(target);
          var det = el("details", "diff-file");
          det.open = true;
          var sum = el("summary");
          sum.appendChild(el("span", null, "代码上下文 · " + data.files[matchIdx].path + (fLine > 0 ? ":" + fLine : "")));
          var jump = el("a", "muted", "查看完整文件 →");
          jump.href = "#diff";
          jump.addEventListener("click", function () {
            setTimeout(function () {
              var full = document.getElementById("diff-file-" + matchIdx);
              if (full) { full.open = true; full.scrollIntoView({ behavior: "smooth", block: "start" }); }
            }, 80);
          });
          sum.appendChild(jump);
          det.appendChild(sum);
          det.appendChild(buildDiffRows(data.files[matchIdx], fLine, 6));
          target.appendChild(det);
        });
      })
      .catch(function () {});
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
    fetchTaskDiff(taskId)
      .then(function (data) {
        clearNode(box);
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
          chip.addEventListener("click", function (ev) {
            ev.preventDefault();
            var target = document.getElementById("diff-file-" + idx);
            if (target) { target.open = true; target.scrollIntoView({ behavior: "smooth", block: "start" }); }
          });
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

          var code = buildDiffRows(f, 0, 0);
          if (f.truncated) {
            code.appendChild(el("div", "diff-row muted", "…（单文件行数已截断，完整补丁见主机任务目录）"));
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

  function wireDiffWrapToggle() {
    var btn = document.getElementById("diff-wrap-toggle");
    if (!btn) return;
    function syncLabel(wrapped) {
      btn.textContent = wrapped ? "切换横向滚动" : "切换自动折行";
      document.querySelectorAll(".diff-code").forEach(function (c) {
        c.classList.toggle("wrap-lines", wrapped);
      });
    }
    syncLabel(isDiffWrapped());
    btn.addEventListener("click", function () {
      var next = !isDiffWrapped();
      try { localStorage.setItem("fuga_diff_wrap", next ? "1" : "0"); } catch (_) {}
      syncLabel(next);
    });
  }

  function renderDesignInto(box, tocBox, toggleBtn, designPayload) {
    if (!box) return;
    clearNode(box);
    if (!designPayload || !designPayload.available || !designPayload.content) {
      box.appendChild(el("p", "muted", "当前任务未启用设计阶段或尚未生成 design.md。"));
      return;
    }
    var rawMode = false;
    var headerMeta = el("div", "muted mono", "版本 v" + designPayload.version + (designPayload.path ? " · " + designPayload.path : ""));
    headerMeta.style.fontSize = "0.78rem";
    headerMeta.style.marginBottom = "8px";
    var bodyHolder = el("div");
    box.appendChild(headerMeta);
    box.appendChild(bodyHolder);

    function draw() {
      clearNode(bodyHolder);
      if (rawMode) {
        if (tocBox) tocBox.style.display = "none";
        bodyHolder.appendChild(el("pre", "doc-block mono", designPayload.content));
      } else {
        renderMarkdown(bodyHolder, designPayload.content, tocBox);
      }
    }
    draw();
    if (toggleBtn && !toggleBtn.dataset.wired) {
      toggleBtn.dataset.wired = "1";
      toggleBtn.addEventListener("click", function () {
        rawMode = !rawMode;
        draw();
      });
    }
  }

  function loadDesignAndLogs(taskId, includeEvidenceTab) {
    var ovDesign = document.getElementById("overview-design-reader");
    var ovToc = document.getElementById("overview-design-toc");
    var ovToggle = document.getElementById("overview-design-raw-toggle");
    var evDesign = includeEvidenceTab ? document.getElementById("design-container") : null;
    var evToggle = document.getElementById("evidence-design-raw-toggle");

    if (ovDesign || evDesign) {
      fetch("/api/tasks/" + encodeURIComponent(taskId) + "/design", { headers: { Accept: "application/json" }, cache: "no-store" })
        .then(function (r) { return r.json(); })
        .then(function (d) {
          if (ovDesign) renderDesignInto(ovDesign, ovToc, ovToggle, d);
          if (evDesign) renderDesignInto(evDesign, null, evToggle, d);
        })
        .catch(function () {
          if (ovDesign) ovDesign.textContent = "加载设计文档失败。";
          if (evDesign) evDesign.textContent = "加载设计文档失败。";
        });
    }

    var ovLog = document.getElementById("overview-testlog-tail");
    var evLog = includeEvidenceTab ? document.getElementById("testlog-container") : null;
    if (ovLog || evLog) {
      fetch("/api/tasks/" + encodeURIComponent(taskId) + "/test-log", { headers: { Accept: "application/json" }, cache: "no-store" })
        .then(function (r) { return r.json(); })
        .then(function (t) {
          if (ovLog) {
            clearNode(ovLog);
            if (!t || !t.available || !t.log_content) {
              ovLog.appendChild(el("p", "muted", "暂无验证失败输出日志（可能缺少验证命令）。"));
            } else {
              var tail = String(t.log_content).split("\n").slice(-35).join("\n");
              ovLog.appendChild(el("pre", "doc-block mono", tail));
            }
          }
          if (evLog) {
            clearNode(evLog);
            if (!t || !t.available || !t.log_content) {
              evLog.appendChild(el("p", "muted", "当前暂无本地验证输出日志。"));
              return;
            }
            var det = el("details");
            det.open = true;
            det.appendChild(el("summary", null, t.truncated ? "工程验证日志（已截取末尾 128KB）" : "工程验证完整日志"));
            var pre = el("pre", "doc-block mono", t.log_content);
            pre.style.marginTop = "8px";
            det.appendChild(pre);
            evLog.appendChild(det);
          }
        })
        .catch(function () {
          if (ovLog) ovLog.textContent = "读取验证日志失败。";
          if (evLog) evLog.textContent = "加载验证日志失败。";
        });
    }
  }

  function initDetailTabs(taskId) {
    var nav = document.getElementById("detail-tabs");
    if (!nav) return;
    var btns = Array.prototype.slice.call(nav.querySelectorAll(".tab-btn"));
    var panels = Array.prototype.slice.call(document.querySelectorAll(".tab-panel"));

    // Pre-hydrate static delivery markdown blocks
    document.querySelectorAll("[data-render-markdown]").forEach(function (node) {
      renderMarkdown(node, node.textContent, null);
    });

    // Hydrate overview design reader / test log tail / inline finding diff snippets immediately
    loadDesignAndLogs(taskId, false);
    hydrateFindingSnippets(taskId);
    wireDiffWrapToggle();

    function activate(tab) {
      if (["overview", "diff", "evidence", "stream"].indexOf(tab) === -1) tab = "overview";
      btns.forEach(function (b) { b.classList.toggle("active", b.getAttribute("data-tab") === tab); });
      panels.forEach(function (p) { p.classList.toggle("active", p.getAttribute("data-panel") === tab); });
      if (tab === "diff") loadDiffTab(taskId);
      if (tab === "evidence" && !loadedTabs.evidence) {
        loadedTabs.evidence = true;
        loadDesignAndLogs(taskId, true);
      }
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

  // ---------- Per-Task SSE Timeline + Live Pulse/Transition Hydration ----------
  function lookup(words, key) {
    return words && Object.prototype.hasOwnProperty.call(words, key) ? words[key] : "";
  }

  function label(i18n, domain, value) {
    return lookup(i18n.labels && i18n.labels[domain], value) || value || i18n.messages.unrecorded;
  }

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

  function isUserTyping() {
    var a = document.activeElement;
    if (!a) return false;
    var tag = (a.tagName || "").toUpperCase();
    return tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT";
  }

  function startTimeline(box, taskId, i18n) {
    var lastID = null;
    var abort = new AbortController();
    var statusDot = document.getElementById("live-status");
    var hero = document.getElementById("task-hero");
    var initialSeq = parseInt((hero && hero.getAttribute("data-transition-seq")) || "0", 10) || 0;
    var reloadTimer = null;

    function setLive(ok, txt) {
      if (!statusDot) return;
      statusDot.classList.toggle("connected", ok);
      statusDot.textContent = txt;
    }

    function scheduleStateRefresh(ev) {
      if (!ev || !ev.transition_seq || ev.transition_seq <= initialSeq) return;
      initialSeq = ev.transition_seq;
      if (isUserTyping()) {
        showToast("任务状态已更新（" + label(i18n, "event", ev.event) + "），提交或点击刷新后生效");
        return;
      }
      clearTimeout(reloadTimer);
      reloadTimer = setTimeout(function () { window.location.reload(); }, 650);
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
              scheduleStateRefresh(ev);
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

    subscribeGlobalSSE(function (gev) {
      if (gev.kind === "task_pulse" && gev.task_id === taskId && gev.pulse) {
        var banner = document.getElementById("detail-pulse-banner");
        var pText = document.getElementById("detail-pulse-text");
        var pMeta = document.getElementById("detail-pulse-meta");
        if (banner && pText && pMeta) {
          banner.style.display = "flex";
          pText.textContent = gev.pulse.activity || "阶段执行中";
          pMeta.textContent = "· " + (gev.pulse.tool_calls || 0) + " 次工具 · " + (gev.pulse.elapsed_sec || 0) + "s";
        }
      }
    });
  }

  // ---------- Actions, Forward-Fix Steering, Custom Commit & Sticky Dock ----------
  function formatActionResult(i18n, action, taskId, status, ok, payload) {
    var msg = i18n.messages;
    if (!ok) {
      var code = payload && payload.code;
      var diagnosis = lookup(i18n.actionErrors, code) || lookup(i18n.http, status) || (payload && payload.error) || msg.failed;
      return diagnosis + "（HTTP " + status + (code ? " · " + code : "") + "）";
    }
    if (!payload || payload.task_id !== taskId) return msg.invalidResponse;
    if (action === "resume" && status === 202) return msg.resume + " " + payload.task_id;
    if (action === "steer" && status === 202) return (msg.steer || "已交回开发修复") + " " + payload.task_id;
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
    var csrf = (dock && dock.getAttribute("data-csrf")) || (actionsBox && actionsBox.getAttribute("data-csrf")) || getCSRF();
    var out = document.getElementById("action-result");

    document.querySelectorAll("select.ignore-preset").forEach(function (sel) {
      sel.addEventListener("change", function () {
        var inp = sel.form && sel.form.querySelector('input[name="reason"]');
        if (inp && sel.value) inp.value = sel.value;
      });
    });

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
            if (r.ok) setTimeout(function () { window.location.reload(); }, 750);
          })
          .catch(function () { showToast(i18n.messages.network); })
          .finally(function () { if (btn) btn.disabled = false; });
      });
    });

    // Forward-Fix Steering forms (Review Blocked & Test Failure Rescue)
    ["steer-review-form", "steer-test-form"].forEach(function (formId) {
      var sForm = document.getElementById(formId);
      if (!sForm) return;
      sForm.addEventListener("submit", function (evt) {
        evt.preventDefault();
        var btn = sForm.querySelector('button[type="submit"]');
        if (btn) btn.disabled = true;
        var fd = new FormData(sForm);
        requestJSON("POST", "/api/tasks/" + encodeURIComponent(taskId) + "/steer", csrf, {
          guidance: String(fd.get("guidance") || ""),
          include_test_failure: fd.get("include_test_failure") === "true",
          grant_revision: true,
        })
          .then(function (r) {
            showToast(formatActionResult(i18n, "steer", taskId, r.status, r.ok, r.payload));
            if (r.ok) setTimeout(function () { window.location.reload(); }, 750);
          })
          .catch(function () { showToast(i18n.messages.network); })
          .finally(function () { if (btn) btn.disabled = false; });
      });
    });

    // Inline "re-run verification only" button
    document.querySelectorAll("[data-inline-resume]").forEach(function (btn) {
      btn.addEventListener("click", function () {
        btn.disabled = true;
        var params = new URLSearchParams();
        if (csrf) params.set("csrf_token", csrf);
        params.set("from", btn.getAttribute("data-inline-resume") || "");
        postAction("/api/tasks/" + encodeURIComponent(taskId) + "/resume", csrf, params)
          .then(function (r) {
            showToast(formatActionResult(i18n, "resume", taskId, r.status, r.ok, r.payload));
            if (r.ok) setTimeout(function () { window.location.reload(); }, 750);
          })
          .catch(function () { showToast(i18n.messages.network); })
          .finally(function () { btn.disabled = false; });
      });
    });

    // Custom Commit Form inside Delivery Preflight Card
    var customCommit = document.getElementById("custom-commit-form");
    if (customCommit) {
      customCommit.addEventListener("submit", function (evt) {
        evt.preventDefault();
        var btn = customCommit.querySelector('button[type="submit"]');
        if (btn) btn.disabled = true;
        var params = new URLSearchParams(new FormData(customCommit));
        if (csrf) params.set("csrf_token", csrf);
        var act = params.get("new_branch") === "true" ? "commit_branch" : "commit_merge";
        postAction("/api/tasks/" + encodeURIComponent(taskId) + "/commit", csrf, params)
          .then(function (r) {
            showToast(formatActionResult(i18n, act, taskId, r.status, r.ok, r.payload));
            if (r.ok) setTimeout(function () { window.location.reload(); }, 850);
          })
          .catch(function () { showToast(i18n.messages.network); })
          .finally(function () { if (btn) btn.disabled = false; });
      });
    }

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
                if (r.ok) setTimeout(function () { window.location.reload(); }, 800);
              })
              .catch(function () { showToast(i18n.messages.network); })
              .finally(function () { btn.disabled = false; });
          };
          runWithConfirm(btn.getAttribute("data-confirm-title"), btn.getAttribute("data-confirm-text"), exec);
        });
      });
    }

    // Fallback Direct Design Feedback Dialog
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
            if (r.ok) setTimeout(function () { window.location.reload(); }, 800);
          })
          .catch(function () { showToast(i18n.messages.network); });
      });
    }
  }

  window.FugaUI = {
    el: el,
    clearNode: clearNode,
    showToast: showToast,
    getCSRF: getCSRF,
    requestJSON: requestJSON,
    renderMarkdown: renderMarkdown,
    subscribeGlobalSSE: subscribeGlobalSSE,
  };

  document.addEventListener("DOMContentLoaded", function () {
    initPairingDialog();
    startGlobalSSE();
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
