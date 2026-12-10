// Fuga console: minimal vanilla-JS SSE timeline. No build chain (go:embed served).
//
// The server emits named SSE frames (`event: <ev.Event>`), which the browser's EventSource
// never dispatches to onmessage (onmessage only fires for unnamed/`message` frames, and
// EventSource cannot wildcard-subscribe). We therefore parse the stream ourselves via
// fetch() + ReadableStream, which also lets M-C attach an Authorization header later.
(function () {
  "use strict";

  var MAX_ROWS = 500;

  function el(tag, cls, text) {
    var e = document.createElement(tag);
    if (cls) e.className = cls;
    if (text != null) e.textContent = text;
    return e;
  }

  function lookup(words, key) {
    return Object.prototype.hasOwnProperty.call(words, key) ? words[key] : "";
  }

  function label(i18n, domain, value) {
    return lookup(i18n.labels[domain], value) || value || i18n.messages.unrecorded;
  }

  function render(ev, i18n) {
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
    var reason = lookup(i18n.labels.reason, ev.reason_code);
    var diagnosis = reason || ev.summary;
    if (diagnosis) {
      line.appendChild(el("div", null, diagnosis));
    }
    if (reason && ev.summary) {
      var details = el("details");
      details.appendChild(el("summary", null, i18n.messages.rawDetails));
      details.appendChild(el("pre", null, ev.summary));
      line.appendChild(details);
    }
    return line;
  }

  function appendRow(box, ev, i18n) {
    box.appendChild(render(ev, i18n));
    while (box.childNodes.length > MAX_ROWS) {
      box.removeChild(box.firstChild);
    }
    box.scrollTop = box.scrollHeight;
  }

  // parseSSE consumes a text chunk buffer, invoking onData(jsonString, idString) per full frame.
  function makeSSEParser(onData) {
    var buf = "";
    return function (chunk) {
      buf += chunk;
      var idx;
      // Frames are separated by a blank line.
      while ((idx = buf.indexOf("\n\n")) !== -1) {
        var frame = buf.slice(0, idx);
        buf = buf.slice(idx + 2);
        var dataLines = [];
        var id = null;
        frame.split("\n").forEach(function (line) {
          if (line.indexOf("data:") === 0) {
            dataLines.push(line.slice(5).replace(/^ /, ""));
          } else if (line.indexOf("id:") === 0) {
            id = line.slice(3).replace(/^ /, "");
          }
          // `event:` and `: ping` comments are ignored; the event name lives in data JSON.
        });
        if (dataLines.length > 0) {
          onData(dataLines.join("\n"), id);
        }
      }
    };
  }

  function startTimeline(box, taskId, i18n) {
    var lastID = null;
    var abort = new AbortController();

    function connect(afterSeq) {
      var url = "/api/tasks/" + encodeURIComponent(taskId) + "/events?stream=1";
      if (afterSeq != null) url += "&after_seq=" + encodeURIComponent(afterSeq);
      fetch(url, {
        headers: { Accept: "text/event-stream" },
        signal: abort.signal,
        cache: "no-store",
      })
        .then(function (resp) {
          if (!resp.ok || !resp.body) {
            throw new Error("stream status " + resp.status);
          }
          var reader = resp.body.getReader();
          var decoder = new TextDecoder();
          var feed = makeSSEParser(function (data, id) {
            try {
              var ev = JSON.parse(data);
              appendRow(box, ev, i18n);
              if (id != null) lastID = id;
            } catch (e) {
              // ignore malformed frame
            }
          });
          function pump() {
            return reader.read().then(function (res) {
              if (res.done) {
                throw new Error("stream ended");
              }
              feed(decoder.decode(res.value, { stream: true }));
              return pump();
            });
          }
          return pump();
        })
        .catch(function () {
          // Reconnect from the last seen seq after a short backoff.
          if (abort.signal.aborted) return;
          setTimeout(function () {
            connect(lastID != null ? lastID : undefined);
          }, 2000);
        });
    }

    connect(undefined);
    window.addEventListener("beforeunload", function () { abort.abort(); });
  }

  function actionResult(i18n, action, taskId, status, ok, payload) {
    var msg = i18n.messages;
    if (!ok) {
      var code = payload && payload.code;
      var diagnosis = lookup(i18n.actionErrors, code) || lookup(i18n.http, status) || msg.failed;
      return diagnosis + "（HTTP " + status + (lookup(i18n.actionErrors, code) ? " · " + code : "") + "）";
    }
    if (!payload || payload.task_id !== taskId) return msg.invalidResponse;
    if (action === "resume" && status === 202 && payload.status === "accepted") {
      return msg.resume + " " + payload.task_id;
    }
    if (action === "ignore" && typeof payload.finding_id === "string" && payload.finding_id) {
      return msg.ignore + " " + payload.finding_id;
    }
    if (action === "export") {
      var fields = ["patch_path", "delivery_path", "task_status", "quality_status"];
      if (fields.every(function (field) { return typeof payload[field] === "string" && payload[field]; })) {
        return msg.export + "\n" + msg.patch + "：" + payload.patch_path +
          "\n" + msg.delivery + "：" + payload.delivery_path +
          "\n" + msg.taskStatus + "：" + label(i18n, "taskStatus", payload.task_status) +
          "\n" + msg.qualityStatus + "：" + label(i18n, "qualityStatus", payload.quality_status);
      }
    }
    return msg.invalidResponse;
  }

  function wireActions(container, i18n) {
    var csrf = container.getAttribute("data-csrf") || "";
    var out = document.getElementById("action-result");
    var taskId = container.getAttribute("data-task");
    function show(text) {
      out.style.display = "block";
      out.textContent = text;
    }
    var forms = container.querySelectorAll("form.action-form");
    for (var i = 0; i < forms.length; i++) {
      forms[i].addEventListener("submit", function (evt) {
        evt.preventDefault();
        var form = evt.currentTarget;
        var body = new URLSearchParams(new FormData(form));
        var headers = { "Content-Type": "application/x-www-form-urlencoded", Accept: "application/json" };
        if (csrf) headers["X-Fuga-CSRF"] = csrf;
        fetch(form.action, { method: "POST", headers: headers, body: body.toString() })
          .then(function (resp) {
            return resp.text().then(function (txt) {
              var payload = null;
              try { payload = JSON.parse(txt); } catch (_) { /* a plain HTTP error can have no JSON */ }
              show(actionResult(i18n, form.dataset.action, taskId, resp.status, resp.ok, payload));
            });
          })
          .catch(function () {
            show(i18n.messages.network);
          });
      });
    }
  }

  document.addEventListener("DOMContentLoaded", function () {
    var box = document.getElementById("timeline");
    if (!box) return;
    var i18n = JSON.parse(box.getAttribute("data-i18n"));
    startTimeline(box, box.getAttribute("data-task"), i18n);
    var actions = document.getElementById("actions");
    if (actions) {
      wireActions(actions, i18n);
    }
  });
})();
