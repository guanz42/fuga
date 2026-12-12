package provider

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"fuga/internal/config"
)

func TestDiscussionProviderIsolatedInvocation(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("ANTHROPIC_API_KEY", "test-fixture-key")
	t.Setenv("FUGA_FEISHU_APP_SECRET", "must-not-appear")
	for _, tc := range []struct {
		name, tools, extra string
		wantOK             bool
	}{
		{"structured response", `["StructuredOutput"]`, "", true},
		{"unexpected tool", `["Read"]`, "", false},
		{"error result", `[]`, `"is_error":true,`, false},
		{"failed subtype", `[]`, `"subtype":"error_max_turns",`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const prefix = `#!/bin/sh
set -eu
[ "${FUGA_FEISHU_APP_SECRET:-}" = "" ] || exit 11
[ . -ef "$HOME" ] || exit 12
[ "$ANTHROPIC_API_KEY" = test-fixture-key ] || exit 13
disabled=false
while [ "$#" -gt 0 ]; do
    if [ "$1" = --tools ]; then
        [ "$2" = "" ] || exit 14
        disabled=true
        shift
    fi
    shift
done
[ "$disabled" = true ] || exit 15
cat <<'JSON'
`
			script := prefix + `{"type":"system","subtype":"init","claude_code_version":"2.1.337","tools":` + tc.tools + `,"mcp_servers":[]}
{"type":"result",` + tc.extra + `"structured_output":{"kind":"draft"},"modelUsage":{"claude-sonnet-4-5-20250929":{}}}
JSON
`
			if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			launched := false
			got, cleared, err := RunDiscussion(context.Background(), config.DiscussionProviderConfig{CLI: "claude"},
				RunRequest{AttemptDir: t.TempDir(), Prompt: "proposal", OnStart: func(pid, pgid int) error {
					launched = pid > 0 && pgid == pid
					return nil
				}})
			if !launched || !cleared || (err == nil) != tc.wantOK {
				t.Fatalf("launched=%v cleared=%v result=%+v error=%v", launched, cleared, got, err)
			}
			if tc.wantOK && (got.Identity.ActualModel == "" || got.Usage.TokensUsed != nil) {
				t.Fatalf("metadata or usage invalid: %+v", got)
			}
		})
	}
}

func TestCodexDiscussionRestrictsHostAccessAndChecksModel(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("CODEX_HOME", t.TempDir())
	t.Setenv("OPENAI_API_KEY", "test-codex-key")
	t.Setenv("FUGA_FEISHU_APP_SECRET", "must-not-appear")
	cfg := config.DiscussionProviderConfig{CLI: "codex", Model: "gpt-6.3-astra", Effort: "high"}

	const script = `#!/bin/sh
set -eu
if [ "$1" = --version ]; then
    echo 'codex-cli 0.174.0'
    exit
fi
[ -z "${FUGA_FEISHU_APP_SECRET:-}" ] && [ "$OPENAI_API_KEY" = test-codex-key ] && [ . -ef "$HOME" ]
[ -d "$CODEX_HOME" ]
seen=" $* "
for required in " -m gpt-6.3-astra " ' -c model_reasoning_effort="high" ' " -s read-only " \
    ' -c approval_policy="never" ' " --ephemeral " " --ignore-user-config " " --ignore-rules " \
    ' -c web_search="disabled" ' " -c mcp_servers={} " " --disable shell_tool " \
    " --disable unified_exec " " --disable plugins " " --disable hooks "; do
    case "$seen" in *"$required"*) ;; *) exit 2 ;; esac
done
while [ "$#" -gt 0 ]; do
    case "$1" in
        -o) output=$2; shift ;;
        --output-schema) [ -s "$2" ]; shift ;;
    esac
    shift
done
[ "$(cat)" = proposal ]
cat >&2 <<'BANNER'
OpenAI Codex v0.174.0
--------
model: ACTUAL_MODEL
provider: openai
approval: never
sandbox: read-only
reasoning effort: high
--------
BANNER
printf '{"kind":"draft"}' > "$output"
`
	for _, model := range []string{cfg.Model, "gpt-6.2-astra"} {
		t.Run(model, func(t *testing.T) {
			body := strings.ReplaceAll(script, "ACTUAL_MODEL", model)
			if err := os.WriteFile(filepath.Join(bin, "codex"), []byte(body), 0700); err != nil {
				t.Fatal(err)
			}
			req := RunRequest{AttemptDir: t.TempDir(), Prompt: "proposal", OutputSchemaJSON: `{"type":"object"}`}
			got, cleared, err := RunDiscussion(context.Background(), cfg, req)
			wantOK := model == cfg.Model
			if !cleared || (err == nil) != wantOK {
				t.Fatalf("cleared=%v result=%+v error=%v", cleared, got, err)
			}
			if wantOK && (got.Identity.ActualModel != cfg.Model || got.OutputText != `{"kind":"draft"}`) {
				t.Fatalf("unexpected output or identity: %+v", got)
			}
		})
	}
}

func TestPiRestrictedDiscussion(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("FUGA_FEISHU_APP_SECRET", "not-for-model")
	t.Setenv("PI_CODING_AGENT_DIR", bin)
	const script = `#!/bin/sh
set -eu
if [ "$1" = "--version" ]; then echo '1.10.0'; exit; fi
[ "${FUGA_FEISHU_APP_SECRET:-}" = "" ] && [ . -ef "$HOME" ] && [ . -ef "$PI_CODING_AGENT_DIR" ] || exit 2
[ -L models.json ] || exit 3
for flag in "--provider demo" "--model route/flash" "--thinking low" "--mode json" "--no-session" "--no-tools" "--no-mcp" "--no-extensions" "--no-skills" "--no-context-files" "--no-prompt-templates" "--no-approve" "example-schema"; do
 case " $* " in *"$flag"*) ;; *) exit 4 ;; esac
done
cat <<'JSON'
{"type":"message_end","message":{"role":"system","content":"no tools"}}
{"type":"turn_end","message":{"role":"assistant","model":"route/flash","provider":"demo","stopReason":"stop","content":[{"type":"thinking"},{"type":"text","text":"ready"}],"usage":{"totalTokens":15}}}
{"type":"agent_settled","aborted":false}
JSON
`
	if err := os.WriteFile(filepath.Join(bin, "pi"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	cfg := config.DiscussionProviderConfig{CLI: "pi", Model: "demo/route/flash", Effort: "low"}
	got, cleared, err := RunDiscussion(context.Background(), cfg, RunRequest{AttemptDir: t.TempDir(), Prompt: "test", OutputSchemaJSON: "example-schema"})
	if err != nil || !cleared || got.OutputText != "ready" || got.Identity.RawModel != "route/flash" || got.Usage.TokensUsed == nil || *got.Usage.TokensUsed != 15 || got.Usage.CostUSD != nil {
		t.Fatalf("invalid Pi response %+v cleared=%t err=%v", got, cleared, err)
	}
	_, stream, _ := strings.Cut(script, "<<'JSON'\n")
	stream, _, _ = strings.Cut(stream, "\nJSON")
	for _, tc := range [][2]string{{"route/flash", "other/flash"}, {"demo", "other"}, {"thinking", "toolCall"}, {"stop\"", "length\""}, {"agent_settled", "agent_end"}, {"false", "true"}, {"message_end", "tool_execution_start"}} {
		if _, err := parsePiDiscussion([]byte(strings.Replace(stream, tc[0], tc[1], 1)), "demo", "route/flash", "1.10.0"); err == nil {
			t.Fatalf("accepted %s -> %s", tc[0], tc[1])
		}
	}
}
