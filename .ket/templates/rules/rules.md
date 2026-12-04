# 能力规则 — <capability-id>

## 适用范围与状态流转

描述该能力覆盖的业务范围、核心生命周期状态（例如生效中、未来生效、已过期、已挂起、已软删）以及允许的状态流转路径。

## 决策表

| 场景 ID | 触发条件 | 预期行为 / 待确认内容 | 来源 / Q-ID |
| --- | --- | --- | --- |
| `active-default` | `channel=*`, `subject_state=active` | 描述主体处于生效中（`active`）时的预期业务行为。 | `docs/example-spec.md` |
| `future-pending` | `channel=*`, `subject_state=future` | 明确未来生效（`future`）记录是否参与资格判定或阻断清理，或关联未决 `Q-ID`。 | `docs/example-spec.md` |
| `soft-deleted-subject` | `channel=*`, `subject_state=soft_deleted` | 明确主体已软删（`soft_deleted`）时，清理、加锁与读取路径的行为约定。 | `docs/example-spec.md` |

## 边界与异常

- **时间与精度边界：** 时区约定、短月/月末计算、开闭区间截断、DDL 时间字段精度（`DATETIME` 与 `DATETIME(3)`）及序列化往返精度。
- **并发与事务锁顺序：** 跨表写事务的约定加锁顺序、主键预锁策略，以及加锁后的集合复核与重试规则。
- **异常、降级与早退路径：** 批量查询失败或返回空集合时的回退语义，确保降级分支与主路径保持一致的分片与过滤逻辑。
- **软删与对称流程不变量：** 确保对称业务流（如立即退订与延迟退订）对已软删或归档主体的处理语义一致。

## 跨能力约束

- 列出与本能力存在交互的其他能力以及共同依赖/约束的数据契约。

## 来源与未知项

- **权威来源（`written` 或 `oral_recorded`）：** 注明需求文档、PR、Issue、`Q-ID` 或已核对的代码提交。
- **未知项与 `undefined` 场景：** 说明为何部分场景暂不定义，或直接链接对应的未决 `Q-ID`。
- **代码核对点（可选 `verified_against`）：** 经代码核对后，在 `rules.meta.json` 中记录 `{repository_id, revision, verified_on}`。
