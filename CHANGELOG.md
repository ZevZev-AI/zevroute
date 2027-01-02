# 变更记录

格式参照 [Keep a Changelog](https://keepachangelog.com/zh-CN/1.1.0/)，版本号遵循 [语义化版本](https://semver.org/lang/zh-CN/)。`1.0` 之前的兼容性约定见 [docs/releasing.md](docs/releasing.md#兼容性约定)。

每个版本的小节会被发布工作流原样用作 GitHub Release 的说明，小节标题必须是 `## [X.Y.Z]`。

## [0.2.0]

配置 `schema_version` 仍是 1，配置文件不用改。

### 变更

- 所有目标只是过载时，返回 429、`retryable: true` 和 `Retry-After`，以前是 503 且没有等待时间。过载包括上游限流、Key 因过载冷却、熔断器因过载打开、Provider 并发占满。只要有一个上游可能处理过请求，仍是 503 / 502 和 `retryable: false`。

### 升级说明

- 按 503 识别上游过载的调用方，请改为看 429 或错误码 `upstream_overloaded`。
- 已知上游并发上限时，建议给 Provider 配 `limits.max_concurrency`，减少因上游限流触发熔断。

## [0.1.0]

首个版本，包含路线图 M1–M21 的全部内容。配置 `schema_version: 1`。

### 路由与兜底

- 按场景路由：Provider / Target / Scene / Stage 模型，场景规则、variants（灰度与 A/B）、时段权重、兼容分桶与车道、全局模型规则（`model_rules` / `unknown_model`）。
- 六层兜底：资格过滤与熔断剔除、Key 轮换与 Key 级冷却、同层切换、跨层降级、终局兜底；统一的 Budget、Outcome 分类和重放规则；故障域跳过；对冲请求；按失败耗时分流与 `max_peer_hops`；熔断作用域与 `count_on`。
- 配额与并发（进程内或 Redis 共享）、自适应份额恢复与多跳溢出链（`spillover_max_depth`）、准入排队与优先级（`X-ZR-Priority`、`max_priority`）。

### 协议与方言

- 调用方入口：OpenAI Chat Completions、Embeddings，以及 Anthropic Messages（`/v1/messages`）与 Responses（`/v1/responses`）兼容入口；`IngressCodec` 扩展点。
- 上游协议族：OpenAI 兼容、Anthropic Messages、Gemini generateContent、`generic_json`；同一条兜底链可以跨协议。
- 方言引擎：内置方言目录（含 Vertex Gemini、Bedrock Anthropic 与多家国内厂商）、映射操作、CEL 错误规则、服务账号 / OAuth / SigV4 鉴权、WebAssembly 方言插件、schema 降级、优先级档位。
- 输出契约：JSON Schema 校验（`output.schema`）、完整性规则（`integrity`）、响应 `model` 字段模式（`response.model`）。

### 媒体、缓存与影子

- 媒体预处理（本地、远端、溢出与 S3 兼容对象存储）、大媒体流式上传、前置大小检查、`public_https` 输出。
- 上下文缓存（含 Vertex 显式缓存）、提示词变体、文本预处理管线。
- 影子流量（inline 与 durable）及业务字段、语义相似度对比；plan-only / mirror 迁移模式与决策回放。

### 运维与可观测性

- etcd 中的不可变 Release：CAS 发布、diff、回滚、收敛检查、审计；LKG 与 bootstrap 加载。
- 托管密钥库（HPKE）、运维开关、Key 自动禁用、Key 与地址一起轮换（`key_base_url_hosts`）。
- 零代码渠道上架：模型列表拉取、一致性探测、晋级。
- Prometheus 指标、attempt trace、OpenTelemetry 导出、用量事件、缓存 token 计量与成本估算、上游错误摘要脱敏。
- Console：Dashboard（总览、兜底漏斗、请求瀑布图、影子对比、计划模拟）与渠道 / 开关 / 发布管理，三级角色；可与网关同进程运行。

### 发布与部署

- 二进制归档（linux / darwin，amd64 / arm64）与 `SHA256SUMS`，镜像 `ghcr.io/zevzev-ai/zevroute:0.1.0`（linux/amd64、linux/arm64），Helm chart 默认使用该镜像。
- `zrctl version` 输出 CLI 版本与支持的 `schema_version`；`zevroute version` 与实例注册里的版本号来自同一处。

### 升级说明

- 自行构建时，版本号的链接参数改为 `-X github.com/ZevZev-AI/zevroute/internal/version.Version=<版本>`。原来的 `app/gateway.Version` 已删除，沿用旧参数的构建会显示为 `dev`。
