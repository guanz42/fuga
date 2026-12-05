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

  function render(ev) {
    var line = el("div", "ev");
    var head = "[" + (ev.transition_seq != null ? ev.transition_seq : "?") + "] " +
      (ev.event || "") + " · " + (ev.stage || "");
    line.appendChild(el("span", "muted", ev.ts ? ev.ts + "  " : ""));
    line.appendChild(el("strong", null, head));
    if (ev.task_status) {
      line.appendChild(document.createTextNode("  task=" + ev.task_status));
    }
    if (ev.quality_status) {
      line.appendChild(document.createTextNode("  quality=" + ev.quality_status));
    }
    if (ev.summary) {
      line.appendChild(document.createTextNode("  — " + ev.summary));
    }
    return line;
  }

  function appendRow(box, ev) {
    box.appendChild(render(ev));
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

  function startTimeline(box, taskId) {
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
              appendRow(box, ev);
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

  function wireActions(container) {
    var csrf = container.getAttribute("data-csrf") || "";
    var out = document.getElementById("action-result");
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
            return resp.text().then(function (txt) { return { status: resp.status, text: txt }; });
          })
          .then(function (res) {
            if (out) {
              out.style.display = "block";
              out.textContent = "HTTP " + res.status + "\n" + res.text;
            }
          })
          .catch(function (err) {
            if (out) {
              out.style.display = "block";
              out.textContent = "Request failed: " + err;
            }
          });
      });
    }
  }

  document.addEventListener("DOMContentLoaded", function () {
    var box = document.getElementById("timeline");
    if (box) {
      startTimeline(box, box.getAttribute("data-task"));
    }
    var actions = document.getElementById("actions");
    if (actions) {
      wireActions(actions);
    }
  });
})();
