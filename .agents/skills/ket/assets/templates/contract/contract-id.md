# 数据契约 — `contract-id`

## 表、归属仓与维护人（Owner）

- **数据表：** `example_table`
- **归属仓：** `main`
- **维护人（Owners）：** `@owner`
- **DDL / Migration 位置：** `db/migrations/...`（归属代码仓始终是表结构唯一真相源）

## 字段与状态语义

- **归属与隔离键（Ownership & Isolation Key）：** 说明记录如何按租户、工作空间或购买实例隔离（尤其是共享模板/快照表缺少直接 `tenant_id` 列、必须通过关联归属表限定范围的场景）。
- **唯一键与 1:N 基数（Unique Keys & 1:N Cardinality）：** 记录主键/唯一键及 1:N 关联关系（例如单个父快照对应多条有效子记录），避免 `LEFT JOIN` 导致结果行翻倍或 `COUNT(*)` 虚高。
- **落库真实枚举/状态值（Actual Stored Enum/Status Values）：** 记录数据库实际持久化值（含大小写、空字符串与 `NULL` 语义），须对照生产查询核实而非仅凭代码注释或常量推断。
- **时间字段精度与 `NULL` 语义（Timestamp Column Precision & `NULL` Semantics）：** 注明各关键时间列的 DDL 精度（`DATETIME` 与 `DATETIME(3)`/`DATETIME(6)`）、时区约定，以及 `NULL` 表示永久有效还是缺失。
- **软删与共存规则（Soft-Delete & Coexistence Rules）：** 说明软删标记方式（`is_delete = 0` 或时间戳）、已软删记录是否会与生效记录或保留子资源共存，以及加锁/前置校验的处理约定。

## 读写场景

- **已声明写方（Declared Writers）：** 列出写入仓库、路径及插入/更新/删除的业务时机。
- **已声明读方（Declared Readers）：** 列出读取仓库、路径、同步/报表任务以及消费方依赖的前提假设。

## 变更通知与验证方式

- 说明修改表名、列结构或字段语义前须通知哪些维护人，以及兼容性验证手段（migration、数据回填、回归测试、`ket scan --runtime-only`、`ket impact`）。

## 待复核项

- 记录尚未确认的消费方、超出静态扫描覆盖范围的动态 SQL/报表依赖，以及本契约的来源依据（`written` 或 `oral_recorded`）。
