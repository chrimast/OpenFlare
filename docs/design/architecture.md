# 系统架构

OpenFlare 由 Go 控制面、Rust 数据面和管理端前端组成。控制面负责配置编译、资源发布、身份认证与异步任务；数据面负责实际请求转发、权威解析、内网穿透与函数执行。节点只消费已签发的内存快照，控制面不直接操作节点进程。

![OpenFlare 系统运行架构](../assets/images/design/system-architecture.svg)

> 数据面请求由客户端进入 Edge，按站点绑定选择 Pages、Compute、源站或隧道上游；控制面把业务配置编译成版本化快照，经心跳与 WebSocket 下发到节点。

## 组件与进程

| 组件 | 运行形态 | 主要职责 | 默认监听 |
| --- | --- | --- | --- |
| **OpenFlare Server** | Go 单进程 API / Worker / Scheduler，也可融合运行 | 控制台 API、节点协议、配置编译与发布、异步任务、域事件、状态持久化 | HTTP `:3000` |
| **OpenFlare Edge** | Rust 二进制；控制循环 + Pingora 数据面 | TLS 终结、WAF、PoW、站点认证、限流、缓存、Pages 与上游转发 | HTTP 默认 `127.0.0.1:8080`；Mesh 初始 UDP `19943` |
| **OpenFlare DNS** | Rust 独立权威 DNS 节点 | Zone 权威应答、ECS、RRL、快照热更新、网络质量加权选点 | UDP / TCP `:53` |
| **openflared** | Rust 内网连接器 | 向 Server 注册并接收指令，向接入 Edge 建立 Noise 会话，执行 CIDR 校验后访问内网目标 | 出站连接；L4 业务端口由接入 Edge 监听 |
| **OpenFlare Compute** | Rust 独立执行器 | 拉取并准备 Wasm 部署，通过 Unix socket 或认证 HTTP 对外提供调用 | 仅 UDS HTTP；无公网 TCP 监听 |

Server 的进程装配顺序固定：迁移数据库 → 注册任务与域事件 → `bootstrap.Init`。API 模式注册任务、推送事件、安全事件和隧道事件；Worker 注册任务与任务监听器；Scheduler 只注册任务。`RegisterPushDomainEvents` 在 `Init` 之前完成，避免事件订阅漏挂。

## 数据与请求路径

### 标准反向代理

```text
客户端 → DNS → Edge（TLS / WAF / PoW / 认证 / 限流 / 缓存）
             → 直连源站 / Pages 本地产物 / Compute 执行器 / 隧道内网服务
```

Edge 在 `handle_request` 中取当前内存快照并匹配站点。HTTP 请求按站点策略跳转 HTTPS，超过请求体上限时返回 `413`。WAF 在站点认证前执行，包含请求头预检与有界请求体检测；`openflare-security` 以独立执行器隔离运行。PoW 可以由 WAF `Takeover` 直接签发，也可以在站点认证后按策略触发。

![Edge 请求路径选择](../assets/images/design/edge-request-flow.svg)

> 主线是 TLS 与站点匹配通过后依次做安全校验、资源判断和上游选择；挑战或拒绝在本地结束，未命中本地资源才进入上游链路。

### Pages 静态托管

Pages 部署在控制面生成 `.ofpd` 索引与部署描述，Edge 按不可变部署 ID 读取索引页和正文块。请求先完成 TLS、站点认证、WAF 与 PoW，再按索引解析目录重定向、入口文件和 SPA fallback。缓存命中直接交付；缺件时按 `64 KiB` 逻辑块合并读取，先校验并发送必需块，再按预算预读后续块。

### Compute 函数调用

站点绑定逻辑服务 ID，Edge 从快照取得现役部署与发布序号，再从就绪副本中选择路径。路径优先级为同机 Unix socket、接入 Edge 的 Noise 隧道。Compute 不提供公网直连监听。Control plane 只负责部署目标、授权和就绪状态，不参与每次请求。

![Wasm 部署与调用流程](../assets/images/design/compute-deploy-flow.svg)

> 部署先完成校验摄取、放置预留、拉取编译和就绪租约；发布现役版本后，Edge 为每次请求固定版本并选择一条可用路径，执行器最后做本机准入。

### 内网穿透

L7 请求由站点入口 Edge 根据 `tunnel-routing.v1` 选择同用户接入 Edge，经已验证的 QUIC Mesh 路径转发。接入 Edge 承载 Noise 服务端，连接器 `openflared` 主动建立会话。L4 TCP/UDP 服务监听在接入 Edge 的业务端口，与 L7 共用同一 Noise 接入端口。连接器在拨号前对 DNS 解析出的每个地址执行允许 / 阻断 CIDR 校验，命中阻断列表返回 `403`。

## 配置发布与生效

配置变更不直接推送到数据面进程。控制面把站点、WAF、PoW、证书、Pages 与性能策略编译成带 SHA-256 的快照，并以版本和摘要作为一致性边界。

![配置发布与生效时序](../assets/images/design/config-release-sequence.svg)

1. 控制台保存配置，业务模块更新各自表。PostgreSQL 触发器记录源修订变更。
2. 发布模块从一致快照读取输入，生成配置 bundle、摘要和发布版本，以 CAS 提交。
3. WebSocket 只负责唤醒。心跳返回当前清单；节点按资源键拉取内容，服务端校验摘要与版本。
4. Edge 解码时校验契约版本与能力，检查策略注册表后原子切换内存快照，并把摘要写入本地文件。
5. DNS 使用 ETag 与版本号拉取权威快照，`ArcSwap` 原子替换运行数据；Compute 在 UDS `prepare` 阶段校验摘要和代次，编译实例化成功后才加入可调度集合。
6. Edge 回报应用日志，发布模块在同一事务写入日志并更新节点摘要。

配置不可用时的行为按组件区分：Edge 保留 `snapshot.previous.json` 并从 current / previous 顺序冷恢复；DNS 拉取失败继续使用本地缓存，但没有 previous 回滚文件；Compute 只在内存中保存已准备部署，重启后需要重新准备。

## 控制面模块

`internal/controlplane/` 采用模块化单体。包根暴露用例接口和最小读取投影，私有 GORM 模型和 SQL 放在各模块的 `internal/store`。跨模块依赖由 `architecture_test.go` 的允许清单约束，禁止包依赖成环。

| 模块 | 权威职责 |
| --- | --- |
| `identity` | 用户、会话与登录身份 |
| `site` | Zone、域名、路由和上游绑定 |
| `security` | WAF 规则组、IP 组、白名单与 PoW 策略 |
| `certificate` | 证书、ACME 账号与节点证书下发记录 |
| `publication` | 快照格式、内容摘要、版本提交、清单与应用回报 |
| `node` / `nodeops` | 节点身份、标签、能力、隔离与运维动作 |
| `dns` | DNS 账号、多云指向与 SmartDNS 策略 |
| `networkquality` | 链路质量输入、矩阵与预测结果 |
| `pages` | Pages 项目、部署、来源与 OFPD 发布指针 |
| `compute` | 部署目标、放置、准备修订与副本就绪租约 |
| `tunnel` | 隧道、连接器、附件与业务服务 |
| `performance` | 节点性能策略与缓存参数 |
| `observability` | 观测查询与分析入口 |
| `orchestrator` | 跨模块组合用例 |

跨模块共享关系型事务时通过 `internal/infra/persistence` 的 `db.WithinTx(ctx, fn)` 传播，不手传 `*gorm.DB`。域事件是进程内同步扇出，Asynq 负责可重试的后台任务，两者职责不同。

## 协议入口

| 前缀 | 调用方 | 鉴权 |
| --- | --- | --- |
| `/api/v1/d/*` | 控制台 | Session Cookie 与可选 `X-Access-Token` |
| `/api/v1/agent/*` | Edge 与 Compute 节点 | `X-Agent-Token` |
| `/api/v1/dns-agent/*` | DNS 节点 | `X-DNS-Discovery-Token` / `X-DNS-Token` |
| `/api/v1/tunnel/*` | `openflared` 连接器 | `X-Tunnel-Token` |
| `/api/v1/admin/*` | 平台管理 | 管理员 Session |

节点注册入口与常规心跳使用不同鉴权中间件；隔离节点、撤销的连接器和不合规版本会被拒绝。

## 存储边界

### 1. Server (控制面)
仓库根目录的 Go 后端（模块 `OpenFlare`）是 OpenFlare 控制面，基于 Wavelet 全栈脚手架构建：
* 提供管理端 REST API（`/api/v1/d/*`），通过 **Session Cookie** 鉴权，可选 `X-Access-Token` 访问令牌。
* 边缘节点与穿透协议分别挂载于 `/api/v1/agent/*`（`X-Agent-Token`）、`/api/v1/relay/*`（`X-Relay-Bootstrap-Token` / `X-Relay-Token`）与 `/api/v1/tunnel/*`（`X-Tunnel-Token`）。
* 包含配置编译器（Compiler），将数据库中的规则、证书与全局参数统一编译为不可变的 `sites.v1` 快照，同时面向 OpenFlare Edge 下发 `tunnel-routing.v1` 动态隧道网关路由清单。
* 统一接收 Pages 本地上传、Remote URL 与公开 GitHub Release 预构建产物，完成来源检查、受限下载、归档校验和不可变 deployment。
* 提供可选的 Cloudflare DNS 指向控制面：以 ZoneDomain 为成员维护分组期望状态，通过 Asynq 将单条 A 记录幂等同步到当前生效节点 IPv4。
* 后台集成 Uptime Kuma 监控同步服务，自动为可用站点维护 HTTP 探测任务。
* 启动入口为 `cmd/server/main.go` + `cmd/server/cli/`（`api` / `worker` / `scheduler` / `all`）；OpenFlare 业务在 `internal/apps/openflare/`，穿透控制面域在 `internal/apps/openflare/tunnel/`，边缘 Data Plane 源码分别位于 `edge/`（Edge 网关）与 `tunnel/`（Relay 与 OpenFlared 工作区）。
* *详细设计请参阅：[边缘节点设计](./pingora-edge-design.md) 以及 [内网穿透设计](./tunnel-design.md)*

### 2. OpenFlare Edge（数据面）
`openflare-edge` 管理监听器、快照、Pages 资源及 `tunnel-routing.v1` 穿透路由清单，在同一运行时执行 HTTP 代理、HTTP/2、TLS、WAF、PoW、站点身份验证与缓存。节点通过 WebSocket 接收配置变更事件，再按清单拉取站点快照、IP 组、性能策略与隧道中继列表。

### 3. OpenFlare Relay 与 OpenFlared（Rust 穿透数据面）
位于 `tunnel/` Cargo 工作区（包含 `openflare-tunnel-common`、`openflare-relay` 与 `openflared` 三个 crate）：
* `openflare-relay` 内嵌 `rathole` 服务端与 HTTP/WS Relay Gateway，管理 L4/L7 隧道会话与健康检查。
* `openflared` 支持多连接器并发接入同一隧道，持续评估池内中继 RTT 与容量，采用 Make-Before-Break 策略维持高可用穿透隧道，并在本地内嵌执行 L7 HTTP/WS 与 L4 TCP/UDP 转发及 CIDR 防护。
* *详细设计请参阅：[内网穿透隧道设计文档](./tunnel-design.md)*

---

## 数据与请求流概览

### 1. 配置保存与同步流程
```text
控制台保存配置 -> 编译 sites.v1 / tunnel-routing.v1 / dns snapshot
                       |
     +-----------------+-----------------+
     | (WebSocket 唤醒或周期心跳)           |
     v                                   v
[OpenFlare Edge]                  [OpenFlare DNS / Relay / OpenFlared]
按 SHA-256 拉取增量清单             拉取最新权威快照与隧道拓扑
校验并原子切换内存态配置             进程内热更新解析引擎与 rathole 隧道
```

### 2. 核心持久化表

| 领域 | 数据表 |
| --- | --- |
| 站点与路由 | `of_zones`、`of_zone_domains`、`of_proxy_routes`、`of_origins` |
| 配置发布 | `of_config_versions`、`of_edge_snapshot_state`、`of_apply_logs` |
| 证书 | `of_tls_certificates`、`of_node_cert_deliveries` |
| DNS 与网络质量 | `of_dns_accounts`、`of_dns_instances`、`of_dns_policies`、`of_network_quality_matrix` |
| Pages | `of_pages_projects`、`of_pages_deployments`、`of_pages_deployment_files` |
| 节点与隧道 | `of_nodes`、`of_tunnels`、`of_tunnel_connectors`、`of_tunnel_attachments`、`of_tunnel_services` |
| Compute | `of_compute_projects`、`of_compute_deployments`、`of_compute_targets`、`of_compute_replicas` |
| WAF 与 PoW | `of_waf_rule_groups`、`of_waf_ip_groups`、`of_pow_policies` |
| 观测 | `of_node_access_logs`、`of_node_metric_snapshots`、`w_user_access_logs` |

业务主库使用 PostgreSQL 或 SQLite。Redis / Valkey 支撑 Asynq 队列、系统缓存与 WebSocket 跨副本广播。日志与分析数据经 `logstore` 写入 ClickHouse 或关系库，业务模块不直接连接分析库。

## 相关设计

- [控制面架构设计](./control-plane-architecture-design.md)
- [OpenFlare Edge 架构设计](./pingora-edge-design.md)
- [边缘计算设计](./edge-compute-design.md)
- [边缘计算调度与接入设计](./edge-compute-placement-design.md)
- [边缘运行时与资源分发设计](./edge-runtime-design.md)
- [SmartDNS 系统架构设计](./smartdns-design.md)
- [内网穿透隧道设计](./tunnel-design.md)
- [日志存储解耦](./logstore.md)
