---
status: active
paths:
  - "internal/validator/**"
  - "internal/prompt/**"
  - "internal/report/**"
verified_at: 9e9db3b29f621f6d3e03f959625d5eefbbe90d10
tags:
  - report-validation
summary: "findings.json / design-review.json 的目标绑定、结构、严重度、处置与行号校验"
---

# 能力规则 — report-validation

## 适用范围与状态流转

覆盖代码评审 `findings.json` 与设计评审 `design-review.json` 的机器校验：目标绑定、必填字段、严重度与状态枚举、`REJECTED`/`IGNORED` 原因、代码评审的文件存在性与行号范围，以及报告是否可作为当前阶段的证据。

代码评审报告必须绑定 `checkpoint_sha`，设计评审必须绑定 `design_hash`。报告通过校验且目标与当前候选一致时才进入质量判定；绑定旧快照、缺少目标或结构无效的报告一律视为不可用。

## 决策表

| 场景 ID | 触发条件 | 预期行为 / 待确认内容 | 来源 / Q-ID |
| --- | --- | --- | --- |
| `current-open-blocking` | `binding=current`, `finding_state=open_blocking` | 有效报告仍有 OPEN 的 `CRITICAL/HIGH` 时，按修订上限进入定向修复或暂停 `WAITING_USER`；`quality_status` 至少保持 `PENDING`，不得判 `PASSED`。 | `docs/TECH_DESIGN.md` §5.4/§5.5、AC-06/AC-07 |
| `current-ignored-blocking` | `binding=current`, `finding_state=ignored_blocking` | 人工 `IGNORED` 必须记录原因并绑定当前报告；其余证据齐全且测试通过时为 `ACCEPTED_WITH_RISKS`，测试失败仍为 `FAILED`。 | `docs/TECH_DESIGN.md` §5.4、AC-12 |
| `current-non-blocking` | `binding=current`, `finding_state=non_blocking` | 仅剩 `MEDIUM/LOW` 或已确认 `FIXED` 时允许进入同快照工程验证；报告与处置保留在交付记录中。 | `docs/TECH_DESIGN.md` §5.4、AC-06 |
| `stale-open-blocking` | `binding=stale`, `finding_state=open_blocking` | 报告绑定旧快照时整份报告失效，不得用旧评审关闭当前问题；`quality_status` 保持 `PENDING`，按需重新评审当前 checkpoint。 | `docs/TECH_DESIGN.md` §5.4、AC-11/AC-12 |
| `stale-ignored-blocking` | `binding=stale`, `finding_state=ignored_blocking` | 旧报告上的忽略处置不能作用于新快照；新报告同号 Finding 重新为 OPEN，需重新处置。 | `docs/TECH_DESIGN.md` §5.5、AC-07 |
| `stale-non-blocking` | `binding=stale`, `finding_state=non_blocking` | 即使旧报告无阻塞也不构成当前快照的“无发现”证据；必须重新评审或明确记录缺失证据，保持 `PENDING`。 | `docs/TECH_DESIGN.md` §5.4、AC-12 |
| `missing-open-blocking` | `binding=missing`, `finding_state=open_blocking` | 缺少当前报告时不得推断存在或不存在阻塞；阶段未完成，`quality_status` 保持 `PENDING`。 | `docs/TECH_DESIGN.md` §5.4、AC-06/AC-12 |
| `missing-ignored-blocking` | `binding=missing`, `finding_state=ignored_blocking` | 缺少报告时无法建立处置键；忽略请求应拒绝或等待有效报告，不得预写处置。 | `docs/TECH_DESIGN.md` §5.5、AC-07 |
| `missing-non-blocking` | `binding=missing`, `finding_state=non_blocking` | 无报告不等于零发现；不得直接进入通过态，必须完成当前快照评审或保持 `PENDING`。 | `docs/TECH_DESIGN.md` §5.4、AC-12 |

## 边界与异常

- **结构与枚举：** 必填字段缺失、严重度或状态枚举非法、`REJECTED`/`IGNORED` 缺少原因均为确定性校验失败，报告不可入账；`reviewer_model` 须与 Prompt 注入的冻结归一化 `ActualModel` 精确匹配。
- **位置核对：** 代码评审的 `location.file` 须为相对仓库根的真实常规文件，拒绝绝对路径、`..` 越界、`.git` 引用与符号链接逃逸，`location.line` 须为 `>= 1` 且不超出文件实际行数；设计评审的 `location.file` 只能指向本次任务的 `design.md`（含 `v<N>/design.md`），且至少给出 `section`、`paragraph`、`line` 之一。`location.paragraph` 接受非空字符串或正整数（正整数归一化为十进制字符串），使归档报告可被 `report`/`engine` 的普通 `json.Unmarshal` 读取（见 `internal/validator` 的 `Location.UnmarshalJSON` 与 `ErrInvalidLocationParagraph`）。
- **处置键：** 处置键为（评审阶段、`design_hash` 或 `checkpoint_sha`、`attempt_id`、Finding ID）。同轮重试另存 `v<N>/attempts/<attempt_id>/`，保留旧报告。
- **不可自关：** 开发 Agent 不得自行把 Finding 标为 `FIXED`；只有独立复审或验证证据能确认修复，重复相同人工决定幂等。
- **外部检查证据：** `delivery.md` 记录生效的 `pre_context` 和与当前 checkpoint 匹配的 `pre_code_review`，附钩子结果与日志。质量继续由评审、验证与补丁证据判定。

## 跨能力约束

- 为 `workflow-orchestration` 提供阻塞判定与阶段推进依据。
- 依赖 `workspace-integrity` 提供当前 `checkpoint_sha` 与真实文件位置。
- 依赖 `provider-governance` 保证评审由只读、异构且身份可复核的后端执行。
- 与 `task-state-recovery` 共享“证据是否绑定当前快照”的判定。

## 来源与未知项

- **权威来源（`written`）：** [docs/TECH_DESIGN.md](../../docs/TECH_DESIGN.md)、[docs/PRD.md](../../docs/PRD.md)、[AGENTS.md](../../AGENTS.md)。
- `internal/validator/validator.go`（ValidateReviewReportBytes 的位置/行号校验，以及 Location.UnmarshalJSON 对 paragraph 字符串或正整数的归一化与 ErrInvalidLocationParagraph）

原规则维护者 guanz42。v2 核对日期 2026-12-06。
