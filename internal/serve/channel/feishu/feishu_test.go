package feishu

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"fuga/internal/config"
	"fuga/internal/serve"
	"fuga/internal/serve/mobile"
	"fuga/internal/state"
)

func TestRenderCardV2BrandSemanticsAndADR007(t *testing.T) {
	// 1. Pure WAITING_USER design confirmation must use purple header (not warning orange) and schema 2.0.
	designNotif := serve.Notification{
		TaskID:             "task-design",
		TaskTitle:          "抽象移动端接入",
		RepoAlias:          "fuga",
		BaseSHA:            "1234567890abcdef",
		TransitionSeq:      4,
		Stage:              state.StageDesignReview,
		Event:              "awaiting_design_confirmation",
		TaskStatus:         state.TaskWaitingUser,
		QualityStatus:      state.QualityPending,
		IsDesignConfirm:    true,
		DesignModel:        "codex / gpt-5",
		DevModel:           "codex / gpt-5",
		ReviewModel:        "claude / sonnet",
		ConsoleEvidenceURL: "https://fuga.local/auth/handoff?t=abc",
	}
	card := RenderCardV2(mobile.BuildTaskCardDoc(designNotif, ""))
	if card["schema"] != "2.0" {
		t.Fatalf("schema = %v, want 2.0", card["schema"])
	}
	header := card["header"].(map[string]any)
	if header["template"] != "purple" {
		t.Fatalf("WAITING_USER pure decision header template = %v, want purple", header["template"])
	}
	tags := header["text_tag_list"].([]map[string]any)
	if len(tags) != 2 {
		t.Fatalf("expected dual-axis status tags, got %d", len(tags))
	}

	// 2. ACCEPTED_WITH_RISKS must render orange (NEVER green) and list ignored findings explicitly.
	riskNotif := serve.Notification{
		TaskID:             "task-risk",
		TaskTitle:          "带风险交付",
		TransitionSeq:      9,
		Stage:              "delivery",
		Event:              "task_completed",
		TaskStatus:         state.TaskCompleted,
		QualityStatus:      state.QualityAcceptedWithRisks,
		CandidateAvailable: true,
		CheckpointSHA:      "9f82c1e0",
		DiffStat:           &serve.DiffStat{Files: 4, Added: 120, Deleted: 30},
		IgnoredFindings: []state.IgnoredFinding{
			{Stage: state.StageReview, FindingID: "F-003", Reason: "已核实为误报"},
		},
	}
	riskRaw, err := MarshalCardV2(mobile.BuildTaskCardDoc(riskNotif, ""))
	if err != nil {
		t.Fatalf("MarshalCardV2 risk: %v", err)
	}
	var riskObj map[string]any
	if err := json.Unmarshal([]byte(riskRaw), &riskObj); err != nil {
		t.Fatal(err)
	}
	if riskObj["header"].(map[string]any)["template"] != "orange" {
		t.Fatalf("ACCEPTED_WITH_RISKS header must be orange, got %v", riskObj["header"].(map[string]any)["template"])
	}
	if !strings.Contains(riskRaw, "F-003") || !strings.Contains(riskRaw, "已核实为误报") || !strings.Contains(riskRaw, "+120") {
		t.Fatalf("risk delivery card missing ignored finding or diff stat: %s", riskRaw)
	}

	// 3. ADR-007: verification events must NEVER leak raw Summary output.
	verNotif := serve.Notification{
		TaskID:        "task-ver",
		TransitionSeq: 6,
		Stage:         state.StageTest,
		Event:         "verification_failed",
		TaskStatus:    state.TaskWaitingUser,
		QualityStatus: state.QualityFailed,
		ReasonCode:    state.ReasonVerificationExecutionFailed,
		Summary:       "SECRET_RAW_TEST_LOG_LINE_MUST_NOT_APPEAR",
	}
	verRaw, err := MarshalCardV2(mobile.BuildTaskCardDoc(verNotif, ""))
	if err != nil {
		t.Fatalf("MarshalCardV2 verification: %v", err)
	}
	if strings.Contains(verRaw, "SECRET_RAW_TEST_LOG_LINE_MUST_NOT_APPEAR") {
		t.Fatalf("ADR-007 violation: raw verification summary leaked into Feishu Card 2.0: %s", verRaw)
	}

	// 4. Stateless IM Portal Card renders cleanly with magic handoff link.
	portalRaw, err := MarshalCardV2(mobile.BuildPortalCardDoc("https://fuga.tailnet.ts.net/auth/handoff?t=xyz"))
	if err != nil || !strings.Contains(portalRaw, "打开 Fuga 移动工作台") || !strings.Contains(portalRaw, "/auth/handoff?t=xyz") {
		t.Fatalf("portal card render failed: err=%v raw=%s", err, portalRaw)
	}
}

func TestNewAdapterValidationAndWallClockTokenCache(t *testing.T) {
	if _, err := NewAdapter(config.ChannelConfig{ID: "fs", Type: "feishu"}); err == nil {
		t.Fatal("expected error when feishu block is nil")
	}
	t.Setenv("TEST_FS_SECRET", "s3cr3t")
	ad, err := NewAdapter(config.ChannelConfig{
		ID: "fs", Type: "feishu", Enabled: true,
		Feishu: &config.FeishuChannelConfig{AppID: "cli_123", AppSecret: "env:TEST_FS_SECRET"},
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	if ad.ID() != "fs" || ad.Platform() != "feishu" || !ad.Capabilities().InlineForm || !ad.Capabilities().NativeConfirmDialog {
		t.Fatalf("unexpected adapter metadata/capabilities: %+v", ad.Capabilities())
	}

	// Wall-clock token cache expires strictly by wall clock and supports compare-and-evict.
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	cache := newWallClockTokenCache(func() time.Time { return now })
	_ = cache.Set(context.Background(), "k1", "tok-1", time.Minute)
	if v, _ := cache.Get(context.Background(), "k1"); v != "tok-1" {
		t.Fatalf("cached token = %q", v)
	}
	cache.InvalidateToken("tok-1")
	if v, _ := cache.Get(context.Background(), "k1"); v != "" {
		t.Fatalf("expected evicted token, got %q", v)
	}
	_ = cache.Set(context.Background(), "k2", "tok-2", time.Minute)
	now = now.Add(2 * time.Minute)
	if v, _ := cache.Get(context.Background(), "k2"); v != "" {
		t.Fatalf("expected expired token, got %q", v)
	}
}
