---
name: "of-new-api"
description: "Wavelet 项目专用：当新增或修改自定义业务 API、新增业务路由、新增 service 层核心逻辑时必须使用。本技能指导包职责划分、推荐文件结构、路由解耦、Swagger 文档生成与质量门禁验证。"
---

# 新增业务 API 开发与路由注册规范

本技能是 Wavelet 项目接口开发与路由注册的唯一指导规范。在开发任何新接口前，请严格按照本指南进行架构决策与路由注册。

---

## 核心路由准则与防线 (Routing Governance & Guardrails)

Wavelet 后端路由采用了**严格的框架层与业务层隔离机制**。请牢记以下开发原则：

### 插件目录标准结构 (`backend/openflare/plugins/<name>/` 或 `backend/plugins/domain/<name>/`)

所有标准插件与下游定制插件，**统一以 `backend/downstream/plugins/custom_example` 为基准模板**，严格采用物理子包隔离的分层架构：

```text
backend/openflare/plugins/<name>/ (或 backend/plugins/domain/<name>/)
├── plugin.go           # 插件根入口：实现 core.Plugin，装配各子包并向 Cordis 注册
│
├── consts/             # package consts：常量、配置键名与错误码定义
│   └── consts.go
│
├── controller/         # package controller：HTTP 控制器与路由声明 (参数绑定、会话获取、信封响应)
│   └── hello/          # 业务分组/实体子包
│       └── hello.go    # 接口处理 Handler（直接以业务命名，禁止 controller_hello.go）
│
├── service/            # package service：业务逻辑层（用例编排、事务控制、事件发布）
│   └── order.go        # 订单业务用例实现（纯 Go 逻辑，禁止依赖 *gin.Context）
│
├── dao/                # package dao：数据访问持久化层 DAL (GORM CRUD、SQL 转义防注入)
│   └── order.go        # 订单数据访问实现（直接以业务命名，禁止 dao_order.go）
│
├── model/              # package model：纯数据实体与 DTO（无外部依赖）
│   ├── entity/         # 数据库映射实体 (TableName() 带插件专属前缀)
│   │   └── order.go
│   └── do/             # 请求 Request DTO 与响应 Response DTO、领域对象
│       └── order.go
│
└── migrations/         # 专属嵌入式 Goose SQL 双方言迁移脚本 (//go:embed)
    ├── postgres/       # PostgreSQL 迁移脚本
    └── sqlite/         # SQLite 迁移脚本
```
> ⚠️ **严禁**：严禁在根目录平铺 `handlers_*.go`、`service_*.go`、`dao_*.go` 等前缀文件，子包内文件直接按业务实体命名。严格约束 `controller -> service -> dao -> model` 单向依赖。

---

## 核心开发步骤 (Step-by-Step Flow)

### 步骤 1：数据库定义与迁移
如果自定义功能涉及新表或字段，请参考 [of-database-migration](../of-database-migration/SKILL.md) 技能，在 `internal/infra/persistence/migrator/goose/` 目录下编写迁移文件，在所属模块的 `internal/store` 中定义表模型和持久化操作。控制面接口通过模块包根暴露用例与读取投影。跨模块事务用 `db.WithinTx` 传播上下文。

### 步骤 2：在控制面模块或业务层实现逻辑（`internal/controlplane/*` / `logics.go`）
- **控制面核心域（`internal/controlplane/<domain>/`）**：模块包根暴露接收 `context.Context` 的用例与最小读取投影，表模型与 `db.DB(` 访问收口在 `<domain>/internal/store/`；遵循 `internal/controlplane/architecture_test.go` 的 DAG 约束。
- **应用接入与独立域（`internal/apps/<domain>/logics.go`）**：定义接收 `context.Context` 且不依赖 `*gin.Context` 的函数，易于单元测试与 Worker 复用（参考 `internal/apps/user/logics.go`）。`internal/apps/openflare/...` 在 `internal/store` 之外**禁止**调用 `db.DB(`、导入 `gorm.io/gorm/clause`、暴露 `gorm.DB` 或定义 `TableName() string`。
- **有状态编排**：若需注入外部客户端或配置对象，可定义小型 Service 结构体（**禁止**把 `*gorm.DB` 作为跨模块参数或字段暴露）。
- **跨模块副作用（推送、任务监听、传输唤醒等）**：核心业务与控制面模块通过 `internal/listener` 发射域事件，禁止直接 `import` push 或传输层（`websocket` / `agent`）；装配统一在 `internal/platform/bootstrap` 完成（参见 `of-push-notification` skill）。

### 步骤 3：编写 HTTP Handler (`routers.go`)
在 `internal/apps/<domain>/routers.go`（或控制面接入适配器）中编写 Handler：
- 负责请求参数绑定与校验（复用 `internal/shared/httpx` 或 `ShouldBindJSON` / `ShouldBindQuery`）。
- 负责提取 Session / 用户身份。
- 调用业务逻辑层，并使用 `OpenFlare/internal/shared/response` 统一返回响应：
  - 成功时返回：`response.OK(data)` 或 `response.OKNil()`
  - 失败时返回：`response.Err(msg)`
- 编写规范的 Swagger 注释。

### 步骤 4：在模块路由注册文件中挂载路由
根据 **路由归属判定表**，在对应的 `internal/router/root/<domain>.go` 或 `internal/router/v1/<domain>.go` 中编写注册代码，将路由路径绑定到步骤 3 中编写的 Handler。

### 步骤 5：判定并按需接入 MCP / CLI 自动化契约
每当在控制面（`/api/v1/d/*` 或系统运维接口）新增接口时，**禁止**默认不做评估或盲目 1:1 镜像暴露，须按以下决策流程处理（详见 `of-api-design-principles` 技能）：

1. **判断是否应当接入 MCP / CLI（硬性要求：`MCP <= CLI`）**：
   - **必须保留在 Web 控制台（禁止接入）**：
     - 违反**闭环凭证原则**：创建/解封后需要向管理员回显一次性接入令牌、安装命令或录入外部明文 API 密钥的接口（如 Node/Tunnel/SmartDNS 实例创建与解封、DNS/Cloudflare 凭据配置）；
     - 破坏性系统维护与底层控制：数据库管理、用户/角色与授权管理、全局 `system_configs`/选项开关、缓存/日志清理、底层任务队列与 Cron 排程编排；
     - 强可视化交互编辑：WAF DAG 规则画布、SmartDNS 树形编辑器、大批量表格勾选编辑。
   - **MCP + CLI（默认标准：`transports` 省略）**：运维终端、CI/CD 脚本与 AI/Agent 共享的高内聚接口；**凡开放给 MCP 的能力必须同步提供 CLI 命令**（必填 `"cli": "<grp> <cmd>"`）。
   - **仅 CLI（`transports: ["cli"]`）**：仅用于确需收紧 Agent 上下文窗口的场景（不暴露给 `/mcp`，仍须填写 `"cli"`）。**禁止声明 `transports: ["mcp"]`**（生成器强制保障 `MCP` 工具数量永远小于等于 `CLI`）。
2. **优先聚合扩展，避免工具爆炸**：
   - 新增「单资源详情 / 健康 / 扩展视图」→ 优先扩展现有 `*_list` 的可选 `query` 参数（如 `node_record_id`、`include_health`、`view`），不要再单独拆 `*_get`；
   - 新增「同资源更新 / 多动作运维」→ 优先合并进 `*_save`（body 中带可选 ID）或强枚举 `action` 的 `*_control` / `*_release` 接口，保持扁平强类型静态 Schema（禁止无类型的 `action + payload: object`）；
   - 新增扩展字段、注解与 Handler 统一落在 `internal/apps/openflare/automation/`，遵循 `@x-automation` 注释契约并填写 `"cli"`；仅收紧 MCP 时显式写 `"transports":["cli"]`。
3. **同步台账文档**：
   - 在 `docs/reference/mcp-cli-support.md` 中新增该控制面接口的支持情况说明（记录已接入 `MCP + CLI` / `仅 CLI`，或说明经评审「保留在 Web 控制台」的原因），便于后续全量覆盖率核查。

---

## 质量验证门禁 (Quality Gates)

每次新增或修改接口后，必须运行并验证以下各项：
1. **自动授权许可**：`make license`（新增 Go 文件时自动添加许可头）
2. **重新生成 Swagger 与自动化契约**：`make swagger`（生成 `api/swagger/*` 与 `internal/automationcontract/catalog.json`）
3. **静态代码及风格检查**：`make code-check`（确保通过 golangci-lint 和前端 TS 检查）
4. **自动化单元测试**：运行相关 `go test`（含 `./internal/automationcontract/... ./internal/apps/openflare/automation/... ./cmd/openflare/...`）确保 100% 通过
