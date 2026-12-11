package serve

import (
	"net/http"

	"fuga/internal/engine"
)

type consoleI18n struct {
	Labels       map[string]map[string]string `json:"labels"`
	ActionErrors map[string]string            `json:"actionErrors"`
	HTTP         map[int]string               `json:"http"`
	Messages     map[string]string            `json:"messages"`
}

var actionErrors = map[string]string{
	engine.CodeInvalidInput:      "参数无效。请核对必填项、任务 ID 和评审报告尝试 ID。",
	engine.CodeUnsafeConfig:      "配置无效。请检查当前仓库和全局配置。",
	engine.CodeTaskLocked:        "任务正被占用。请等待当前操作结束后重试。",
	engine.CodeProcessGuard:      "进程组仍在运行或退出状态尚未确认。请检查进程状态。",
	engine.CodeResumeRequired:    "请先通过 fuga resume 恢复任务并刷新证据。",
	engine.CodeInvalidResumeFrom: "无法从指定阶段恢复。请检查阶段名称和任务当前状态。",
	engine.CodeRoleNotAdmitted:   "后端未通过准入检查。请核对后端版本、权限和角色配置。",
	engine.CodeModelNotDistinct:  "开发和评审使用了同一个模型。请检查模型配置。",
	engine.CodeModelUnknown:      "无法确认模型身份。请查看探测日志。",
	engine.CodeModelDrifted:      "执行时的模型身份与准入结果不符。请查看本次尝试日志。",
	engine.CodeStageBlocked:      "任务阶段受阻。请查看时间线或尝试日志。",
	engine.CodeBudgetExhausted:   "已达到模型调用预算上限。请查看任务用量和预算配置。",
	engine.CodeRevisionExhausted: "已达到修订上限。请查看当前评审报告。",
	engine.CodeTamperDetected:    "检测到工作区或受保护内容发生变化。请查看差异和尝试日志。",
	engine.CodeValidationFailed:  "阶段产物或评审报告校验失败。请查看本次尝试的证据。",
	engine.CodeTestsFailed:       "工程验证未通过。请查看任务时间线和验证日志。",
	engine.CodePatchVerifyFailed: "无法重建并校验补丁。请查看检查点和补丁证据。",
	engine.CodeCommitFailed:      "本地提交失败。请确认原仓库无未提交改动、未处于游离 HEAD，或改用新建本地分支。",
	engine.CodeCommitTargetDirty: "原仓库有未提交的改动，无法合并到当前分支。可选择「新建本地分支」提交任务产物并保留原仓改动。",
	"NOT_MANAGED":                "当前任务未由本服务托管运行，无法远程中止。",
	"NOT_FOUND":                  "找不到任务。",
	"SHUTTING_DOWN":              "服务正在关闭。请稍后重试。",
	"INTERNAL_ERROR":             "操作失败。请查看服务日志。",
	"ACTIONS_DISABLED":           "当前服务未开启写操作。",
}

var actionHTTP = map[int]string{
	http.StatusBadRequest:          "请求参数无效。",
	http.StatusUnauthorized:        "请先登录控制台。",
	http.StatusForbidden:           "操作未获授权。请刷新页面后重试。",
	http.StatusNotFound:            "找不到任务或操作入口。",
	http.StatusMethodNotAllowed:    "操作入口不支持此请求方式。",
	http.StatusConflict:            "任务当前无法执行此操作。请刷新任务状态。",
	http.StatusUnprocessableEntity: "操作受阻。请查看任务时间线和证据。",
	http.StatusInternalServerError: "操作失败。请查看服务日志。",
	http.StatusNotImplemented:      "当前服务未开启此操作。",
	http.StatusServiceUnavailable:  "服务暂不可用。请稍后重试。",
}

// ActionErrorText renders the same public diagnostic for remote action callers.
func ActionErrorText(err error) string {
	_, code, _ := mapActionError(err)
	return actionErrors[code]
}

// ActionCodeText returns the display diagnostic for a known engine error code.
func ActionCodeText(code string) string { return actionErrors[code] }
