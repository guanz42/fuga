// Package presentation supplies Simplified Chinese labels for human-facing output.
package presentation

import (
	"maps"

	"fuga/internal/state"
	"fuga/internal/validator"
)

var taskStatusLabels = map[string]string{
	state.TaskRunning:     "运行中",
	state.TaskWaitingUser: "等待人工处理",
	state.TaskCompleted:   "已完成",
	state.TaskFailed:      "任务失败",
}

func TaskStatusLabel(value string) string { return label(taskStatusLabels, value) }

var qualityStatusLabels = map[string]string{
	state.QualityPending:           "待验证",
	state.QualityPassed:            "已通过",
	state.QualityAcceptedWithRisks: "已接受风险",
	state.QualityFailed:            "质量未通过",
}

func QualityStatusLabel(value string) string { return label(qualityStatusLabels, value) }

var processStateLabels = map[string]string{
	state.ProcessIdle:      "空闲",
	state.ProcessLaunching: "正在启动",
	state.ProcessRunning:   "运行中",
	state.ProcessUnknown:   "状态未知",
}

func ProcessStateLabel(value string) string { return label(processStateLabels, value) }

var discussionPhases = map[string]string{
	"DISCUSSING": "讨论中", "ANALYZING": "正在整理", "READY": "待确认需求", "PAUSED": "已暂存",
	"CREATING": "正在启动", "CREATED": "已确认", "UNCERTAIN": "待核对", "BLOCKED": "需处理", "SETTINGS": "待补执行设置",
}

func DiscussionPhaseLabel(value string) string { return label(discussionPhases, value) }

var stageLabels = map[string]string{
	state.StageDiscussion:   "需求讨论",
	state.StageDesign:       "设计",
	state.StageDesignReview: "设计评审",
	state.StageDev:          "开发",
	state.StageReview:       "代码评审",
	state.StageTest:         "工程验证",
	"probe":                 "模型探测",
	"probe-design":          "设计模型探测",
	"probe-design-review":   "设计评审模型探测",
	"probe-dev":             "开发模型探测",
	"probe-review":          "评审模型探测",
	"patch":                 "补丁",
	"delivery":              "交付",
}

func StageLabel(value string) string { return label(stageLabels, value) }

var stageResultLabels = map[string]string{
	state.StageResultPassed:   "通过",
	state.StageResultNeedsFix: "需修订",
	state.StageResultBlocked:  "受阻",
	state.StageResultFailed:   "失败",
}

func StageResultLabel(value string) string { return label(stageResultLabels, value) }

var severityLabels = map[string]string{
	validator.SeverityCritical: "严重",
	validator.SeverityHigh:     "高",
	validator.SeverityMedium:   "中",
	validator.SeverityLow:      "低",
}

func SeverityLabel(value string) string { return label(severityLabels, value) }

var dispositionLabels = map[string]string{
	validator.StatusOpen:     "待处理",
	validator.StatusFixed:    "已修复",
	validator.StatusRejected: "已驳回",
	validator.StatusIgnored:  "已忽略",
}

func DispositionLabel(value string) string { return label(dispositionLabels, value) }

var eventLabels = map[string]string{
	"stage_started":                "阶段开始",
	"task_initialized":             "任务初始化",
	"models_admitted":              "模型准入",
	"models_rebound":               "模型重绑",
	"admission_rejected":           "准入被拒绝",
	"rebind_rejected":              "重绑被拒绝",
	"budget_exhausted":             "调用预算耗尽",
	"revision_exhausted":           "修订次数耗尽",
	"process_unknown":              "进程状态未知",
	"pre_context_saved":            "前置上下文",
	"hook_blocked":                 "阶段前置检查受阻",
	"manual_code_checkpoint":       "人工修改检查点",
	"resume_started":               "开始恢复",
	"process_cleared_after_reboot": "清除旧进程记录",
	"process_exit_verified":        "核实进程退出",
	"model_identity_violation":     "模型身份校验失败",
	"awaiting_design_confirmation": "等待设计确认",
	"tamper_detected":              "检测到内容变更",
	"stage_needs_fix":              "阶段需修订",
	"checkpoint_failed":            "检查点创建失败",
	"workspace_dirty":              "工作区不一致",
	"verification_tamper":          "验证修改工作区",
	"patch_verify_failed":          "补丁校验失败",
	"task_completed":               "任务完成",
	"task_waiting":                 "任务暂停",
	"finding_ignored":              "已忽略评审问题",
	"candidate_exported":           "候选已导出",
	"stage_failed":                 "阶段失败",
	"stage_blocked":                "阶段受阻",
	"stage_completed":              "阶段完成",
	"validation_failed":            "报告校验失败",
	"verification_failed":          "验证失败",
	"probe_failed":                 "模型探测失败",
	"state_reconciled":             "状态事件补记",
	"card_action":                  "卡片操作",
	"task_cancelled":               "任务已中止",
	"local_committed":              "已本地合并提交",
	"branch_committed":             "已创建本地分支",
	"human_steered":                "人工指导修复",
}

func EventLabel(value string) string { return label(eventLabels, value) }

var reasonLabels = map[string]string{
	state.ReasonTaskInitialized:                   "任务已初始化。",
	state.ReasonModelsAdmitted:                    "开发和评审模型已通过准入检查。",
	state.ReasonModelsRebound:                     "已按当前配置重新探测并绑定开发和评审模型。",
	state.ReasonModelIdentityUnknown:              "无法从可信元数据确认模型身份。请检查模型配置和探测日志。",
	state.ReasonModelsNotDistinct:                 "开发和评审使用了同一个模型。请配置不同的底层模型。",
	state.ReasonBudgetExhausted:                   "已达到模型调用预算上限。请查看任务用量和预算配置。",
	state.ReasonRevisionExhausted:                 "已达到修订上限。请查看当前评审报告。",
	state.ReasonProcessUnknown:                    "无法确认子进程组已退出。请查看进程状态和尝试日志。",
	state.ReasonProbeFailed:                       "后端探测失败。请查看探测日志。",
	state.ReasonProbePassed:                       "后端探测已完成。",
	state.ReasonProbeRejected:                     "后端未通过准入探测。请核对后端版本、角色和权限配置。",
	state.ReasonPreContextSaved:                   "已保存前置上下文。",
	state.ReasonHookBlocked:                       "前置检查阻止了任务继续。请查看钩子日志。",
	state.ReasonManualCheckpoint:                  "已为人工修改创建检查点。",
	state.ReasonResumeStarted:                     "开始从当前阶段恢复任务。",
	state.ReasonProcessClearedAfterReboot:         "已确认系统重启并清除旧进程记录。",
	state.ReasonProcessExitVerified:               "已确认原来的子进程组已退出。",
	state.ReasonStageExecutionFailed:              "当前阶段执行失败。请查看本次尝试的日志。",
	state.ReasonModelIdentityViolation:            "执行时的模型身份不符合准入结果。请查看本次尝试的日志。",
	state.ReasonDesignWorkspaceChanged:            "设计阶段修改了工作区。请查看本次尝试保留的差异。",
	state.ReasonDesignOutputEmpty:                 "设计稿为空。请查看本次设计尝试的输出。",
	state.ReasonDesignSaved:                       "已保存设计稿。",
	state.ReasonReviewPassed:                      "当前评审已通过。",
	state.ReasonDesignConfirmationRequired:        "设计评审已通过。任务按 --pause-after-design 暂停，等待确认。",
	state.ReasonReviewWorkspaceChanged:            "评审期间检测到受保护内容发生变化。请查看本次评审的日志和差异。",
	state.ReasonReviewValidationFailed:            "评审报告校验失败。请查看本次尝试的报告和日志。",
	state.ReasonReviewerModelMismatch:             "评审报告声明的模型与准入绑定不符。请查看本次评审报告。",
	state.ReasonReviewNeedsFix:                    "评审发现待处理的阻塞问题。请查看当前评审报告。",
	state.ReasonReviewRevisionLimitReached:        "仍有阻塞问题，且已达到修订上限。请查看当前评审报告。",
	state.ReasonCheckpointFailed:                  "创建检查点失败。请查看工作区及本次开发尝试的日志。",
	state.ReasonDevNoChanges:                      "开发阶段未产生新的仓库变更。请查看本次尝试的交接说明和日志。",
	state.ReasonCheckpointCreated:                 "已创建代码检查点。",
	state.ReasonWorkspaceCheckpointMismatch:       "工作区与检查点不一致。请检查工作区差异后再恢复任务。",
	state.ReasonVerificationCommandMissing:        "缺少验证命令。请检查 task.md 中的 ## Verification Command 或配置项 default_test_cmd。",
	state.ReasonVerificationWorkspaceChanged:      "验证命令修改了工作区。请查看本次验证保留的差异。",
	state.ReasonVerificationExecutionFailed:       "验证命令执行失败。请查看本次验证日志。",
	state.ReasonVerificationExecutionUnconfirmed:  "验证命令已退出，但未能确认有测试实际执行。请核对验证日志和证据规则。",
	state.ReasonVerificationPassed:                "工程验证已通过，且已确认有测试实际执行。",
	state.ReasonPatchVerifyFailed:                 "补丁重建校验失败。请查看补丁校验证据。",
	state.ReasonTaskCompleted:                     "任务已完成。",
	state.ReasonPatchVerifiedQualityPendingAction: "补丁重建校验已通过。请根据当前质量结论查看评审或验证证据。",
	state.ReasonFindingIgnored:                    "已记录评审问题的人工忽略处置。",
	state.ReasonCandidateExported:                 "已重建并校验 candidate.patch，且已更新 delivery.md。",
	state.ReasonStateReconciled:                   "已补记缺失的状态事件。",
	state.ReasonStageStarted:                      "已开始执行当前阶段。",
	state.ReasonTaskCancelled:                     "任务已按人工指令中止。",
	state.ReasonLocalCommitted:                    "已在原仓库当前本地分支完成合并提交（未执行 push）。",
	state.ReasonBranchCommitted:                   "已在原仓库创建独立本地交付分支（未执行 push）。",
	state.ReasonHumanSteered:                      "已记录人工修复指导并受控扩充本轮修复额度。",
}

func label(labels map[string]string, value string) string {
	if text := labels[value]; text != "" {
		return text
	}
	if value == "" {
		return "未记录"
	}
	return value
}

func ReasonText(code string) string { return reasonLabels[code] }

func Diagnostic(code, summary string) string {
	if text := ReasonText(code); text != "" {
		return text
	}
	return summary
}

func WithRaw(label, raw string) string {
	if raw == "" || label == raw {
		return label
	}
	return label + "（" + raw + "）"
}

func YesNo(value bool) string {
	if value {
		return "是"
	}
	return "否"
}

// BrowserLabels returns the label domains consumed by the Web console.
func BrowserLabels() map[string]map[string]string {
	return map[string]map[string]string{
		"taskStatus": maps.Clone(taskStatusLabels), "qualityStatus": maps.Clone(qualityStatusLabels),
		"stage": maps.Clone(stageLabels), "event": maps.Clone(eventLabels), "reason": maps.Clone(reasonLabels),
	}
}
