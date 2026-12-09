---
status: superseded
paths:
  - "AGENTS.md"
  - ".agents/skills/ket/**"
  - ".ket/**"
  - ".fuga.json"
  - "docs/USER_GUIDE.md"
tags:
  - ket
summary: "Fuga 最初采用 KET v2 管理项目知识，已由 ADR-003 取代"
---

# ADR-001: 采用 KET v2 管理 Fuga 自举研发知识

## 背景与来源问题

- Fuga 当前以 `docs/PRD.md`、`docs/TECH_DESIGN.md`、`docs/IMPLEMENTATION.md` 与 `AGENTS.md` 作为唯一准绳，但缺少可追踪的能力规则、待决问题（`Q-ID`）、决策记录与任务上下文载体。
- 随着 M1–M3 实施推进，架构红线、安全边界与验收口径会反复被 Coding Agent 引用；仅靠长文档与对话历史难以发现规则覆盖缺口，也无法沉淀“为什么这样决定”。
- 2026-12-04，项目维护者要求将 `ket` Skill 引入 `fuga`，用 KET v2 辅助 Fuga 自身研发。

## 备选方案与取舍

- **方案 1（仅 AGENTS.md + 文档）：** 不新增受管目录，维护成本最低；但无法结构化检查能力规则覆盖、待决问题回写与核对点过期，Agent 仍需每次从长文档重新推导。
- **方案 2（采用 KET v2 自举 — 采纳）：** 在仓库根目录建立 `.ket/`，以能力规则、`Q-ID`、ADR、任务工作区与固定提交上下文支撑研发。收益是可追踪、可校验、可回放；成本是每次研发需要维护规则与元数据。

## 决定与依据

- **技术决策（`written`、`accepted`）：** 采用 KET v2（`schema_version: 2`）管理 Fuga 项目知识，知识库统一位于 `.ket/`，配置见 `.ket/ket.json`。
- **能力划分：** `workflow-orchestration`、`task-state-recovery`、`workspace-integrity`、`provider-governance`、`report-validation`，分别对应顺序编排、状态恢复、工作区完整性、后端治理与报告校验。
- **来源纪律：** 首批规则从现有三份基线文档与 `AGENTS.md` 提炼；AI 新提出的待确认事项登记为 `ai_draft` 的 `Q-ID`，不得伪造产品答复。
- **依据：** 维护者 2026-12-04 的接入要求，以及 `docs/PRD.md`、`docs/TECH_DESIGN.md`、`docs/IMPLEMENTATION.md`、`AGENTS.md` 中的既有约束。

## 受影响的场景与复核条件

- 影响全部五个能力规则与 `.ket/ket.json` 的能力、影响规则声明。
- 当 Fuga 架构红线、产品基线或 `AGENTS.md` 发生破坏性调整，或 KET `schema_version` 升级时，需要重新评估并可能由新 ADR 替代。

本决策已由 [ADR-003](003-ket-v3-migration.md) 取代。
