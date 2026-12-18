// Fuga Web-Native Requirement Studio (/new) & Design Co-pilot (/tasks/<id>) — zero-build vanilla JS.
(function () {
  "use strict";

  function modeLabel(mode) {
    switch (mode) {
      case "feature_design_pause": return "先审设计稿再开发";
      case "feature_design": return "自动设计并进入开发";
      case "feature": return "跳过设计直接开发";
      case "bug": return "缺陷修复";
      default: return mode || "默认流程";
    }
  }

  function phaseBadgeText(phase) {
    switch (phase) {
      case "READY": return "草稿已就绪 · 可直接启动";
      case "ANALYZING": return "正在分析仓库与整理规格…";
      case "SETTINGS": return "请补充验证命令后启动";
      case "BLOCKED": return "分析受阻 · 可手动微调规格";
      case "CREATING": return "正在初始化隔离工作区…";
      case "CREATED": return "已启动研发任务";
      default: return "需求梳理中";
    }
  }

  function trimDraftPrefix(id) {
    return String(id || "").replace(/^disc-/, "");
  }

  // ---------- 1. Standalone Requirement Studio Page (/new) ----------
  function initStudioPage(root) {
    var UI = window.FugaUI;
    if (!UI) return;
    var csrf = root.getAttribute("data-csrf") || UI.getCSRF();
    var params = new URLSearchParams(window.location.search || "");
    var initialRepo = params.get("repo") || "";
    var sourceTask = params.get("source") || "";
    var initialDraftID = trimDraftPrefix(params.get("draft") || "");

    var repos = [];
    var selectedRepo = initialRepo;
    var activeDraft = null;
    var activeWorkflow = "design_pause";
    var pollTimer = null;
    var thinkTimer = null;
    var thinkStartSec = 0;

    var tabChat = document.getElementById("tab-mode-chat");
    var tabQuick = document.getElementById("tab-mode-quick");
    var paneChat = document.getElementById("studio-chat-pane");
    var paneQuick = document.getElementById("studio-quick-pane");
    var draftsBar = document.getElementById("studio-drafts-bar");
    var chatRepoChips = document.getElementById("chat-repo-chips");
    var chatRepoMeta = document.getElementById("chat-repo-meta");
    var quickRepoChips = document.getElementById("quick-repo-chips");
    var quickRepoInput = document.getElementById("quick-repo-input");
    var quickTestCmd = document.getElementById("quick-test-cmd");
    var msgBox = document.getElementById("studio-messages");
    var chatForm = document.getElementById("studio-chat-form");
    var chatInput = document.getElementById("studio-input");
    var sendBtn = document.getElementById("studio-send-btn");
    var forceDraftBtn = document.getElementById("studio-force-draft-btn");

    var specSheet = document.getElementById("studio-spec-sheet");
    var specPhaseBadge = document.getElementById("spec-phase-badge");
    var specTitle = document.getElementById("spec-title");
    var specSummary = document.getElementById("spec-summary-body");
    var specEditToggle = document.getElementById("spec-edit-toggle");
    var specEditForm = document.getElementById("spec-edit-form");
    var specEditCancel = document.getElementById("spec-edit-cancel");
    var specDiscardBtn = document.getElementById("spec-discard-btn");
    var specBaselineHint = document.getElementById("spec-baseline-hint");
    var specConfirmBtn = document.getElementById("spec-confirm-btn");

    function switchMode(mode) {
      var isChat = mode === "chat";
      tabChat.classList.toggle("active", isChat);
      tabQuick.classList.toggle("active", !isChat);
      paneChat.style.display = isChat ? "" : "none";
      paneQuick.style.display = isChat ? "none" : "";
    }

    tabChat.addEventListener("click", function () { switchMode("chat"); });
    tabQuick.addEventListener("click", function () { switchMode("quick"); });

    function findRepo(alias) {
      for (var i = 0; i < repos.length; i++) {
        if (repos[i].alias === alias) return repos[i];
      }
      return null;
    }

    function selectRepo(alias) {
      selectedRepo = alias;
      try { localStorage.setItem("fuga_last_repo", alias); } catch (_) {}
      if (quickRepoInput) quickRepoInput.value = alias;
      var info = findRepo(alias);
      if (chatRepoMeta) {
        if (info) {
          chatRepoMeta.textContent =
            "当前分支：" + (info.branch || "HEAD") +
            " · 默认验证：" + (info.default_test_cmd || "未探测到（可在草稿中指定）") +
            (sourceTask ? " · 承接任务 " + sourceTask : "");
        } else {
          chatRepoMeta.textContent = "";
        }
      }
      if (quickTestCmd && info && !quickTestCmd.dataset.userEdited) {
        quickTestCmd.value = info.default_test_cmd || "";
      }
      renderRepoChips();
    }

    if (quickTestCmd) {
      quickTestCmd.addEventListener("input", function () { quickTestCmd.dataset.userEdited = "1"; });
    }

    function renderRepoChips() {
      [chatRepoChips, quickRepoChips].forEach(function (holder) {
        if (!holder) return;
        UI.clearNode(holder);
        if (repos.length === 0) {
          holder.appendChild(UI.el("span", "corrupt", "全局配置 ~/.fuga/config.json 尚未配置 remote.allowed_repos。"));
          return;
        }
        repos.forEach(function (r) {
          var btn = UI.el("button", "repo-chip" + (r.alias === selectedRepo ? " active" : ""), r.alias);
          btn.type = "button";
          var lockedToDraft = holder === chatRepoChips && activeDraft && activeDraft.id;
          if (lockedToDraft && r.alias !== activeDraft.repo_alias) {
            btn.disabled = true;
            btn.title = "当前草稿已绑定仓库 " + activeDraft.repo_alias + "，如需切换请新建草稿";
          }
          btn.addEventListener("click", function () { selectRepo(r.alias); });
          holder.appendChild(btn);
        });
      });
    }

    function renderDraftsBar(list) {
      if (!draftsBar) return;
      var openList = (list || []).filter(function (d) { return d.phase !== "CREATED" && d.phase !== "CANCELLED"; });
      if (openList.length === 0) {
        draftsBar.style.display = "none";
        return;
      }
      draftsBar.style.display = "flex";
      UI.clearNode(draftsBar);
      draftsBar.appendChild(UI.el("span", "muted", "草稿："));
      var freshBtn = UI.el("button", "btn btn-sm" + (!activeDraft ? " btn-primary" : ""), "＋ 新对话");
      freshBtn.type = "button";
      freshBtn.addEventListener("click", function () {
        activeDraft = null;
        if (history && history.replaceState) history.replaceState(null, "", "/new");
        renderActiveDraft();
        renderRepoChips();
        renderDraftsBar(openList);
      });
      draftsBar.appendChild(freshBtn);

      openList.forEach(function (d) {
        var title = (d.current && d.current.draft && d.current.draft.title) || (d.repo_alias + " #" + d.id.slice(0, 6));
        var isCur = activeDraft && activeDraft.id === d.id;
        var b = UI.el("button", "btn btn-sm" + (isCur ? " btn-primary" : ""), title);
        b.type = "button";
        b.addEventListener("click", function () { loadDraft(d.id); });
        draftsBar.appendChild(b);
      });
    }

    function stopTimers() {
      clearInterval(pollTimer);
      pollTimer = null;
      clearInterval(thinkTimer);
      thinkTimer = null;
    }

    function ensurePollingWhileBusy(draft) {
      stopTimers();
      if (!draft) return;
      var busy = draft.display_phase === "ANALYZING" || draft.display_phase === "CREATING";
      if (!busy) return;
      thinkStartSec = 0;
      thinkTimer = setInterval(function () {
        thinkStartSec++;
        var elLabel = document.getElementById("studio-thinking-timer");
        if (elLabel) elLabel.textContent = "正在检索仓库并整理需求规格 · " + thinkStartSec + "s…";
      }, 1000);
      pollTimer = setInterval(function () {
        if (activeDraft && activeDraft.id === draft.id) {
          loadDraft(draft.id, true);
        }
      }, 2200);
    }

    function sendTurn(text, forceDraft) {
      var trimmed = String(text || "").trim();
      if (!trimmed && !forceDraft) return;
      if (!selectedRepo) {
        UI.showToast("请先选择目标仓库");
        return;
      }
      sendBtn.disabled = true;
      forceDraftBtn.disabled = true;

      var req;
      if (!activeDraft || !activeDraft.id) {
        req = UI.requestJSON("POST", "/api/discussions", csrf, {
          repo_alias: selectedRepo,
          initial_text: trimmed || "请基于推荐方案生成需求草稿",
          source_task: sourceTask,
        });
      } else {
        req = UI.requestJSON("POST", "/api/discussions/" + encodeURIComponent(activeDraft.id) + "/messages", csrf, {
          text: trimmed || "请直接按推荐项收敛并生成可执行需求草稿",
          draft_requested: !!forceDraft,
        });
      }

      req
        .then(function (r) {
          if (!r.ok || !r.payload) {
            UI.showToast((r.payload && r.payload.error) || "发送失败，请检查讨论服务配置");
            return;
          }
          chatInput.value = "";
          activeDraft = r.payload;
          if (history && history.replaceState) {
            history.replaceState(null, "", "/new?draft=" + encodeURIComponent(activeDraft.id));
          }
          renderActiveDraft();
          refreshDraftsList();
        })
        .catch(function () { UI.showToast("网络请求失败，请重试"); })
        .finally(function () {
          sendBtn.disabled = false;
          forceDraftBtn.disabled = false;
        });
    }

    function renderActiveDraft() {
      UI.clearNode(msgBox);
      if (!activeDraft) {
        var welcome = UI.el("div", "studio-welcome");
        welcome.appendChild(UI.el("div", "welcome-title", "把模糊想法交给需求声部"));
        welcome.appendChild(UI.el("p", "muted", "用自然语言描述你想解决的问题、期望行为或报错现象。Agent 将只读检索仓库文档与代码结构，仅在关键分歧处提供带推荐项的选项，自动生成可执行规格卡。"));
        msgBox.appendChild(welcome);
        specSheet.style.display = "none";
        forceDraftBtn.style.display = "none";
        stopTimers();
        return;
      }

      if (activeDraft.phase === "CREATED" || activeDraft.task_id) {
        var targetID = activeDraft.task_id || activeDraft.lifecycle_task_id || ("disc-" + activeDraft.id);
        window.location.href = "/tasks/" + encodeURIComponent(targetID);
        return;
      }

      if (activeDraft.repo_alias && activeDraft.repo_alias !== selectedRepo) {
        selectRepo(activeDraft.repo_alias);
      }
      renderRepoChips();

      var turns = activeDraft.turns || [];
      var hasOpenQuestions = false;
      turns.forEach(function (t, idx) {
        var isLast = idx === turns.length - 1;
        var bubble = UI.el("div", "chat-bubble " + (t.role === "user" ? "chat-user" : "chat-assistant"));
        if (t.role === "user") {
          bubble.textContent = t.text;
        } else {
          var md = UI.el("div", "md-prose");
          UI.renderMarkdown(md, t.text, null);
          bubble.appendChild(md);

          if (t.evidence && t.evidence.length > 0) {
            var evRow = UI.el("div", "badges");
            evRow.style.marginTop = "6px";
            t.evidence.forEach(function (e) {
              var loc = e.path + (e.start > 0 ? ":" + e.start + (e.end > e.start ? "-" + e.end : "") : "");
              var tag = UI.el("span", "repo-tag mono", "参考 " + loc);
              evRow.appendChild(tag);
            });
            bubble.appendChild(evRow);
          }

          if (t.questions && t.questions.length > 0) {
            if (isLast) hasOpenQuestions = true;
            t.questions.forEach(function (q, qIdx) {
              var qBox = UI.el("div", "q-box");
              qBox.appendChild(UI.el("div", "q-title", (qIdx + 1) + ". " + q.text));
              if (q.reason) {
                var rText = UI.el("div", "muted", "建议依据：" + q.reason);
                rText.style.fontSize = "0.78rem";
                rText.style.marginBottom = "6px";
                qBox.appendChild(rText);
              }
              var optsWrap = UI.el("div", "q-options");
              var opts = (q.options || []).slice();
              if (q.recommendation && opts.indexOf(q.recommendation) === -1) {
                opts.unshift(q.recommendation);
              }
              opts.forEach(function (opt) {
                var isRec = q.recommendation && opt === q.recommendation;
                var chip = UI.el("button", "q-chip" + (isRec ? " recommended" : ""), (isRec ? "★ 推荐：" : "") + opt);
                chip.type = "button";
                chip.addEventListener("click", function () {
                  if (t.questions.length === 1 && !chatInput.value.trim()) {
                    sendTurn("针对「" + q.text + "」，选择：" + opt, false);
                  } else {
                    var prefix = chatInput.value.trim() ? chatInput.value.trim() + "\n" : "";
                    chatInput.value = prefix + "- " + q.text + " → " + opt;
                    chatInput.focus();
                  }
                });
                optsWrap.appendChild(chip);
              });
              qBox.appendChild(optsWrap);
              bubble.appendChild(qBox);
            });
          }
        }
        msgBox.appendChild(bubble);
      });

      if (activeDraft.display_phase === "ANALYZING" || activeDraft.display_phase === "CREATING") {
        var think = UI.el("div", "pulse-strip");
        think.appendChild(UI.el("span", "pulse-dot"));
        var lbl = UI.el("span", null, activeDraft.display_phase === "CREATING" ? "正在创建隔离 Git Worktree 并启动任务…" : "正在检索仓库并整理需求规格…");
        lbl.id = "studio-thinking-timer";
        think.appendChild(lbl);
        msgBox.appendChild(think);
      }

      if (activeDraft.status) {
        var stNote = UI.el("div", "muted", activeDraft.status);
        stNote.style.fontSize = "0.8rem";
        msgBox.appendChild(stNote);
      }

      msgBox.scrollTop = msgBox.scrollHeight;
      forceDraftBtn.style.display = (turns.length > 0 && (hasOpenQuestions || !activeDraft.current)) ? "" : "none";

      // Populate Spec Sheet
      specSheet.style.display = "";
      specPhaseBadge.textContent = phaseBadgeText(activeDraft.display_phase);
      var curDraft = activeDraft.current && activeDraft.current.draft;
      var base = activeDraft.baseline || {};
      specTitle.textContent = (curDraft && curDraft.title) || (activeDraft.repo_alias + " 需求草稿");

      UI.clearNode(specSummary);
      if (curDraft) {
        specSummary.appendChild(UI.el("div", null, "流程模式：" + modeLabel(base.mode || curDraft.mode)));
        specSummary.appendChild(UI.el("div", null, "核心目标：" + curDraft.goal));
        if (curDraft.scope && curDraft.scope.length > 0) {
          specSummary.appendChild(UI.el("div", "muted", "涉及范围：" + curDraft.scope.join("；")));
        }
        if (curDraft.acceptance && curDraft.acceptance.length > 0) {
          specSummary.appendChild(UI.el("div", "muted", "验收标准：" + curDraft.acceptance.join("；")));
        }
      } else {
        specSummary.appendChild(UI.el("div", "muted", "尚未生成结构化草稿。可继续对话补充，或点击右上角「微调规格」直接手写规格后启动。"));
      }

      specBaselineHint.textContent =
        "仓库 " + activeDraft.repo_alias +
        " @ " + (base.ref || "HEAD") +
        (base.sha ? " (" + base.sha.slice(0, 8) + ")" : "") +
        " · 验证：" + (base.command || "待填写");

      specConfirmBtn.disabled = !activeDraft.confirmable;
      ensurePollingWhileBusy(activeDraft);
    }

    function populateSpecEditForm() {
      if (!activeDraft || !specEditForm) return;
      var cur = (activeDraft.current && activeDraft.current.draft) || {};
      var base = activeDraft.baseline || {};
      specEditForm.elements.title.value = cur.title || "";
      specEditForm.elements.mode.value = base.mode || cur.mode || "feature_design_pause";
      specEditForm.elements.ref.value = base.ref || "HEAD";
      specEditForm.elements.command.value = base.command || "";
      specEditForm.elements.goal.value = cur.goal || "";
      specEditForm.elements.scope.value = (cur.scope || []).join("\n");
      specEditForm.elements.acceptance.value = (cur.acceptance || []).join("\n");
    }

    specEditToggle.addEventListener("click", function () {
      var open = specEditForm.style.display === "none";
      if (open) populateSpecEditForm();
      specEditForm.style.display = open ? "flex" : "none";
    });
    specEditCancel.addEventListener("click", function () {
      specEditForm.style.display = "none";
    });

    specEditForm.addEventListener("submit", function (evt) {
      evt.preventDefault();
      if (!activeDraft) return;
      var splitLines = function (v) {
        return String(v || "").split("\n").map(function (s) { return s.trim(); }).filter(Boolean);
      };
      var modeVal = specEditForm.elements.mode.value;
      var refVal = specEditForm.elements.ref.value.trim() || "HEAD";
      var cmdVal = specEditForm.elements.command.value.trim();
      var patch = {
        mode: modeVal,
        ref: refVal,
        command: cmdVal,
        draft: {
          title: specEditForm.elements.title.value.trim(),
          mode: modeVal,
          goal: specEditForm.elements.goal.value.trim(),
          scope: splitLines(specEditForm.elements.scope.value),
          acceptance: splitLines(specEditForm.elements.acceptance.value),
        },
      };
      UI.requestJSON("PATCH", "/api/discussions/" + encodeURIComponent(activeDraft.id), csrf, patch)
        .then(function (r) {
          if (!r.ok || !r.payload) {
            UI.showToast((r.payload && r.payload.error) || "保存规格失败，请检查必填字段");
            return;
          }
          specEditForm.style.display = "none";
          activeDraft = r.payload;
          renderActiveDraft();
          UI.showToast("草稿规格已保存");
        })
        .catch(function () { UI.showToast("网络请求失败"); });
    });

    specDiscardBtn.addEventListener("click", function () {
      if (!activeDraft) return;
      UI.requestJSON("DELETE", "/api/discussions/" + encodeURIComponent(activeDraft.id), csrf)
        .then(function () {
          activeDraft = null;
          if (history && history.replaceState) history.replaceState(null, "", "/new");
          renderActiveDraft();
          renderRepoChips();
          refreshDraftsList();
          UI.showToast("已丢弃草稿");
        });
    });

    specConfirmBtn.addEventListener("click", function () {
      if (!activeDraft || !activeDraft.current) return;
      specConfirmBtn.disabled = true;
      UI.requestJSON("POST", "/api/discussions/" + encodeURIComponent(activeDraft.id) + "/confirm", csrf, {
        digest: activeDraft.current.digest || "",
      })
        .then(function (r) {
          if (!r.ok || !r.payload) {
            UI.showToast((r.payload && r.payload.error) || "启动任务失败，请刷新草稿核对基线");
            specConfirmBtn.disabled = false;
            return;
          }
          var targetID = r.payload.task_id || r.payload.lifecycle_task_id || ("disc-" + activeDraft.id);
          UI.showToast("已确认需求，正在进入任务指挥室…");
          setTimeout(function () {
            window.location.href = "/tasks/" + encodeURIComponent(targetID);
          }, 450);
        })
        .catch(function () {
          specConfirmBtn.disabled = false;
          UI.showToast("网络请求失败");
        });
    });

    chatForm.addEventListener("submit", function (evt) {
      evt.preventDefault();
      sendTurn(chatInput.value, false);
    });
    forceDraftBtn.addEventListener("click", function () {
      sendTurn(chatInput.value, true);
    });

    function loadDraft(id, silent) {
      UI.requestJSON("GET", "/api/discussions/" + encodeURIComponent(trimDraftPrefix(id)), csrf)
        .then(function (r) {
          if (!r.ok || !r.payload) {
            if (!silent) UI.showToast("草稿不存在或已过期");
            return;
          }
          activeDraft = r.payload;
          renderActiveDraft();
        });
    }

    function refreshDraftsList() {
      UI.requestJSON("GET", "/api/discussions", csrf)
        .then(function (r) {
          if (r.ok && Array.isArray(r.payload)) renderDraftsBar(r.payload);
        });
    }

    // Wire 10-second Quick Direct Launch form
    var wfCards = document.getElementById("quick-workflow-cards");
    if (wfCards) {
      wfCards.querySelectorAll(".wf-card").forEach(function (card) {
        card.addEventListener("click", function () {
          activeWorkflow = card.getAttribute("data-wf");
          wfCards.querySelectorAll(".wf-card").forEach(function (c) { c.classList.remove("active"); });
          card.classList.add("active");
        });
      });
    }

    var quickForm = document.getElementById("quick-launch-form");
    var quickSubmit = document.getElementById("quick-submit-btn");
    if (quickForm) {
      quickForm.addEventListener("submit", function (evt) {
        evt.preventDefault();
        if (!selectedRepo) {
          UI.showToast("请先选择目标仓库");
          return;
        }
        var fd = new FormData(quickForm);
        var tpl = "feature";
        var enableDesign = true;
        var pauseAfterDesign = true;
        if (activeWorkflow === "design_auto") {
          enableDesign = true; pauseAfterDesign = false;
        } else if (activeWorkflow === "direct_feature") {
          enableDesign = false; pauseAfterDesign = false;
        } else if (activeWorkflow === "bug") {
          tpl = "bug"; enableDesign = false; pauseAfterDesign = false;
        }
        quickSubmit.disabled = true;
        UI.requestJSON("POST", "/api/tasks", csrf, {
          repo_alias: selectedRepo,
          title: String(fd.get("title") || "").trim(),
          goal: String(fd.get("goal") || "").trim(),
          base_ref: String(fd.get("base_ref") || "").trim(),
          test_cmd: String(fd.get("test_cmd") || "").trim(),
          template: tpl,
          enable_design: enableDesign,
          pause_after_design: pauseAfterDesign,
        })
          .then(function (r) {
            if (!r.ok || !r.payload || !r.payload.task_id) {
              UI.showToast((r.payload && r.payload.error) || "创建任务失败");
              quickSubmit.disabled = false;
              return;
            }
            UI.showToast("隔离工作区已创建，正在跳转…");
            window.location.href = "/tasks/" + encodeURIComponent(r.payload.task_id);
          })
          .catch(function () {
            quickSubmit.disabled = false;
            UI.showToast("网络请求失败");
          });
      });
    }

    // Bootstrap repos & discussion state
    UI.requestJSON("GET", "/api/bootstrap", csrf).then(function (r) {
      if (r.ok && r.payload) {
        repos = r.payload.repos || [];
        if (!r.payload.discussion_enabled) {
          switchMode("quick");
          tabChat.disabled = true;
          tabChat.title = "全局配置已关闭讨论模式";
        }
        var savedRepo = "";
        try { savedRepo = localStorage.getItem("fuga_last_repo") || ""; } catch (_) {}
        var pick = initialRepo || savedRepo || (repos[0] && repos[0].alias) || "";
        if (pick && findRepo(pick)) selectRepo(pick);
        else if (repos[0]) selectRepo(repos[0].alias);
        else renderRepoChips();
      }
      if (initialDraftID) loadDraft(initialDraftID);
      refreshDraftsList();
    });

    UI.subscribeGlobalSSE(function (gev) {
      if (gev.kind === "studio_updated" && activeDraft && gev.discussion_id === activeDraft.id) {
        loadDraft(activeDraft.id, true);
      }
    });
  }

  // ---------- 2. Pre-Engine Draft Mount (/tasks/disc-<id>) ----------
  function initEmbeddedDraftBridge(mount) {
    var UI = window.FugaUI;
    if (!UI) return;
    var rawID = mount.getAttribute("data-draft-id") || "";
    var csrf = mount.getAttribute("data-csrf") || UI.getCSRF();
    var id = trimDraftPrefix(rawID);

    function check() {
      UI.requestJSON("GET", "/api/discussions/" + encodeURIComponent(id), csrf).then(function (r) {
        if (!r.ok || !r.payload) return;
        var d = r.payload;
        if (d.phase === "CREATED") {
          window.location.reload();
          return;
        }
        UI.clearNode(mount);
        var card = UI.el("div", "card accent-card-awaiting");
        card.appendChild(UI.el("h3", null, phaseBadgeText(d.display_phase)));
        if (d.current && d.current.draft) {
          card.appendChild(UI.el("p", null, "目标：" + d.current.draft.goal));
        } else {
          card.appendChild(UI.el("p", "muted", "该需求草稿尚未确认启动，点击下方按钮在需求工作台中继续对话或一键启动。"));
        }
        var actions = UI.el("div", "dialog-actions");
        var openLink = UI.el("a", "btn btn-primary", "进入需求工作台继续处理 →");
        openLink.href = "/new?draft=" + encodeURIComponent(d.id);
        actions.appendChild(openLink);
        card.appendChild(actions);
        mount.appendChild(card);
      });
    }

    check();
    var timer = setInterval(check, 2000);
    window.addEventListener("beforeunload", function () { clearInterval(timer); });
  }

  // ---------- 3. Design Co-pilot (/tasks/<id> during Design Pause) ----------
  function initDesignCopilot(card) {
    var UI = window.FugaUI;
    if (!UI) return;
    var taskId = card.getAttribute("data-task");
    var csrf = card.getAttribute("data-csrf") || UI.getCSRF();

    var quotaBadge = document.getElementById("copilot-quota-badge");
    var turnsBox = document.getElementById("copilot-turns");
    var askForm = document.getElementById("copilot-ask-form");
    var qInput = document.getElementById("copilot-question-input");
    var askBtn = document.getElementById("copilot-ask-btn");
    var autoStageChk = document.getElementById("copilot-autostage");
    var notesList = document.getElementById("copilot-notes-list");
    var manualInput = document.getElementById("copilot-manual-note");
    var addNoteBtn = document.getElementById("copilot-add-note-btn");
    var submitBtn = document.getElementById("copilot-submit-notes-btn");

    var session = null;
    var pollTimer = null;

    function saveNotes(nextNotes) {
      UI.requestJSON("PUT", "/api/tasks/" + encodeURIComponent(taskId) + "/design-copilot", csrf, {
        notes: nextNotes,
      }).then(function (r) {
        if (r.ok && r.payload) {
          session = r.payload;
          render();
        } else {
          UI.showToast((r.payload && r.payload.error) || "更新修改清单失败");
        }
      });
    }

    function render() {
      if (!session) return;
      if (quotaBadge) {
        quotaBadge.textContent = "问答 " + (session.calls || 0) + "/" + (session.max_calls || 0);
      }

      UI.clearNode(turnsBox);
      (session.turns || []).forEach(function (t) {
        var item = UI.el("div", "copilot-turn");
        item.appendChild(UI.el("div", "copilot-q", "问：" + t.question));
        var ans = UI.el("div", "md-prose");
        UI.renderMarkdown(ans, t.reply, null);
        item.appendChild(ans);

        if (t.suggested_note) {
          var already = (session.notes || []).indexOf(t.suggested_note) !== -1;
          var noteRow = UI.el("div", "badges");
          noteRow.style.marginTop = "6px";
          var btn = UI.el("button", "btn btn-sm", already ? "✓ 已在修改清单中" : "＋ 加入清单：" + t.suggested_note.slice(0, 28) + (t.suggested_note.length > 28 ? "…" : ""));
          btn.type = "button";
          btn.disabled = already;
          btn.addEventListener("click", function () {
            var next = (session.notes || []).concat([t.suggested_note]);
            saveNotes(next);
          });
          noteRow.appendChild(btn);
          item.appendChild(noteRow);
        }
        turnsBox.appendChild(item);
      });

      if (session.analyzing || session.pending_question) {
        var p = UI.el("div", "pulse-strip");
        p.appendChild(UI.el("span", "pulse-dot"));
        p.appendChild(UI.el("span", null, "设计副驾驶正在结合 design.md 思考：" + (session.pending_question || "")));
        turnsBox.appendChild(p);
      }
      if (session.status) {
        turnsBox.appendChild(UI.el("div", "muted", session.status));
      }
      turnsBox.scrollTop = turnsBox.scrollHeight;

      UI.clearNode(notesList);
      var notes = session.notes || [];
      if (notes.length === 0) {
        notesList.appendChild(UI.el("div", "muted", "当前清单为空（可直接通过追问自动提取，或在下方手动添加）。"));
      } else {
        notes.forEach(function (n, idx) {
          var row = UI.el("div", "copilot-note-item");
          row.appendChild(UI.el("span", null, (idx + 1) + ". " + n));
          var del = UI.el("button", "btn btn-sm", "移除");
          del.type = "button";
          del.addEventListener("click", function () {
            var next = notes.filter(function (_, i) { return i !== idx; });
            saveNotes(next);
          });
          row.appendChild(del);
          notesList.appendChild(row);
        });
      }

      askBtn.disabled = !!session.analyzing;
      submitBtn.disabled = notes.length === 0 || !!session.analyzing;

      clearInterval(pollTimer);
      pollTimer = null;
      if (session.analyzing) {
        pollTimer = setInterval(fetchSession, 2000);
      }
    }

    function fetchSession() {
      UI.requestJSON("GET", "/api/tasks/" + encodeURIComponent(taskId) + "/design-copilot", csrf)
        .then(function (r) {
          if (r.status === 501) {
            card.style.display = "none";
            return;
          }
          if (r.ok && r.payload) {
            session = r.payload;
            render();
          }
        });
    }

    askForm.addEventListener("submit", function (evt) {
      evt.preventDefault();
      var q = qInput.value.trim();
      if (!q) return;
      askBtn.disabled = true;
      UI.requestJSON("POST", "/api/tasks/" + encodeURIComponent(taskId) + "/design-copilot", csrf, {
        question: q,
        auto_stage: !!(autoStageChk && autoStageChk.checked),
      })
        .then(function (r) {
          if (!r.ok || !r.payload) {
            UI.showToast((r.payload && r.payload.error) || "提问失败");
            askBtn.disabled = false;
            return;
          }
          qInput.value = "";
          session = r.payload;
          render();
        })
        .catch(function () {
          askBtn.disabled = false;
          UI.showToast("网络请求失败");
        });
    });

    addNoteBtn.addEventListener("click", function () {
      var val = manualInput.value.trim();
      if (!val) return;
      manualInput.value = "";
      var next = ((session && session.notes) || []).concat([val]);
      saveNotes(next);
    });

    submitBtn.addEventListener("click", function () {
      submitBtn.disabled = true;
      UI.requestJSON("POST", "/api/tasks/" + encodeURIComponent(taskId) + "/design-copilot/submit", csrf, {})
        .then(function (r) {
          if (!r.ok) {
            UI.showToast((r.payload && r.payload.error) || "提交修改清单失败");
            submitBtn.disabled = false;
            return;
          }
          UI.showToast("已将修改清单写入 decision.md 并启动重新设计…");
          setTimeout(function () { window.location.reload(); }, 750);
        })
        .catch(function () {
          submitBtn.disabled = false;
          UI.showToast("网络请求失败");
        });
    });

    fetchSession();
    UI.subscribeGlobalSSE(function (gev) {
      if (gev.kind === "copilot_updated" && gev.task_id === taskId) {
        fetchSession();
      }
    });
  }

  document.addEventListener("DOMContentLoaded", function () {
    var studioPage = document.getElementById("studio-page");
    if (studioPage) initStudioPage(studioPage);

    var embeddedMount = document.getElementById("embedded-studio-mount");
    if (embeddedMount) initEmbeddedDraftBridge(embeddedMount);

    var copilotCard = document.getElementById("design-copilot-card");
    if (copilotCard) initDesignCopilot(copilotCard);
  });
})();
