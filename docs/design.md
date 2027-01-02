# ZevRoute 系统设计

> 状态：Draft v0.1 · 2026-12-17
> 仓库：`github.com/ZevZev-AI/zevroute` · 许可：Apache-2.0
> 技术栈：Go 1.24 + etcd v3（配置与运维开关）+ Prometheus（指标）+ React/Vite（Console，`go:embed` 打包）

---

## 0. 一句话定位

**按业务场景（Scene）而不是按模型路由的 AI 网关。** 调用方只声明"我在做什么"（例如 `comment-moderation`、`post-analysis`、`story-planner`），网关根据该场景的时延预算、能力需求、成本偏好和多层兜底链，决定这一次请求由哪个上游、哪个模型、哪把凭据来服务；上游故障、限流、超时、输出不合规时，按场景声明的策略逐层降级，并把每一跳都记录成可回放的 attempt trace。

### 0.1 为什么"按场景"

同一个模型在不同业务里的诉求完全不同：

| 维度 | 评论预审（高频短时） | 内容分析（多模态长时） | 长文本规划（低频超长） |
|---|---|---|---|
| 时延预算 | 秒级，超时宁可放行给人工 | 分钟级 | 2–3 分钟 |
| 输入 | 纯文本 | 图片 / 视频 / 音频 | 纯文本 + 结构化输出 |
| 失败代价 | 低（可降级） | 中 | 高（重跑昂贵） |
| 成本偏好 | 便宜渠道优先 | 折扣池优先，官方兜底 | 稳定优先 |
| 可否重放 | 可 | 可 | 视渠道而定 |

把这些差异编码在"模型路由表 + 一堆特判"里，最终会变成：路由键是模型族、场景以覆盖层和旁路车道的形式不断叠加、每个渠道各自一套超时/预留/熔断/失败计数口径。本项目把**场景提升为一等公民**，所有策略都挂在场景上，用一套统一的执行器、错误分类、预算模型和熔断抽象来实现。

### 0.2 目标

1. **场景即策略**：一个场景 = 一份声明式策略（预算、能力契约、兜底链、重放语义、准入优先级、影子流量）。
2. **系统化的多层兜底**：从准入、选路前过滤、凭据轮换、同层切换、跨层降级到场景终局兜底、控制面失效兜底，层次清晰、口径统一（见 §4）。
3. **一个预算、一套错误分类、一个熔断抽象、一条 attempt trace**：不允许每个渠道自带一套。
4. **配置即发布**：etcd 存不可变 Release + 活动指针，CAS 发布、秒级回滚、实例收敛可见；运维开关与发布分离，带 TTL 自动过期。
5. **控制面不在请求路径上**：etcd / Console 挂掉，数据面用 Last-Known-Good 继续服务。
6. **开箱可用的 Dashboard**：场景视角的成功率、兜底漏斗、渠道健康、开关、发布、请求回放、计划模拟器。

### 0.3 非目标

- 不做消费者 Key 发放、计费账本、多租户结算（可通过扩展接口接入外部系统）。
- 不做 Prompt 管理平台、不做语义缓存、不托管模型。
- 不做 Workflow 编排（多步 Agent 由上层负责，网关只负责单次调用的可靠交付）。
- 不为每个厂商写专用代码：**渠道上架是数据而不是代码**（§2.8–§2.9）。内核只实现少数协议族，厂商差异用声明式方言描述；方言描述不了的极少数情况用沙箱插件兜底，同样无需重新构建网关。

---

## 1. 总体架构

```
                        ┌──────────────────────────── Control Plane ─────────────────────────────┐
                        │                                                                        │
   operator ──► zevroute console (Go API + React SPA) ──┐     zrctl (validate/diff/plan/publish) │
                        │                               │                │                       │
                        │                               ▼                ▼                       │
                        │            etcd  /zevroute/v1/{config,ops,secrets,runtime,audit}       │
                        │                               ▲ watch          ▲ lease heartbeat       │
                        └───────────────────────────────┼────────────────┼───────────────────────┘
                                                        │                │
 caller ──HTTP──► ┌──────────────── zevroute serve (Data Plane, stateless, N 实例) ────────────────┐
  X-ZR-Scene      │ auth → admission → scene resolve → feature extract → planner → executor        │
                  │        (L1)            │               │                │          │             │
                  │                    compiled          eligibility     attempt plan  │ dialects    │──► upstream A (openai-compatible)
                  │                    snapshot          + switches      (stages)      │ + creds     │──► upstream B (anthropic / gemini ...)
                  │                    (atomic ptr)      + breakers                    │             │──► self-hosted (vLLM / SGLang ...)
                  │  health/breaker · quota · trace ring · LKG file · /metrics · /admin            │
                  └─────────────────────────────────────────────────────────────────────────────────┘
                                   │ /metrics                      │ /admin/traces, /admin/health
                                   ▼                               ▼
                             Prometheus  ◄──────────────── zevroute console 聚合
```

两个二进制，同一 Go module，共享 `internal/` 下的配置编译器与路由器：

| 二进制 / 子命令 | 职责 | 是否在请求路径 |
|---|---|---|
| `zevroute serve` | 数据面网关：鉴权、准入、选路、执行、兜底、流式转发、指标、attempt trace | 是 |
| `zevroute console` | Dashboard 后端 + 内嵌 SPA；读 etcd / Prometheus / 实例 admin API，写入走与 `zrctl` 相同的校验 + CAS + 审计 | 否 |
| `zevroute shadow-worker` | 消费 durable 影子队列（§7） | 否 |
| `zrctl` | 运维 CLI：`validate` / `diff` / `plan` / `publish` / `rollback` / `switch` / `provider` / `secrets` / `import` / `status` | 否 |

数据面与 Console 用同一个二进制的不同子命令，部署时按角色分别启动（Console 不应与数据面同进程暴露在业务网络里）；小规模部署可以 `zevroute serve --with-console` 单进程运行。文中单独写 `zevroute` 时指数据面（`serve`）。

**关键设计取舍：Console 与 `zrctl` 直接 import 数据面的 `config` 编译器和 `planner`**。这样"计划模拟器"显示的选路结果与线上执行逻辑是同一份代码，而不是 UI 侧的近似重写。

---

## 2. 领域模型

```
Provider 1──* Target *──* Stage *──1 Chain *──1 Scene
   │                                            │
   └─ credentials (refs, pool)                  ├─ contract (modalities, output schema)
   └─ fault_domain, limits, submit_semantics    ├─ budget, replay, priority
                                                ├─ variants (A/B / canary of chains)
                                                ├─ shadow rules
                                                └─ on_exhausted (终局兜底)
```

### 2.1 Provider（上游渠道）

一个可连通的上游端点 + 协议 + 凭据来源。

| 字段 | 说明 |
|---|---|
| `dialect` | 渠道类型（方言），引用内置或自定义方言，见 §2.8。决定鉴权、路径、请求/响应映射、流式格式、错误分类 |
| `base_url` | 仅 http/https，禁止 userinfo；不跟随重定向 |
| `credentials` | 凭据引用池，见 §2.6；**Release 里永远只出现引用，不出现密钥**（Console 录入的密钥进托管密钥库，§2.9） |
| `status` | `testing` / `shadow` / `canary` / `enabled` / `disabled`，上架生命周期，见 §2.9 |
| `tags` | 自由标签（如 `discount`、`official`、`region:us`），供场景用选择器自动纳入候选 |
| `priority` / `weight` | 被选择器纳入候选池时的默认优先级与权重（§2.9.3） |
| `fault_domain` | 故障域标签。同一请求内，一个故障域出现过载/不可用后，后续候选跳过同域渠道（多个"渠道"背后是同一家上游时尤为重要） |
| `submit_semantics` | `stateless`（默认，纯推理，重放只多花钱）/ `billed_once`（配额型渠道，重放会烧配额）/ `creates_job`（异步任务型，重放会产生重复任务）。用于收紧重放策略，见 §4.4 |
| `limits` | `max_concurrency`、`rpm`、`tpm`、窗口配额（如 `N req / 5h`），见 §4.2 L2 |
| `breaker` | 覆盖默认熔断参数，见 §5 |
| `cost` | 每百万 token 输入/输出单价（用于成本估算与看板，不参与正确性） |

### 2.2 Target（可路由目标）

`Provider × 上游模型 × 请求变换 × 能力集`。同一个 Provider 下同一模型可以有多个 Target（例如不同推理档位、不同分辨率参数）。

| 字段 | 说明 |
|---|---|
| `provider` | 引用 |
| `model` | 上游真实模型 ID |
| `capabilities` | `modalities: [text,image,audio,video]`、`json_schema`、`tools`、`reasoning`、`max_context`、`stream`、以及自定义标签（如 `media_resolution:medium`） |
| `transforms` | 有限的内置变换，**不做任意脚本**，见下表 |
| `class` | `latency_class`（fast/standard/slow）、`cost_class`（discount/standard/premium）— 把原本编码在渠道名里的"便宜慢档/优先档"变成可推理的属性 |
| `native` | 该目标接受的原生参数白名单（如 `media_resolution`、`thinking_budget`），见 §3.5 |

内置变换：

| 变换 | 说明 |
|---|---|
| `rename_model` | 逻辑模型 → 上游模型 ID |
| `drop_params` / `clamp_params` | 删除不支持的参数；截断上限（如 `max_tokens`） |
| `map_reasoning` | 统一推理参数 → 上游推理参数（档位 / token 预算互转） |
| `headers`（即 `set_headers`） | 注入**非密钥**请求头（如服务档位 `X-Traffic-Type: flex`）；Provider 与 Target 均可声明，Target 覆盖 Provider；密钥类头只能来自凭据池，校验时拒绝 |

### 2.3 Scene（业务场景）

| 字段 | 说明 |
|---|---|
| `budget_ms` | 场景总预算（绝对截止时间的上限）；调用方 `X-ZR-Deadline` 只能缩短不能延长 |
| `contract` | 允许的输入模态、是否要求结构化输出（JSON Schema）、是否流式；用于请求校验与输出校验 |
| `replay` | `full` / `definite_only` / `pre_submit_only`，见 §4.4 |
| `priority` | 准入优先级：`critical` / `standard` / `batch`。实现说明（M21）：调用方可用 `X-ZR-Priority` 指定本次请求的级别，上限为 `priority`（含规则覆盖后的值）与 `max_priority` 中较高者，越级按上限处理，未知值 400。生效级别用于准入、经方言 `priority` 发往上游（§2.8），并回显在 `X-ZR-Priority-Effective` 与 trace `priority` |
| `max_priority` | `X-ZR-Priority` 可请求的最高级别（默认等于 `priority`），见上 |
| `response` | `{model: upstream \| logical}`。实现说明（M21）：默认 `upstream`，即上游回答的模型名，与 M20 及之前的行为一致；`logical` 改写为请求的 `model`（缓冲体、每个流式 chunk、Embedding；兼容入口随之变化），请求未带 `model` 时不改。上游名总在 `X-ZR-Upstream-Model` 头里 |
| `callers` | 允许调用的调用方（可选，按 token/身份匹配） |
| `routing_key` | 粘性分桶键：`request_id`（默认）/ `header:X-ZR-Route-Key`（例如按用户粘性做 A/B） |
| `salt` | 分桶盐；改盐 = 全量重新分桶。**显式字段**，不再是隐式写死的命名空间前缀 |
| `hash` | 分桶算法，`zr_v1`（默认）或 `compat`（兼容既有系统的分桶结果），见 §3.4 |
| `rules` | 场景内匹配规则：按请求模型、调用方、请求特征选择不同的 chain 或覆盖参数，见 §2.7 |
| `chain` | 默认兜底链（有序 stages），没有规则命中时使用 |
| `prompt_variants` | 可选：`{<target>: {prompt: <名称>, mode: replace_system \| prepend_system \| append_system}}`，提示词正文放在文档顶层 `prompts: {<名称>: <文本>}`。某些渠道需要不同提示词才能达到同等效果时使用。提示词随 Release 携带，参与校验与 diff；每次尝试只改写发给该目标的请求，兜底到其他目标时仍是原始提示词 |
| `variants` | 可选：按百分比切流到不同 chain（灰度新渠道、A/B），见 §3.4 |
| `schedules` | 可选：按时间窗（时区 + busy/idle）覆盖候选权重 |
| `on_content_filter` | 上游安全拦截时 `terminal`（默认）或 `next` |
| `on_exhausted` | 终局兜底，见 §4.2 L6 |
| `shadow` | 影子流量规则，见 §7 |
| `max_peer_hops` | Stage 内换 target 的次数上限（整个请求累计，同 target 重试与对冲不计），见 §2.4 |
| `output` | 输出校验：`{schema: off \| observe \| enforce, max_errors}`。实现说明（M16）：请求带 `response_format: {type: json_schema}` 时，按其中的 `schema`（JSON Schema 2020-12，`$schema` 可另指草案；不加载外部 `$ref`，单个 schema 上限 256KiB，编译结果按内容哈希缓存）校验第一个 choice 的文本（容忍一层 ```json 代码块；以工具调用作答的不校验）。`observe` 只记录；`enforce` 下不符合或不是 JSON 记为 `schema_mismatch` 并兜底。流式请求不校验（记 `skipped`，原因 `stream`），无法编译的 schema 记 `unsupported` 且不影响结果。每次尝试的结果写进 trace（`schema: {result, errors: [{schema_path, keyword, missing}]}`，最多 `max_errors` 条，默认 3、上限 20；不含输出内容）并计入 `zevroute_output_schema_total{scene,target,result}` |

### 2.4 Chain / Stage（兜底链）

**Chain 是 Stage 的有序列表；Stage 是一组"等价"候选。** 同一 Stage 内的候选应能互相替代（同模型不同渠道、同能力不同 Key 池）；跨 Stage 意味着"降级"（换更稳的官方渠道、换小模型、换自托管）。

| Stage 字段 | 说明 |
|---|---|
| `name` | 例：`discount-pool` / `official` / `degraded` |
| `pick` | `weighted`（按权重 + 稳定哈希排序，默认，失败后按剩余权重继续尝试同层其他候选）/ `lane`（按桶**只选一个**候选，失败即离开本 Stage，用于"互斥车道"）/ `ordered`（按声明顺序）/ `hedged`（对冲，见 §4.5） |
| `candidates[]` | `{target, weight, adaptive: bool, spillover: target, fallback: {...}}` |
| `spillover_max_depth` | 让出的份额最多溢出几跳，默认 1，上限 4，见 §5 |
| `default` | 可选：权重总和不足 100%（或兼容分桶的模数）时余量的去处。可以是一个候选，也可以是 `skip`——余量请求**不在本 Stage 发起尝试**，直接进入下一 Stage（"本场景 30% 走折扣车道，其余走普通路由"） |
| `hash` | 可选：覆盖场景级分桶设置（§3.4），用于不同 Stage 需要不同分桶输入的情况 |
| `exclude_tried` | 默认 `true`：进入本 Stage 时剔除本请求已尝试过的目标与（可选）同一 `exclude_group` 的目标（"车道失败后普通路由不再选任何车道渠道"） |
| `attempt_timeout_ms` | 单次尝试上限（总时长） |
| `ttft_timeout_ms` | 首 token 超时（流式与非流式都适用：非流式按响应头到达计时） |
| `min_start_ms` | 剩余预算低于此值则不在本 Stage 发起新尝试 |
| `guarantee_ms` | 本 Stage 需要为自己保留的最少时间；**前序 Stage 的预留由后续 Stage 的 `guarantee_ms` 自动推导**，见 §4.3 |
| `max_attempts` | 本 Stage 最多实际发出的请求数（默认 = 候选数，上限 4） |
| `enter_on` | 从上一 Stage 进入本 Stage 的条件，默认 `{outcomes: [connect_failed, overloaded, unavailable, timeout, broken, invalid_output, schema_mismatch, upstream_auth]}`；可细化到状态码，见下 |
| `max_attempts_per_target` | 同一目标最多尝试次数，默认 1。>1 时按 `retry_on` 在预算内重试同一目标（仍受重放策略约束） |
| `retry_on` | 同目标重试条件，默认 `[connect_failed, overloaded]`；可加入 `timeout` 以兼容"超时后同渠道再试一次"的既有行为 |

**兜底条件可以细化到候选级与状态码级。** 候选可声明自己的 `fallback`，覆盖 Stage 的 `enter_on`（"某渠道失败了能否兜底"往往取决于是哪个渠道失败）：

```yaml
candidates:
  - target: flash@relay-b
    fallback:
      on_timeout: false            # 该渠道超时不兜底（例如下游已有幂等补偿）
      http_status: [429, 503]      # 只有这些状态码兜底；[] 表示任何 HTTP 错误都不兜底；省略 = 按 outcome 类判断
      on_other: true               # 非 HTTP、非超时的错误是否兜底
      reserve_ms: 0                # 覆盖后续 stage 的 guarantee 推导；0 = 本候选使用全部可用预算
      max_elapsed_ms: 3000         # 失败那次耗时不超过 3s 才换同 Stage 的其他候选；更慢的失败跳过本 Stage 余下候选
```

判定顺序：候选 `fallback` → Stage `enter_on` → 重放策略（§4.4）。三者都放行才进入下一候选 / 下一 Stage。

**按失败耗时分流（M17）。** "失败得快"（连接被拒、快速 503）通常说明换一个同级渠道就能成功；"失败得慢"（拖到接近超时才失败）再试同级渠道往往还是慢，应该直接去最终兜底。两种写法：

- 候选 `fallback.max_elapsed_ms: N`：该候选失败耗时超过 N 时，本 Stage 余下候选记 `skipped:elapsed_exceeded`，直接看下一 Stage 的 `enter_on`。
- Stage `enter_on` 可加 `"elapsed<N"` / `"elapsed>=N"`（毫秒，各至多一个），与 outcome 条件同时满足才进入；只写耗时条件时 outcome 用默认集合。outcome 不满足仍按原规则结束请求；**只有耗时条件不满足时跳过本 Stage**（候选记 `skipped:elapsed_exceeded` / `skipped:elapsed_below`），继续判断后面的 Stage。比较对象是上一次实际发出的尝试的耗时。
- 场景 `max_peer_hops: N`：整个请求在 Stage 内从一个 target 换到另一个 target 的次数上限（同 target 重试与对冲不计）；用完后本 Stage 余下候选记 `skipped:peer_hops_exceeded`，进入下一 Stage。`0` 表示 Stage 内不换 target。

```yaml
chain:
  - {name: primary, candidates: [{target: flash@relay}]}
  - {name: peer,  enter_on: [overloaded, unavailable, connect_failed, "elapsed<3000"], candidates: [{target: flash@relay-b}]}
  - {name: final, candidates: [{target: flash@official}]}   # 慢失败跳过 peer 直接到这里
```

### 2.5 Request Features（请求特征）

执行前从请求体一次性抽取，作为资格过滤输入：输入模态集合、图片/视频/音频数量、是否带 `tools`、是否要求 `response_format=json_schema`、推理参数、估算输入 token、是否流式、调用方标识。抽取结果写入 trace，便于解释"为什么这个渠道被跳过"。

### 2.6 Credential Pool（凭据池）

- 引用形式：`env://NAME`、`file:///run/secrets/x`、扩展接口 `CredentialProvider`（K8s Secret 挂载、Vault、外部密钥服务）。
- 一个 Provider 可挂多把 Key：`[{ref, weight}]`，可按 `schedules` 在 busy/idle 时段使用不同 Key 组。
- **Key 级冷却**：某 Key 返回 429/401/403 时只冷却这把 Key（带 `Retry-After` 则尊重），同 Provider 其余 Key 继续服务 —— 这是 §4 中的 L3。
- 日志/trace 只记录 Key 别名，不记录值。
- 实现说明（M21）：provider 配了 `key_base_url_hosts` 时，凭据值可以是 `{"key", "base_url"}`，用这把 Key 的请求发往 `base_url`（每次请求解析，Key 与地址一起轮换）。`base_url` 必须是 http(s)、不带用户信息 / 查询 / 片段，主机为 provider `base_url` 的主机或列表中的一项；provider 是 https 时不能降为 http。不满足的 Key 视为不可解析，池里其他 Key 继续服务。模型列表与显式上下文缓存也用这把 Key 的地址，缓存键随地址区分。没配列表时 JSON 值原样作为凭据。

### 2.7 Scene Rules（场景内匹配规则）

场景是路由主键，但同一场景内仍可能因**请求模型、调用方、请求特征**而需要不同策略（例如同一个分析场景，新模型可以走折扣渠道、旧模型只能走官方；某个调用方需要更短预算）。用场景内的有序规则表达，**第一条命中生效**：

```yaml
scenes:
  post-analysis:
    rules:
      - name: new-model-high-res
        match: {model: [flash-3.8], features: {native.media_resolution: [medium]}}
        chain_ref: post-analysis-relay-first
      - name: legacy-model
        match: {model: ["flash-2.*"]}
        chain_ref: post-analysis-official-only
      - name: batch-caller
        match: {caller: [svc-batch-backfill]}
        override: {budget_ms: 380000, priority: batch}
    chain: [...]                     # 默认链
```

| 匹配维度 | 来源 | 匹配方式 |
|---|---|---|
| `model` | 请求 `body.model`（规范化：小写、去 `provider/`、`models/` 前缀） | 精确或 glob |
| `caller` | 鉴权得到的调用方身份，或可信的 `X-ZR-Caller` | 精确 |
| `features.*` | §2.5 抽取的特征（模态、是否 JSON、是否流式、原生参数） | 枚举 / 布尔 |

命中后可以：`chain_ref` 换整条链；`override` 局部覆盖场景字段（`budget_ms`、`priority`、`replay`、`on_exhausted`、单个 stage 的候选权重）。**覆盖是显式字段级替换，不做隐式深合并**——"某层只改了一个 flag，结果把别的字段清掉了"这类问题从模型上杜绝。

此外提供**全局模型规则** `model_rules`（与 §2.9.4 的模型能力库配合）：按模型声明它在哪些目标上可用（`model: flash-3.8 → targets: [...]`），作为所有场景的资格过滤底线。未知模型可以配置 `unknown_model: {targets: [...]}`（例如只允许官方渠道），避免新模型被路由到尚未验证的渠道。实现说明（M13）：`model_rules: [{model: <glob>, targets: [<名字或 glob>]}]` 按序匹配请求模型（与 `match.model` 相同的归一化：小写、去掉 `models/` 等前缀），第一条命中的决定可用 Target；`unknown_model: {targets: [...]}` 用于没有规则命中的模型，不配时不限制。每个 `targets` 项须至少匹配一个 Target，同一模型 glob 不能重复。规划器在每个候选（含 `force_target` 与 `spillover`）上检查，剔除原因为 `ineligible:model_rule` / `ineligible:unknown_model`。请求不带模型名时不受限；影子规则不受限（影子目标是显式的评估对象）。

### 2.8 Dialect（协议方言）：厂商差异用数据描述

网关内核只实现**协议族**（编解码、流式解析、Outcome 映射的骨架）：

| 协议族 | 覆盖 |
|---|---|
| `openai_chat` | OpenAI 兼容的绝大多数厂商、聚合商、转售渠道、自托管推理（vLLM / SGLang / Ollama 等） |
| `anthropic_messages` | Messages 风格 API |
| `gemini_generate` | generateContent 风格 API（含云厂商托管版本） |
| `generic_json` | 任意"JSON 进 JSON 出"的 HTTP API，全部靠方言映射 |

**方言 = 协议族 + 一份声明式差异描述**。内置方言目录随版本发布（数据文件 `catalog/dialects/*.yaml`），用户可在 Release 中自定义或覆盖：

```yaml
dialects:
  relay-native-gemini:                    # 例：某转售渠道用 Gemini 原生协议，但模型要加专用前缀、鉴权用自定义头
    family: gemini_generate
    endpoint:
      path: "/v1beta/models/{model}:generateContent"
      stream_path: "/v1beta/models/{model}:streamGenerateContent?alt=sse"
    auth: {type: header, name: X-Api-Key}           # bearer | header | query | basic | sigv4 | google_sa | azure | none
    headers: {X-Client: zevroute}
    model: {template: "relay-prefix/{model}"}
    request:                                        # 有序映射操作；路径语法为 JSON path 子集
      - {op: move,    from: "$.zr_native.media_resolution", to: "$.generationConfig.mediaResolution", map: {medium: MEDIA_RESOLUTION_MEDIUM}}
      - {op: delete,  path: "$.generationConfig.seed"}
      - {op: default, path: "$.generationConfig.maxOutputTokens", value: 8192}
      - {op: set,     path: "$.safetySettings", value_ref: presets/safety-relaxed.json, when: "scene.tags.exists(t, t == 'moderation')"}
    response:
      usage: {input: "$.usageMetadata.promptTokenCount", output: "$.usageMetadata.candidatesTokenCount"}
      request_id_header: x-request-id
    stream: {format: sse}                           # 三大协议族的事件结构内置；位置声明（text / usage / done_when）只用于 generic_json
    errors:                                         # 有序规则，第一条命中生效；条件用 CEL（沙箱、有界）
      - {when: "status == 429 || body.contains('RESOURCE_EXHAUSTED')", outcome: overloaded, retry_after: header.retry-after}
      - {when: "status == 400 && body.contains('cachedContent')", outcome: cache_invalid}
      - {when: "body.matches('(?i)safety|blocked|prohibited')", outcome: content_filtered}
      - {when: "status >= 500 || (status == 200 && body.contains('\"code\":503'))", outcome: unavailable}   # 识别"200 包着 503"
    media: {accepts: [file_uri, https_url, inline_base64], max_inline_bytes: 20MiB}
    models_endpoint: {path: "/v1beta/models", list: "$.models[*].name", strip_prefix: "models/"}
```

| 方言能力 | 说明 |
|---|---|
| `endpoint` | 路径模板（非流式 / 流式分别声明），可用 `{model}`、`{api_version}` 等变量 |
| `auth` | 内置鉴权方式：Bearer、自定义头、查询参数、Basic、云厂商签名（SigV4）、服务账号 OAuth（自动换取并缓存短期令牌）、Azure 风格（key + api-version）；凭据值来自 §2.6 凭据池。实现说明（M7）：服务账号为 `service_account`（JSON 密钥文件 → RS256 JWT bearer 断言，RFC 7523）与 `client_credentials`（client id + secret，`client_auth: body` 或 `basic`），可配 `token_url`（可用方言变量）、`scope`、`audience`；token 按"凭据 + token 地址 + scope"缓存，同一份凭据同时只有一次换取，剩余寿命 1/5（10 秒 ~ 5 分钟）时提前刷新，刷新失败而旧 token 未过期时继续使用。换取被拒（4xx）记 `upstream_auth`（冷却凭据并换 Key，30 秒内不重试），授权服务器 429 记 `overloaded`，不可达或 5xx 记 `connect_failed`（请求未发往模型上游）；trace 只记 OAuth 错误码。M9 内置 `sigv4`（`service`、`region` 可用方言变量；凭据为访问密钥对，可带会话令牌）：在插件钩子之后对最终请求签名，请求体含暂存媒体时流式计算 SHA-256；非 S3 服务按 AWS 规则对路径段严格编码后二次编码签名；凭据格式错误记 `upstream_auth` 且不发出。与对象存储共用 `internal/sigv4` |
| `model` | 模型名模板（加前缀、换命名空间） |
| `request` / `response` | 有序映射操作：`set` / `default` / `rename` / `move` / `delete` / `map`（枚举转换）/ `template`；可带 CEL 条件。实现说明（M21）：`gemini` 协议族在映射操作和原生参数之后清理最终请求体：去掉只有 `text: ""` 的 part、因此变空的 content，以及只剩空 part 的 `systemInstruction`；带其他字段（如 `thoughtSignature`）的 part 保留 |
| `stream` | `sse`（OpenAI / Messages / Gemini 三种事件结构内置）/ `ndjson`；可声明增量文本、用量、结束条件的位置。实现说明（M9）：`format: aws_eventstream` 读取 AWS 二进制事件流（校验 prelude 与消息 CRC32，事件载荷直接或经 `bytes` 字段 base64 携带协议族事件，异常转换为协议族错误事件：限流类为 `overloaded`，其余为 `unavailable`）；M11 实现 `format: ndjson`（每个非空行一个 JSON 事件，单行上限 16MiB；三大协议族每行是该协议族的事件，`generic_json` 每行是一个流事件），以及 `generic_json` 的流字段位置：`text`（增量文本，必填）、`finish_reason`（经 `response.finish_map`）、`usage`（取最后值）、`done_when`（CEL，变量 `event` 为当前事件，缺字段视为未结束）。结束判定依次为 `done_when`、结束原因、EOF；声明了结束标记却先到 EOF 记断流。首个文本前的 `error` 事件按内容分为 `overloaded` / `content_filtered` / `unavailable` 并兜底 |
| `schema_lowering` | 发往上游前改写调用方的响应 schema（`openai` / `gemini` 协议族）。实现说明（M16）：`ops` 可选 `drop_unique_items`、`nullable_union`（`type: [T, "null"]` 与 `anyOf/oneOf [S, {type: null}]` → `T` + `nullable: true`）、`strip_null_enum`、`numeric_enum_to_range`（全数字 `enum` → `minimum` / `maximum`），`drop_keywords` 删除任意关键字（不能删 `type` / `properties` / `items`）；只沿子 schema 递归，属性名与 `enum` / `const` 的值不会被当成关键字。`gemini` 协议族可设 `field: responseSchema`（默认 `responseJsonSchema`），降级后仍含 `additionalProperties` 的 schema 一律放进 `responseJsonSchema`。输出校验始终用原 schema。内置方言不带默认降级 |
| `priority` | 优先级档位：`header` 或 `field`（二选一）承载档位值，`values` 为级别 → 档位值，`traffic_header` / `traffic_field` 读上游回报的流量类型。实现说明（M21）：档位值按 target `priority_values` → provider `priority_values` → 方言 `values` 取第一个有值的；没有值不发送。`field` 在映射操作之后写入，不作用于 Embedding。`traffic_field` 只在缓冲响应上读；流式只读 `traffic_header`。内置 `openai` / `anthropic`（`service_tier`）与 `vertex-gemini`（`X-Vertex-AI-LLM-Request-Type`）只声明位置，不带档位值。attempt 记录 `tier` 与 `traffic_type`，后者通过 `X-ZR-Upstream-Traffic-Type` 回显 |
| `errors` | 状态码 + 响应头 + 响应体 → Outcome 的有序规则（含"HTTP 200 但响应体里是错误"的识别），`retry_after` 来源 |
| `rate_limit_headers` | 解析剩余额度头，提前冷却（可选） |
| `media` | 渠道接受的媒体形式与大小上限，决定预处理输出（§8.3） |
| `models_endpoint` | 拉取上游模型列表的方式，供上架时自动发现模型 |
| `context_cache` | 显式缓存的创建/引用/删除接口描述（§8.2），不支持则省略 |

**内置统一的内容安全关键词表与错误码表**，方言只写差异，避免各渠道各维护一份、互相漂移。

**沙箱插件兜底**：方言描述不了的情况（非常规签名算法、异步任务轮询、多步握手），用 WebAssembly 插件（纯 Go 运行时 wazero 加载）实现 `transform_request` / `transform_response` / `classify_error` / `sign`。插件文件随 Release 引用（存对象存储或 etcd，按内容哈希校验），运行在无网络、限内存、限时间的沙箱里。**新增插件也不需要重新构建或重新部署网关**。

实现约定（M3）：
- 插件以 sha256 标识。字节默认分块存放在 etcd 的 `/config/plugins/<sha256>` 下，由 `zrctl plugin push` 写入；也可以用 `url` 指向 https:// 或 file:// 地址。
- Release 生效前，必须加载完它引用的所有插件并通过哈希校验，否则拒绝这个 Release。拉取过的插件按哈希缓存在本地，供 LKG 冷启动使用。
- ABI：模块导出 `memory`、`zr_alloc` 和 `zr_<hook>(ptr, len) -> i64`，输入和输出都是 JSON，详见 `internal/plugin`。
- 失败语义：请求侧钩子失败记为 `skipped`，可以安全兜底；`transform_response` 失败记为 `invalid_output`；`classify_error` 失败时退回声明式错误规则。

实现约定（M5）：
- `generic_json`：上游请求体从 `{}` 开始，方言 `request` 操作从中立视图 `$.zr_input`（`model`、`system`、`prompt`、`text`、`messages`、`max_tokens`、`temperature`、`top_p`、`stop`、`json`、`stream`）拷贝字段；只有该协议族可以读取 `$.zr_input`。响应用 `response.text`（多值按顺序拼接）、`finish_reason` + `finish_map`、`usage` 读取，转成 `chat.completion`。必须声明 `endpoint.path` 和 `response.text`；不带工具（`ineligible:tools`）。声明 `stream.text` 后可流式（`$.zr_input.stream` 供映射操作设置上游的流式开关，`endpoint.stream_path` 可选），否则流式请求判为 `ineligible:stream`。
- 内置厂商方言 `deepseek`、`dashscope`、`moonshot`、`zhipu`、`mistral` 均 `extends: openai`，只补错误规则：余额耗尽 / 欠费 → `upstream_auth` 并冷却当前 Key 1 小时，审核拒绝 → `content_filtered`，限流 / 过载 → `overloaded`。

**方言不允许**：任意网络访问、读取环境变量、读取其他渠道的凭据、修改 Outcome 表以外的执行器行为。

### 2.9 Vendor 上架：在 Console 里直接接入渠道

目标体验：**选渠道类型 → 填地址和密钥 → 拉模型 → 一键测试 → 发布，全程不改代码、不重新部署，数据面秒级生效。**

#### 2.9.1 上架流程

```
① 新建渠道        选内置方言模板（或自定义方言），填 base_url、密钥（可粘贴多行=多把 Key）、
                  故障域、submit_semantics、tags、成本单价（可从模型能力库带出）
② 模型            自动拉取上游模型列表（models_endpoint）或手填；勾选要上架的模型；
                  设置模型映射（逻辑模型 → 上游模型名），自动生成对应 Target
③ 能力            从模型能力库预填（模态、上下文、JSON、工具、推理）；可手改
④ 一键测试        对每个 Target 跑一致性探测（§2.9.2），未通过的能力自动从 capabilities 去掉
⑤ 状态            testing（不接流量）→ shadow（自动加入匹配场景的影子采样，对比质量）
                  → canary（按选择器入池，权重上限受控，默认 ≤ 5%）→ enabled
⑥ 发布            Console 基于当前 active Release 生成新 Release，展示 diff，校验通过后一键发布（CAS）
⑦ 下架            置 disabled 或删除；被场景显式引用时阻止删除并列出引用方
```

每一步都对应 `zrctl` 命令（`zrctl provider add/test/promote/disable`），Console 与 CLI 共用同一套校验与发布逻辑。

#### 2.9.2 一致性探测（Conformance Probe）

上架测试不是只发一句"hi"，而是逐项验证网关依赖的行为，结果存档并展示在渠道详情页：

| 探测项 | 验证内容 |
|---|---|
| 鉴权 | 正确密钥 200；错误密钥被映射为 `upstream_auth` |
| 非流式 | 正常返回、用量字段可解析 |
| 流式 | 首事件到达、增量可解析、正常结束；TTFT 记录 |
| JSON / Schema | 结构化输出是否被遵守 |
| 工具调用 | 可选 |
| 多模态 | 按声明的模态各发一个小样本（图片 / 音频 / 视频），验证接受的媒体形式 |
| 原生参数 | 对 `native` 白名单中的参数验证"被接受且生效"（非法取值应返回参数错误） |
| 错误映射 | 故意发送超长 / 非法请求，验证被映射为 `request_invalid` 而不是 `unavailable` |
| 延迟基线 | 小样本 P50 / P95，作为 `attempt_timeout` 的参考 |

探测会产生少量真实调用费用，Console 会提示，并支持只测选定项目。探测结果不改变任何流量，只决定能力声明与是否允许晋级。

实现约定（M6）：
- 模型列表：网关管理端点 `POST /admin/models {"provider"}` 用渠道 Key 池里的一把 Key、按方言的鉴权方式调用 `models_endpoint`，用 `list` 路径（可带 `[*]`）取出 id，去掉 `strip_prefix`，去重排序后返回；只有网关能解开托管密钥，所以 `zrctl provider models` 与 Console 都经由在线网关调用。错误信息里不出现 Key。`models_endpoint` 随 `extends` 继承，子方言可用 `{disabled: true}` 关闭（`azure-openai` 如此，其 Target 是部署名）。
- 发现结果标出已有 Target 与能力库条目；按模型添加 Target 时能力从能力库预填。渠道处于 `enabled` / `canary` 时添加需要显式 `force`（Console 需管理员），因为标签选择器可能在探测前就选中新 Target。`provider add` 允许不带模型。
- 多模态探测（`image` / `audio` / `video`）：分别发送 32×32 内联 PNG、0.5 秒 16 kHz 单声道 WAV（`input_audio`，440 Hz 正弦波，代码生成）、1 秒 64×64 H.264 MP4（`video_url` data URL，约 2 KB，随二进制内嵌）；只对声明了相应模态的非 Embedding、非 `generic_json` Target 执行，失败时晋级去掉该模态。协议族无法表达该模态（例如 Anthropic 的音频 / 视频）时不发出请求，结果注明"方言无法发送"。样本只验证上游接受该输入，不评估理解质量。
- 原生参数探测（`native`）：白名单每个参数单独发一次请求，取白名单第一个值；不限取值的参数用内置样例值（`thinking_budget`、`media_resolution`、`reasoning_effort`、`task_type`、`top_k`、`seed`），没有样例值的只报告未检查。当前只验证"被接受"，不验证"生效"。失败的参数记入 `failed_keys`，晋级时从白名单移除。

#### 2.9.3 选择器：新渠道自动入池

为了"上架即可被场景使用"而不必逐个场景改配置，Stage 的候选除了显式列出 Target，还可以用**选择器**：

```yaml
chain:
  - name: discount
    select: {model: flash-3, tags: [discount], status: [enabled, canary]}
    pick: weighted
  - name: official
    select: {model: flash-3, tags: [official]}
```

- 选择器在 **Release 编译期**展开成具体候选（请求路径上没有额外开销）；Plan Simulator 与 Release diff 会显示展开结果，"新上架的渠道会进入哪些场景"一目了然。
- 候选的优先级与权重取渠道（或 Target）上的 `priority` / `weight`：**同一选择器内，高优先级的一组先尝试，同优先级按权重分流**；场景可以用 `weights` 覆盖。
- `canary` 状态的渠道在每个池子里的份额被 `canary_max_share`（默认 5%）封顶。
- 资格过滤、熔断、开关、故障域等规则对选择器展开的候选完全一样。
- 场景也可以继续显式列 Target，选择器与显式候选可混用；需要严格控制的场景（例如配额型渠道）建议显式列出。

#### 2.9.4 模型能力库

`catalog/models/*.yaml` 内置常见模型的能力、上下文长度、参考单价、推荐推理参数映射；Console 可编辑并随 Release 发布。上架时据此预填 Target，探测结果再修正。未知模型默认只声明文本能力，需要人工确认。

#### 2.9.5 托管密钥库

为了在 Console 里直接粘贴密钥上架，提供托管密钥库（`secret://<id>`），与 `env://`、`file://` 并存。**默认实现只依赖 Go 标准库和 etcd，不依赖任何云厂商或外部密钥服务**；外部服务只是可选插件。

**默认方案：非对称封存（sealed secrets）**

```
zrctl secrets init
  → 生成 X25519 密钥对
  → 公钥写入 etcd  /zevroute/v1/secrets/_keys/<kid>.pub
  → 私钥输出到本地文件（0600），由部署方挂载给 zevroute（K8s Secret / Docker secret / 主机文件）

Console 录入密钥：用公钥加密（HPKE, RFC 9180：X25519 + HKDF-SHA256 + ChaCha20-Poly1305，
                 附加数据绑定 secret_id 与 kid，防止密文被挪用到别的条目）
                 → 写入 /zevroute/v1/secrets/<id>   {kid, ciphertext, last4, created_by, created_at}
zevroute 使用密钥：   watch /zevroute/v1/secrets/ → 用私钥解密 → 仅在内存中持有明文
```

| 被攻破的组件 | 后果 |
|---|---|
| 只有 etcd（数据泄露 / 备份泄露） | 只拿到密文，**无法解密** |
| Console（含其服务账号） | **无法读出任何已有密钥**——Console 只有公钥；能做的最坏操作是新增或覆盖条目，由角色权限、双人审批（可选）与审计约束 |
| `zevroute` 所在主机 | 可拿到全部密钥——网关必须使用密钥，这一点任何方案都无法避免；按普通生产主机加固 |

运维要点：

- **私钥丢失 = 托管密钥全部作废**，需要重新录入（上游 Key 本身不受影响）。`zrctl secrets init` 会明确提示备份私钥。
- **轮换主密钥对**：`zrctl secrets rotate` 生成新 `kid`，`zevroute` 同时加载新旧私钥；在持有旧私钥的环境中运行 `zrctl secrets reseal` 把条目重新封存到新公钥，完成后移除旧私钥。
- **轮换上游 Key**：添加新 Key → 观察 → 禁用旧 Key，全程是 Key 池操作，与主密钥无关。
- 热更新：`zevroute` watch 密钥前缀，新增或修改密钥不需要重启。
- 发布校验会检查 Release 引用的 `secret://<id>` 存在；密文不进入 Release。
- etcd RBAC：`zevroute` 对 `/zevroute/v1/secrets/` 只读，Console 可写，其他身份无权限。

**可选插件 `KeyProvider`**（社区维护，按需启用，均不是必需依赖）：私钥改由外部服务保管并执行解密，例如 HashiCorp Vault Transit、各云厂商的 KMS。启用后 `zevroute` 不再需要挂载私钥文件，其余流程不变。

**也可以完全不用托管密钥库**：`secrets.managed: false` 时 Console 的渠道向导只接受 `env://` / `file://` / 外部引用，适合"任何密钥都不能经过网关控制面"的组织。代价是上架新 Key 需要先在部署侧放好密钥文件。
- **Key 自动禁用**：同一把 Key 在窗口内连续 `upstream_auth`（401/403）或明确的"余额不足"错误（方言错误规则可标记 `key_exhausted`）超过阈值时，置为 `auto_disabled` 并告警，需人工恢复；同渠道其余 Key 继续服务。
  - 实现说明（M12）：停用由运维开关 `disable_key`（`provider` + `key` 别名，fail_closed，无 TTL）承载，复用开关的 watch、审计与 Console/`zrctl` 删除流程；开关 id `key-<sha256(provider|key) 前 8 字节>`，多实例同时触发时写同一个 key。
  - 计数：渠道 `key_auto_disable: {failures, window_ms, off}`，默认 5 次、10 分钟。成功清零。前一次失败的 Key 冷却结束后超过 `window_ms` 才来的失败重新计数，因此冷却 1 小时的余额耗尽也能累计。计数在实例内存中，不共享。
  - 保护：渠道最后一把可用 Key 不自动禁用（全体 Key 同时失败通常是上游鉴权故障），只冷却并计数 `zevroute_key_auto_disable_spared_total`。写开关期间（至多 1 分钟，开关到达后即以开关为准）该 Key 已不参与选择。
  - 告警：`zevroute_key_auto_disabled_total{provider,key}` 与 error 日志；没有 etcd（仅 bootstrap 文件）时不启用。

#### 2.9.6 发布与安全约束

- 渠道变更走 Release（自动生成、展示 diff、CAS 发布、可回滚），与场景策略变更同一条链路，保证引用一致与可审计；数据面 watch 到即生效。
- Release 体积：渠道、方言、提示词变体增多后可能超过单个 etcd 值的上限，Release 拆为 `/zevroute/v1/config/releases/<id>/{catalog,scenes,prompts,plugins}` 多个 Key，在**同一个事务**里写入，active 指针最后更新。
- 角色：`operator` 可新建渠道并测试、置 `testing` / `shadow`；晋级到 `canary` / `enabled` 与发布需要 `admin`（或可配置的双人审批）。
- 新渠道默认 `submit_semantics: stateless`、`status: testing`，不会在没有人确认的情况下接收真实流量。

---

## 3. 请求生命周期与选路

### 3.1 接口契约

主协议：OpenAI Chat Completions 兼容。

```
POST /v1/chat/completions
Authorization: Bearer <caller token>
X-ZR-Scene: comment-moderation          # 必填（也可在 body.metadata.scene）
X-ZR-Request-Id: <caller id>            # 可选；不传则生成。用于粘性分桶与 trace
X-ZR-Deadline: 2026-12-17T10:00:03.500Z # 可选；或 X-ZR-Timeout-Ms
X-ZR-Route-Key: user-123                # 可选；scene.routing_key=header 时用于粘性
```

- `body.model` 是**逻辑模型**：参与场景规则匹配（§2.7）与全局模型资格过滤，最终发给上游的模型由目标的 `rename_model` 决定。场景可设 `model: fixed` 忽略请求模型、完全由场景决定。
- 其他接入格式（原生参数透传、既有系统的私有请求格式）见 §3.5。
- 响应头：`X-ZR-Request-Id`、`X-ZR-Target`、`X-ZR-Stage`、`X-ZR-Attempts`、`X-ZR-Fallback: 0|1`、`X-ZR-Release`。
- 错误体统一：

```json
{"error": {"code": "routes_exhausted", "message": "...", "retryable": false,
           "request_id": "…", "attempts": [{"target":"a","stage":"pool","outcome":"timeout","ms":8000}]}}
```

`retryable=true` **只**在确定没有任何上游生成过内容时出现，调用方据此决定能否重试，避免把"上游可能已生成"的请求再次提交。分两种：

- **请求从未提交到上游**（准入拒绝、所有候选在发送前被过滤）：可以换实例重试。
- **只是暂时没有容量**：返回 429 并带 `Retry-After`，等过这段时间再重试，换实例没有用。条件是至少一个目标因过载不可用，且没有任何上游可能处理过这个请求。过载包括：上游答复 `overloaded`；Key 因过载在冷却；熔断器因过载打开；Provider 并发占满。`Retry-After` 取最早恢复的那个目标，向上取整到秒。错误码仍区分来源：`upstream_overloaded`（试过上游）、`routes_exhausted`（全部在发送前跳过）、`admission_rejected`（本实例准入拒绝）。

**其他入口协议（M6）**：入口只做格式转换（`internal/compat`），路由、兜底、影子、指标与 trace 都复用聊天请求的同一条路径。

- `POST /v1/messages`（Anthropic 兼容）：请求转成聊天请求（system → system 消息；文本 / 图片 / 文档块 → 对应内容片段；`tool_use` → `tool_calls`；`tool_result` → `role: tool` 消息，排在同一用户轮的其他内容之前；`thinking` → `zr_native.thinking_budget`）。非流式响应、SSE 事件（`message_start` … `message_stop`，工具参数为 `input_json_delta`）和错误体都转回 Messages 格式；上游流没有 `[DONE]` 但已给出结束原因时正常收尾，否则以 `event: error` 结束。鉴权额外接受 `x-api-key`。
- `POST /v1/responses`（Responses 兼容，无状态子集）：`instructions` → system；`input` 条目按顺序展开，相邻的 `function_call` 合并为同一个 assistant 轮，`function_call_output` → `role: tool`；`text.format` → `response_format`；`reasoning.effort` → `zr_native.reasoning_effort`。网关不保存响应，`previous_response_id` / `conversation` / `item_reference` / `file_id` 一律拒绝。流式事件按输出条目依次 `added` → 增量 → `done`，最后 `response.completed`（或 `response.incomplete`），中途出错为 `response.failed`。

**Embedding（M5 已实现）**：`POST /v1/embeddings`，请求与响应都是 OpenAI 格式（`input` 为字符串、字符串数组或 token 数组，`dimensions`、`encoding_format: float|base64`）。约定如下：

- 场景声明 `contract.operation: embeddings`（默认 `chat`），Target 声明 `capabilities.embedding: true`。发布校验要求 Embedding 场景能到达的目标都是 Embedding 模型，聊天场景反之（选择器选出的候选由 planner 按请求过滤，跳过原因 `ineligible:embeddings` / `ineligible:chat`）。端点与场景不符时返回 400 `operation_mismatch`。
- Embedding 场景不允许 `json_output`、`prompt_variants`、`shadow`、`context_cache` 和带预处理器的目标；不流式。
- 协议族：`openai` 原样转发到 `{base_url}/embeddings`；`gemini` 转成 `:batchEmbedContents`（仅文本输入，token 数组跳过该目标），`zr_native.task_type` / `title` 经白名单映射；`anthropic` 没有 Embedding，跳过该目标。方言 `endpoint.embeddings_path` 可改路径，`gemini` 协议族的 `endpoint.embeddings_format: predict` 改用云平台的 `:predict`（`instances` / `predictions`，用量取 `statistics.token_count`；M15，内置 `vertex-gemini` 使用）；方言 `request` 映射操作描述的是聊天请求体，Embedding 请求不执行；错误规则照常生效。
- 响应校验：向量个数等于输入个数、每个下标恰好一次、向量非空，请求了 `dimensions` 时维度一致；否则记 `invalid_output` 并兜底。跨协议兜底时按调用方的 `encoding_format` 输出（base64 为小端 float32）。
- 一致性探测对 Embedding 模型执行 `auth`、`embed`、`latency`，聊天专属项跳过。

### 3.2 处理管线

```
1 auth            调用方身份；未知/无权场景 → 401/403
2 deadline        deadline = min(now + scene.budget_ms, caller deadline − 300ms skew)
3 admission       L1 准入（全局/场景并发、优先级、排队上限受 deadline 约束）
4 features        抽取请求特征；对照 scene.contract 校验（不符 → 400 request_invalid）
5 plan            planner(snapshot, scene, features, switches, health, now) → AttemptPlan
6 execute         executor 逐 stage、逐候选尝试；统一 outcome 分类 → 决定 next/stop
7 validate output 不是合法 JSON（contract.json_output）→ invalid_output；不符合调用方 schema（output.schema: enforce）→ schema_mismatch；均可进入下一候选
8 respond         非流式：完整写回；流式：首字节后即"提交"，之后不再切换
9 record          attempt trace → ring buffer + 结构化日志 + 指标；影子流量异步派发
```

### 3.3 Planner：从场景到 AttemptPlan

Planner 是**纯函数**（输入快照 + 请求 + 时间 + 健康状态，输出计划），这是计划模拟器和单测的基础。

```
chain   = pickVariant(scene, hash(salt, routing_key))          # A/B / 灰度
for stage in chain.stages:
  cands = stage.candidates
        − 被运维开关禁用的 target/provider            (reason: switch_disabled)
        − 资格不符 (features ⊄ target.capabilities)   (reason: ineligible:<cap>)
        − 熔断 OPEN 的 target                         (reason: breaker_open)
        − 配额/限流已满                                (reason: quota_exhausted)   # 发送前再检查一次
  weights = applySchedule(stage, now) × adaptiveFactor(target)   # 自适应把份额让给 spillover
  order   = weightedStableOrder(cands, weights, hash(salt, routing_key, stage.index))
  plan.append(stage, order, skipped_with_reasons)
```

**优先级（从高到低）**，全部集中在 planner 一处，不再散落在文档里：

1. 运维开关 `force`（强制某场景走某 target，仍需通过资格校验）
2. 运维开关 `disable`（target / provider / model / stage 级禁用）
3. 调用方强制（仅 `scene.allow_force=true`，且必须有资格）
4. 场景规则（§2.7，按模型 / 调用方 / 特征选择 chain 或覆盖字段）
5. 场景 variant（按分桶）
6. 场景 schedule（按时间窗覆盖权重）
7. 自适应因子（熔断 RAMPING 期间的份额缩放）
8. Stage 声明的静态权重

完整的选路伪代码在 `chain = pickVariant(...)` 之前先执行 `chain = matchRule(scene, features) ?? scene.chain`。

资格不符的候选**直接剔除并把份额按比例分给同 Stage 其余候选**；若整个 Stage 无候选则跳过该 Stage（记录 `stage_skipped: no_eligible`）。

### 3.4 分桶

`bucket = uint32(sha256(salt + ":" + purpose + ":" + routing_key)[0:4]) mod 10000`（万分位，支持 0.01% 灰度）。`purpose` 区分 variant / stage 排序 / shadow，彼此独立，避免"进入灰度的请求恰好也全部被影子采样"这类相关性。

**兼容分桶 `hash: compat`**：迁移期需要保证"同一请求在新旧系统落在同一个桶"，才能按场景逐步切流而不让流量分布跳变。兼容模式允许声明输入模板与模数：

```yaml
hash:
  mode: compat
  input: "{caller}:{scene}:{request_id}"   # 可用变量：caller / scene / model / request_id / route_key / 常量前缀
  modulus: 100
  algo: sha256_be32                          # sha256 取前 4 字节大端无符号整数
```

兼容模式下的权重仍按百分比解释（总和 ≤ 模数，余量归 Stage 的 `default`：某个候选或 `skip`），与"百分比 + 默认渠道"的配置一一对应。既有系统在不同决策点使用不同哈希输入时（车道选择、普通分流、端点选择、影子采样各一套），在对应 Stage / 影子规则上用 `hash` 分别声明。迁移完成后可切回 `zr_v1`（需接受一次重新分桶）。

### 3.5 接入格式与原生参数

1. **OpenAI Chat 兼容**（主协议）。
2. **原生参数透传**：厂商特有的生成参数放在 `body.zr_native`（或标准 `extra_body`）里，例如 `{"media_resolution": "medium", "thinking_budget": 1024, "safety_threshold": "block_only_high"}`。网关做三件事：
   - 抽取为请求特征，参与资格过滤（只有 `target.native` 白名单包含该参数及取值的目标才有资格，例如"仅 3.8 + medium 可走某渠道"）；
   - 只把目标声明支持的参数交给方言映射成上游原生字段；
   - 兜底到其他目标时**原样保留**原生参数与原始媒体引用。
3. **自定义接入编解码 `IngressCodec`**：在独立路径（如 `/v1/ingress/<codec>`）接收既有系统的私有请求/响应格式，转换为内部统一请求，返回时再转回原结构（含原有错误类型字段）。用于迁移期调用方零改动接入，编解码器是代码插件而非配置。

---

## 4. 多层兜底体系（核心）

### 4.1 设计原则

1. **越早兜底越便宜**：能在发送前剔除的，绝不发出去再失败（L2 发生在 L4/L5 之前）。
2. **一个绝对截止时间**：任何一层都不得重置预算；每层只能在剩余预算里切片。
3. **一套 Outcome 分类决定一切**：重试、切换、降级、计入熔断、返回码，全部从同一张表推导（§4.4）。
4. **重放安全优先于成功率**：已提交且结果不明的请求，是否允许换渠道重放，由 `scene.replay ∧ provider.submit_semantics` 共同决定，默认可解释、可审计。
5. **兜底可观测**：每一跳写入 attempt trace，并以 `layer` 维度计数；"被兜底救回来的失败"必须可见，否则主渠道烂了也没人知道。

### 4.2 七层兜底

| 层 | 名称 | 发生时机 | 动作 | 典型触发 | 计入熔断 |
|---|---|---|---|---|---|
| **L0** | 调用方契约 | 网关返回后 | 仅当 `retryable=true` 时调用方可重试（换实例；带 `Retry-After` 则先等） | 准入拒绝、实例 draining、所有目标过载 | — |
| **L1** | 准入与削峰 | 选路前 | 拒绝 / 短排队 / 按优先级削峰 | 实例并发满、场景并发满、draining | 否 |
| **L2** | 发送前剔除 | 计划与发送前 | 从候选中移除，份额让给同层其他候选 | 开关禁用、资格不符、熔断 OPEN、配额满、凭据缺失、故障域已坏 | 否（跳过不是失败） |
| **L3** | 渠道内恢复 | 单个 target 内 | 换同 Provider 的另一把 Key；连接级失败在预算内重试一次 | Key 级 429/401、连接被拒、DNS 失败 | Key 级冷却；连接失败计入 |
| **L4** | 同层切换 | Stage 内 | 按排序尝试下一个等价候选 | 过载、5xx、超时、输出不合规 | 是 |
| **L5** | 跨层降级 | Stage 间 | 进入下一 Stage（官方渠道 / 小模型 / 自托管） | 当前 Stage 耗尽且 outcome ∈ `enter_on` | — |
| **L6** | 场景终局兜底 | 链耗尽 | `on_exhausted`：`error`（默认）/ `static`（返回场景预设响应，如"转人工审核"）/ `handoff`（投递到外部队列/Webhook 异步补偿，返回 202） | 所有 Stage 失败或预算耗尽 | — |
| **L7** | 控制面兜底 | 任意时刻 | etcd 不可达 → 继续使用内存快照；冷启动 → 读本地 LKG 文件 → 读 bootstrap 文件 → 均无则不 Ready | etcd 故障、网络分区 | — |

说明：

- **L1** 区分错误码：`admission_rejected`（429, `retryable=true`, 带 `Retry-After`）与上游限流导致的失败（`upstream_overloaded`：429, `retryable=true`, 带 `Retry-After`；若另有目标可能处理过请求，则为 503, `retryable=false`）。两者都是 429，靠错误码区分。
- **L2** 中的"故障域已坏"：同一请求内，某故障域出现 `overloaded` / `unavailable` 后，后续同域候选直接跳过（同一家上游的多个转售渠道往往一起挂）。
- **L3** 的连接重试只针对**可证明未提交**的失败（连接被拒、DNS 解析失败、TLS 握手前超时）。通用 `ETIMEDOUT`、连接重置、写入后断开**不算**未提交。
- **L6 static** 典型用法：审核类场景在预算耗尽时返回 `{"decision":"needs_human_review"}`，而不是让上游业务报错；该响应带 `X-ZR-Fallback: exhausted-static`，并单独计数。

### 4.3 预算模型（统一 Budget 对象）

所有时间切片由一个对象完成，替代各模块各自的"预留 10s / 30s / 一半剩余"常量：

```go
type Budget struct {
    Deadline time.Time // 绝对截止；整个请求唯一
}

// StageWindow 计算某 stage 可用的截止时间：
//   reserve = Σ guarantee_ms(后续可能进入的 stages)
//   reserve = min(reserve, remaining × max_reserve_ratio)   // 默认 0.5，防止短预算请求被后续预留饿死
//   stageDeadline = Deadline − reserve
// AttemptWindow：attemptDeadline = min(stageDeadline, now + attempt_timeout_ms)
// CanStart：stageDeadline − now ≥ max(stage.min_start_ms, global_min_start_ms)
```

- **max_reserve_ratio 的由来**：短预算场景（例如 20s）若给后续 Stage 固定预留 30s，前序 Stage 根本没有机会执行；按剩余预算一半封顶后，两层各得约 10s。
- **TTFT 超时**是独立于 attempt 超时的第二个计时器：慢渠道往往表现为首字节迟迟不来，单独设置能更早切走。
- **尝试间退避**（仅 L3）：`min(200ms × n, 1s)`，且不能侵占 `min_start_ms`。
- 预算耗尽 → `deadline_exceeded`（504），**不进入**下一 Stage。
- 客户端断开 → 立即取消当前尝试，结果为 `cancelled`，不触发任何兜底、不计入熔断。

### 4.4 统一 Outcome 分类

每次尝试的结果只归入下表一类。**所有后续行为从这张表查出，方言的错误规则只负责把原始错误映射到类别。**

| Outcome | 判定 | 提交状态 | 同层下一候选 | 进入下一 Stage | 计入熔断 | 最终 HTTP |
|---|---|---|---|---|---|---|
| `ok` | 2xx + 解析成功 (+ schema 校验通过) | — | — | — | 成功样本 | 200 |
| `skipped` | L2 剔除（开关/资格/熔断/配额/凭据缺失） | 未提交 | 是 | 是 | 否 | — |
| `connect_failed` | 连接拒绝、DNS 失败、握手前超时 | **可证明未提交** | 是 | 是 | 是 | 502 |
| `overloaded` | 429、503 + Retry-After、明确的过载错误码 | 已拒绝（未生成） | 是（并冷却该 target/Key） | 是 | 是 | 429，或 503（见 §4.2 L1） |
| `unavailable` | 收到 5xx 响应 | 已提交，**确定失败** | 按重放策略 | 按重放策略 | 是 | 502 |
| `timeout` | 我方计时器触发（TTFT 或总时长） | 已提交，**结果不明** | 按重放策略 | 按重放策略 | 是 | 504 |
| `broken` | 写入请求后连接中断、响应体截断 | 已提交，**结果不明** | 按重放策略 | 按重放策略 | 是 | 502 |
| `invalid_output` | 2xx 但空 choices / JSON 不合法 / 截断 | 已提交，确定"无可用结果" | 是 | 是 | 是 | 502 |
| `schema_mismatch` | 2xx 且解析成功，但不符合调用方的 JSON Schema（仅 `output.schema: enforce`） | 已提交，确定"无可用结果" | 是 | 是 | 是 | 502 |
| `upstream_auth` | 上游 401/403 | 已拒绝 | 是（Key 冷却） | 是 | 是（配置错误要尽快暴露） | 502 |
| `key_exhausted` | 方言规则识别的余额不足 / 额度用尽 | 已拒绝 | 是（该 Key 自动禁用，§2.9.5） | 是 | 否（Key 问题，不是渠道健康问题） | 502 |
| `cache_invalid` | 方言规则识别的缓存引用失效 | 已拒绝，确定未生成 | 同目标用完整提示重发一次（§8.2） | — | 否 | — |
| `content_filtered` | 上游安全拦截（统一关键词/错误码映射表） | 已拒绝 | 由 `on_content_filter` 决定 | 同左 | 否 | 422 |
| `request_invalid` | 上游 400/413/422（参数/长度错误） | 已拒绝 | 仅当原因是 `context_length` 且有更大上下文候选 | 否 | 否 | 400 |
| `stream_broken` | 已向客户端写出首字节后中断 | 已提交并已交付部分 | **否** | **否** | 是 | SSE error 事件 |
| `cancelled` | 客户端断开 / 父上下文取消 | — | 否 | 否 | 否 | 499（仅日志） |

**判断"是否计入熔断"只有这一张表**，不再有多套各自的失败计数规则。

#### 重放策略

已提交的失败（`unavailable` / `timeout` / `broken`）能否换渠道再发一次，取两者中更严格的一个：

| `scene.replay` | `unavailable`（确定失败） | `timeout` / `broken`（结果不明） |
|---|---|---|
| `full`（同步文本类默认） | 允许 | 允许 |
| `definite_only` | 允许 | 终止 |
| `pre_submit_only` | 终止 | 终止 |

| `provider.submit_semantics` | 收紧为 |
|---|---|
| `stateless`（默认） | 不收紧 |
| `billed_once`（配额型渠道） | 至多 `definite_only` |
| `creates_job`（异步任务型） | `pre_submit_only` |

`effective = min(scene.replay, provider 收紧上限)`。终止时返回 `upstream_outcome_unknown`（502，`retryable=false`）。这把"已提交且不明的请求绝不重放"从某个渠道的特例，变成了所有渠道统一、可配置、可解释的规则。

同一规则同样约束 `max_attempts_per_target > 1` 的同目标重试：同目标重试也是一次重放。唯一例外是 §8.2 的缓存引用失效重发（上游明确拒绝、确定未生成）。

**父级取消、预算耗尽永远终止**，与重放策略无关。被取消的尝试在本地放弃等待，但已提交的上游生成可能仍会完成并计费——这一点在 trace 中以 `abandoned_after_submit=true` 标记，便于成本核对。

### 4.5 对冲请求（可选，Stage 级）

`pick: hedged` + `hedge_after_ms`：首个候选在 `hedge_after_ms` 内无首字节，则并发向第二个候选发起请求，先到先得，另一个立即取消。只适用于 `replay=full` 且 `submit_semantics=stateless` 的候选（否则配置校验拒绝）。成本翻倍风险由 `hedge_max_ratio`（对冲请求占比上限，默认 10%）约束。默认关闭。

实现约定（M5）：

- 候选按 `weighted` 的规则排序（权重 + 稳定哈希）；对冲只发生在进入 Stage 后的**第一对**候选之间，"第二个候选"是排序中下一个未尝试、故障域未降级的目标。
- "无首字节"指尚未开始向调用方写出：非流式是完整响应通过校验之前，流式是首个内容事件之前。首个候选在 `hedge_after_ms` 之前就失败时不对冲，按普通顺序兜底。
- 两个尝试共用一个写出闸门：先写出的赢得响应，另一个被取消，trace 中记为 `cancelled` / `hedge_lost`（已提交的同时标 `abandoned_after_submit`），不计入熔断失败；对冲发起的尝试标 `hedge: true`。对冲赢得响应算 L4（同层切换）。
- 两个都失败时，各自的结果照常进入 Key 冷却、故障域与终止判定，然后继续本层剩余候选或进入下一层。对冲对内不做同目标重试。
- `hedge_max_ratio` 按实例、按（场景, Stage）统计，计数随流量衰减，允许 1 次余量。
- 校验：`replay: full`（含规则 override 后的值）、所有候选与 default 目标 `stateless`、至少两个候选、`hedge_after_ms > 0`、`hedge_max_ratio ∈ (0, 1]`。
- 指标 `zevroute_hedge_total{scene,stage,result}`，result 为 `not_needed` / `limited` / `primary_won` / `hedge_won` / `both_failed`。

### 4.6 流式的兜底边界

- **首字节之前**：与非流式一致，可切换。网关先 `Peek` 到第一个有效 SSE 事件，确认上游真的开始产出，再向客户端写响应头。
- **首字节之后**：响应已提交，任何失败都只能以 SSE `error` 事件结束（`stream_broken`），**不切换渠道**。
- 流式下的 `invalid_output` 只能检查到"首事件合法"；完整 schema 校验只对非流式生效（流式 + 强 schema 的场景建议关闭流式）。

---

## 5. 健康、熔断与自适应份额（统一抽象）

一个 `Breaker` 实现覆盖原先"进程级端点熔断 / 分布式模型池熔断 / 自适应份额控制器 / 手动开关"四种机制：

```
          失败率 ≥ open_ratio 且样本 ≥ min_samples
 CLOSED ──────────────────────────────────────────► OPEN (份额 0，cooldown)
   ▲                                                  │ cooldown 结束
   │                                                  ▼
   │   全部阶梯通过                     HALF_OPEN：放行 1 个真实请求作为探针（其余请求走其他候选）
   └──── RAMPING(5%→10%→25%→50%→100%) ◄── 探针成功
              │ 阶梯内失败率 ≥ open_ratio            探针失败 → OPEN，cooldown ×2（≤ max_cooldown）
              └──────────────────────────────────► OPEN
```

| 参数 | 默认 | 说明 |
|---|---|---|
| `window` | 30s 滑动窗口（10 个桶） | |
| `min_samples` | 20 | 低流量场景不会被少量失败误触发 |
| `open_ratio` | 0.5 | |
| `fast_trip` | 3 次 `connect_failed` / 10s | 端点直接不可达时快速熔断，不等样本数 |
| `cooldown` | 30s，失败翻倍，上限 15min | |
| `ramp_steps` | `[5,10,25,50,100]`，每步 ≥ 60s 且 ≥ 20 样本、失败率 < 0.25 | |
| `scope` | `target`（默认）/ `provider` / `target_scene` | 一个熔断器覆盖的范围。`provider`：同一 provider 的所有 target 共用（供应商整体故障时一起停）；`target_scene`：每个场景一个（某个场景的请求特别容易失败时不拖累其他场景）。低流量场景用 `target`，避免永远达不到样本数。实现说明（M17）：熔断键分别为 `<target>`、`provider:<provider>`、`<target>\|<scene>`，`state: shared` 时也按这个键共享；运行时快照与 Console 按键展示，Target 页对 `target_scene` 取各场景中最差的状态 |
| `count_on` | 默认集合 | 只把这些 outcome 计为失败（必须是默认计入失败的类别），其余视为中性样本。例如去掉 `connect_failed`，只统计大概率已经计费的失败；去掉后快速熔断（`fast_trip`）也不会被连接失败触发 |

- **探针只用真实请求**，不制造额外上游调用；探针被客户端取消不算失败。
- **防止旧结果清除新故障**：每次状态转换递增 generation，迟到的成功样本若属于旧 generation 则丢弃。
- **发送前再检查一次**：排队或做预处理期间熔断打开的请求，在真正发出前会被拦下并按 `skipped` 处理。
- **自适应份额**：RAMPING 阶段的比例即 planner 中的 `adaptiveFactor`；被让出的份额流向候选声明的 `spillover`，未声明则按比例分给同 Stage 其他候选。实现说明（M18）：Stage `spillover_max_depth`（默认 1，上限 4）允许多跳。第 2 跳起，收到份额的目标若是本 Stage 中带 `spillover` 的 adaptive 候选，只保留"收到份额 × 自身 `adaptiveFactor`"，其余继续溢出（熔断打开时全部继续），直到链尾或深度用完；车道（`pick: lane`）按位置分配，只越过熔断打开的目标。深度大于 1 时编译期拒绝成环与超长的链。规划结果记录每一跳（`from / to / weight / hop`），`zrctl plan` 与 Console 计划模拟展示。
- **状态存储 `state: local | shared`**（每个 breaker 可选）：
  - `local`（默认）：进程本地，零依赖、反应最快。适合端点级快速熔断（`fast_trip`）。
  - `shared`：窗口计数与状态机存放在 `StateStore`（§8.1，参考实现 Redis），所有副本看到同一个 HEALTHY / OPEN / RAMPING 状态和同一个份额因子。适合自适应份额这类"全集群应当一致"的控制。实现要点：按时间窗分桶计数（`INCR` + TTL），状态用版本号做乐观并发写；每个进程缓存状态 5s；存储 I/O 超时 200ms。
  - `shared` 状态存储不可用时：保留最后一次读到的状态，从未读到则视为 HEALTHY（fail-open），并上报 `zevroute_state_store_errors_total`。
  - 两种模式可叠加：同一目标既有本地 `fast_trip` 端点熔断，又有共享的自适应份额。
- **集群视图**：每个实例每 5s 把熔断快照写入带租约的 `/zevroute/v1/runtime/health/<instance>`，Console 据此展示 target × instance 矩阵。**集群级"立刻全停"永远用运维开关，而不是依赖自动熔断传播。**
- **失效模式显式声明**：自动熔断在状态源异常时 fail-open（保持 CLOSED）；运维开关在配置过期时按开关自身的 `fail_mode` 处理（禁用类开关默认 fail-closed：看不到最新配置时继续保持禁用）。

---

## 6. 配置与 etcd

### 6.1 Key 布局

```
/zevroute/v1/config/releases/<release_id>/{catalog,scenes,prompts,plugins}   不可变 Release（按部分拆 Key，同一事务写入，§2.9.6）
/zevroute/v1/secrets/<secret_id>              托管密钥（公钥封存的密文，§2.9.5）
/zevroute/v1/config/active                    {"release":"r-20261217-03","by":"alice","at":"…","note":"…"}   CAS 更新
/zevroute/v1/ops/switches/<switch_id>         运维开关（带 etcd lease，TTL 到期自动消失）
/zevroute/v1/runtime/instances/<instance_id>  实例心跳（lease 15s）：版本、当前 release、admin 地址、启动时间
/zevroute/v1/runtime/health/<instance_id>     熔断/配额快照（lease 15s）
/zevroute/v1/audit/<ts>-<seq>                 审计记录（发布、回滚、开关增删），保留最近 N 条
```

### 6.2 为什么是"不可变 Release + 活动指针"，而不是一 Key 一对象

- **原子一致**：Provider / Target / Scene 之间是引用关系，逐 Key 更新会出现中间态（场景引用了还没写入的 target）。
- **整图校验**：发布前对完整配置做语义校验（引用存在、预算可行、对冲约束、权重合法）。
- **回滚 = 改指针**：`zrctl rollback r-20261217-02`，一次 CAS，秒级生效。
- **Diff 与审计**：Release 不可变，任意两个版本可直接比较。
- **etcd 只承载低频控制数据**：不往 etcd 写计数器和请求级数据，避免把它当高频存储。

### 6.3 运维开关（与 Release 分离）

开关解决"线上出事，现在立刻要改"的问题，不应该走一次完整发布：

| 类型 | 作用 | 例子 |
|---|---|---|
| `disable_target` / `disable_provider` | L2 直接剔除 | 某上游故障，立刻摘掉 |
| `disable_model` | 某逻辑模型在所有（或指定）目标上不可用 | 某模型版本出现质量问题 |
| `pause_stage` | 跳过某场景的某 Stage | 折扣池整体不稳，全部走官方 |
| `force_target` | 场景强制走某 target | 定位问题 / 紧急切换 |
| `scale_weight` | 临时把某候选权重乘以系数 | 渐进恢复 |

每个开关必须带 `reason`、`ticket`（可选）、`ttl`（默认 2h，最大 7d，`ttl: none` 需 admin 角色并在 Console 常驻提醒），用 etcd lease 实现**到期自动恢复**，避免"临时开关"被遗忘成永久配置。开关的作用域与 planner 优先级见 §3.3。

开关的失效模式 `fail_mode`：实例与 etcd 失联超过 `stale_after`（默认 60s）时，`fail_closed` 的开关（禁用类默认）保持生效、甚至可配置为"失联即视为打开"（用于配额型渠道这类"宁可不用也不能多用"的场景）；`fail_open` 的开关（强制类、调权类默认）失联后失效，回到 Release 中的静态策略。

**开关的检查点**：planner 选路时检查一次；对于需要预处理（媒体准备、配额预占）的请求，在**真正发出上游请求前再检查一次**——排队或预处理期间打开的开关，可以拦下尚未提交的请求，让其按 `skipped` 走兜底；已提交的请求不受影响、也不会因开关变化被重放。

### 6.4 数据面加载流程

```
启动：etcd 读 active → 拉 release → 校验 → 编译 → 原子替换快照 → 写本地 LKG → Ready
     etcd 不可达：读 LKG 文件 → Ready（标记 config_source=lkg）
     LKG 也没有：读 --bootstrap 文件 → Ready（config_source=bootstrap）
     都没有：不 Ready
运行：watch /zevroute/v1/config/active 与 /zevroute/v1/ops/switches/ 前缀
     新 release 校验失败 → 拒绝、保留当前快照、上报 rejected_release 指标与实例状态
     in-flight 请求继续使用发起时的快照（atomic pointer，无锁）
```

**向前兼容**：配置带 `schema_version`；数据面遇到不认识的字段**拒绝整个 Release**（而不是静默把某个场景降级成"普通路由"）；`zrctl publish` 会先检查所有在线实例的版本是否支持该 `schema_version`，不支持则拒绝发布。

### 6.5 编译后的路由表

Release 在加载时被编译成不可变的内存结构：场景 → variants → stages → 预先排好的候选数组（含能力位图、故障域 ID、凭据池指针）。请求路径上只有哈希、位运算和数组遍历，不做 map 查找链与 JSON 解析。

### 6.6 配置示例

```yaml
schema_version: 1

providers:
  discount-relay-a:
    dialect: openai
    base_url: https://relay-a.example.com/v1
    credentials: [{ref: env://RELAY_A_KEY_1, weight: 1}, {ref: env://RELAY_A_KEY_2, weight: 1}]
    fault_domain: vendor-x
    submit_semantics: stateless
    limits: {max_concurrency: 200}
    cost: {input_per_mtok: 0.05, output_per_mtok: 0.20}
  quota-channel:
    dialect: openai
    base_url: https://quota.example.com/v1
    credentials: [{ref: file:///run/secrets/quota}]
    fault_domain: vendor-x
    submit_semantics: billed_once          # 重放会烧配额 → 结果不明时不重放
    limits: {window_quota: {requests: 5000, window: 5h}}
  official:
    dialect: gemini
    base_url: https://official.example.com
    credentials: [{ref: env://OFFICIAL_KEY}]
    fault_domain: vendor-x-official
  self-hosted:
    dialect: openai
    base_url: http://llm-inference.internal:8000/v1
    fault_domain: self

targets:
  flash@relay-a:   {provider: discount-relay-a, model: flash-3, capabilities: {modalities: [text, image], json_schema: true}, class: {cost: discount}}
  flash@quota:     {provider: quota-channel,    model: flash-3, capabilities: {modalities: [text, image, video, audio], json_schema: true}, class: {cost: discount}}
  flash@official:  {provider: official,         model: flash-3, capabilities: {modalities: [text, image, video, audio], json_schema: true}}
  small@self:      {provider: self-hosted,      model: small-8b, capabilities: {modalities: [text], json_schema: true}, class: {latency: fast}}

scenes:
  comment-moderation:
    budget_ms: 8000
    priority: critical
    replay: full
    contract: {modalities: [text], output: {json_schema_ref: schemas/moderation.json}}
    on_content_filter: next
    salt: cm-2026-12
    chain:
      - name: discount
        candidates: [{target: flash@relay-a, weight: 70, adaptive: true, spillover: flash@quota}, {target: flash@quota, weight: 30}]
        attempt_timeout_ms: 4000
        ttft_timeout_ms: 2000
        guarantee_ms: 3000
      - name: official
        candidates: [{target: flash@official}]
        attempt_timeout_ms: 4000
        guarantee_ms: 2500
      - name: degraded
        candidates: [{target: small@self}]
        attempt_timeout_ms: 2000
        guarantee_ms: 1500
    on_exhausted: {action: static, body: {decision: needs_human_review}}

  post-analysis:
    budget_ms: 180000
    priority: standard
    replay: definite_only
    contract: {modalities: [text, image, video, audio]}
    schedules:
      - {tz: UTC, busy: "14:00-03:00", stage: discount, weights: {flash@relay-a: 30, flash@quota: 70}}
    chain:
      - name: discount
        candidates: [{target: flash@relay-a, weight: 50}, {target: flash@quota, weight: 50}]
        attempt_timeout_ms: 90000
        guarantee_ms: 60000
      - name: official
        candidates: [{target: flash@official}]
        attempt_timeout_ms: 90000
    variants:                              # 灰度：5% 流量试验新链
      - {name: canary-new-relay, percent: 5, chain_ref: post-analysis-canary}
    shadow:
      - {target: small@self, percent: 1, timeout_ms: 30000}
```

`post-analysis` 中视频请求会在 planner 阶段自动剔除只支持文本+图片的 `flash@relay-a`（`ineligible:video`），其 50% 份额让给 `flash@quota`，无需写任何特判。

---

## 7. 影子流量

- 场景级 `shadow: [{name, target, percent, timeout_ms, delivery, mode, enqueue, exclude_if_primary, hash}]`；每条规则用独立的 `shadow:<rule>` 分桶，也可用 `hash: {mode: compat, ...}` 复现既有系统的采样。
- **v1 进程内异步**：主请求完成后（或与主请求并发，场景可选 `mode: concurrent`，用于主请求会耗尽预算的长任务），投递到有界队列（默认 1000），满了直接丢弃并计数 `shadow_dropped`。
- 影子请求：单次尝试、不兜底、始终非流式，不影响主响应，也不计入主指标（有单独的 `zevroute_shadow_*` 指标）。**不进入目标的熔断样本**：评估中的渠道失败再多，也不会影响真实流量的选路。会遵守运维开关、渠道并发上限和窗口配额。`status: shadow` 的渠道可以作为影子目标，但不接真实流量。
- 对比：延迟、成功率（`both_ok / primary_only / shadow_only / both_failed`）、输出长度比、JSON 合法性（请求要求 JSON 时）。流式主响应会从 SSE 帧中还原文本再比较。实现说明（M14）：影子规则的 `compare` 提供两种比较，只在两侧都成功时进行。`fields` 按 JSON 路径比较输出（`match` / `mismatch` / `missing` / `not_json`，指标 `zevroute_shadow_field_total`）。`similarity: {target}` 用一个 embedding Target 嵌入两侧输出并记录余弦相似度（`zevroute_shadow_similarity`）。配置了比较的规则会让主请求输出随任务传递（durable 时写进队列）。trace 只记比较结果，不记输出。M16 起影子目标按场景的 `output.schema` 校验：`enforce` 下不符合即影子侧失败（`schema_mismatch`，体现在 `primary_only` 等一致性里），`observe` 下只把结果写进影子 trace。
- 场景配置 `shadow_generation`：变更对比语义时递增，旧代次结果不再参与统计，队列中旧代次的任务直接丢弃。
- 影子规则可指定**不同模型**（`target` 指向另一模型的目标），用于跨模型评估。
- 影子请求带确定性 `shadow_id = sha256(generation, rule, request_id)`，下游可据此去重。
- 选中了某渠道作为主请求时，可声明 `exclude_if_primary: true` 避免对同一渠道重复采样。

**两种派发模式**（规则级 `delivery`）：

| 模式 | 执行位置 | 适用 |
|---|---|---|
| `inline` | 本进程有界队列 + 协程池 | 短请求、低采样率 |
| `durable` | 通过 `ShadowSink` 投递到外部队列，由 `zevroute shadow-worker` 子命令消费执行。参考实现是 Redis Streams + 消费组（Redis 已经是 StateStore 依赖）：执行后 ack，worker 崩溃时由其他 worker 认领；其他队列（NATS JetStream / Kafka / SQS）可以实现同一接口 | 长任务、大批量评测、主请求会耗尽进程资源的场景 |

`durable` 消息包含：请求体（超过 `max_message_bytes` 时拒绝采样并计数 `size_skip`）、规则、代次、主请求结果摘要（用于对比，按大小逐级截断）、过期时间（默认 120s，过期不执行）。入队有独立的小预算（默认 ≤ 750ms，且主请求剩余预算不足 1.5s 时不入队）；对于主请求几乎耗尽预算的场景可设 `enqueue: before_primary`（此时消息里没有主请求摘要，只统计影子侧结果）。worker 单次调用、不兜底，结果写入指标和影子 trace（`/admin/traces?shadow=1`）。

`mode: concurrent` 与 `enqueue: before_primary` 在主请求开始前就已派发，所以 `exclude_if_primary` 只能在事后丢弃对比结果（计为 `excluded`），省不下这次调用。

---

## 8. 准入、共享状态与请求前处理

| 机制 | 默认 | 说明 |
|---|---|---|
| 实例并发上限 | 512 | 超限按优先级削峰 |
| 场景并发上限 | 场景可配 | 防止单个批处理场景占满实例 |
| 优先级削峰 | 实例使用率 > 80% 拒 `batch`，> 95% 拒 `standard` | `critical` 只受硬上限约束 |
| 排队 | 最长等待 = min(1s, 剩余预算 × 10%) | 等不到即拒，不让排队吃掉兜底时间 |
| Provider 并发/RPM/TPM | 全局值 ÷ 在线实例数（来自 etcd 实例注册） | 近似分摊；需要精确时设 `scope: shared` 走 `StateStore` |
| 窗口配额 | `StateStore`（shared） | 见 §8.1；配额满 → L2 `skipped:quota_exhausted` |
| 预处理并发 | 每类预处理器独立信号量（见 §8.3） | 与请求并发分开，避免大媒体请求占满实例 |
| 请求体上限 | 16 MiB（场景可下调） | |
| Draining | SIGTERM → `/health/ready` 503，新请求 429 `retryable=true`，已接受请求在 `drain_timeout` 内完成 | `drain_timeout` 应 ≥ 最大场景预算 |

### 8.1 共享状态 `StateStore`

需要跨副本一致的三类状态统一走一个接口，不再各自对接一种存储：

| 状态 | 操作 | 失败时 |
|---|---|---|
| 窗口配额（如 `N req / 5h`，固定 UTC 窗口或滑动窗口） | 原子预占 `reserve(key, n, limit, window)` → 成功/已满 | **fail-closed**：存储不可用视为配额不可用，该目标按 `skipped:quota_unavailable` 剔除，请求走同层其他候选（配额型渠道宁可少用不能超用） |
| 精确全局 RPM / 并发 | 令牌桶 / 计数 | fail-open 回退到"全局值 ÷ 实例数"的本地分摊 |
| 共享熔断 / 自适应份额 | 窗口计数 + 带版本号的状态 | fail-open，保持最后状态（§5） |

- 参考实现：Redis（Lua 脚本保证原子性）；`local` 实现用于单实例和测试。
- 所有调用有独立超时（默认 200ms），不吃掉请求预算的大头；计数写入异步，状态读取带 5s 进程缓存。
- 配额 key 由配置声明的作用域生成：`provider`、`provider×scene`、`target×scene`，便于"某场景在某渠道最多用多少"。
- 发送前二次确认：配额预占发生在 planner 之后、发送之前；预占成功但最终未发出（被开关拦截、预处理失败）时归还。

### 8.2 显式上下文缓存 `ContextCache`

部分上游支持"先创建缓存内容、再用缓存引用发请求"，对长系统提示/长上下文场景能显著降低成本与延迟。网关把它作为**场景级可选能力**。实现说明（M15）：`gemini` 协议族的方言可用 `endpoint.cache_path`（缓存创建路径，默认 `/cachedContents`）与 `endpoint.cache_model`（缓存中的模型资源名，默认 `models/{model}`）把缓存放到云平台的项目与区域下；内置 `vertex-gemini` 已声明，请求引用创建时返回的完整缓存名。自定义了 `path` 又未声明 `cache_path` 的方言不使用显式缓存。

```yaml
scenes:
  image-style:
    context_cache:
      targets: [flash@official]          # 只有支持的目标使用
      key: system_and_prefix             # 系统消息 + 请求体 zr_cache_prefix 指定的前 N 条非系统消息；默认 system
      ttl_ms: 3600000
      refresh_before_ms: 300000
      min_tokens: 4096                   # 太短不值得缓存（按 4 字符 ≈ 1 token 估算）
```

- 驱动按协议族区分：Gemini 是显式缓存（`cachedContents`），需要走注册表；Anthropic 是标记缓存（`cache_control`），无状态；OpenAI 兼容上游自动做前缀缓存，不需要处理。
- 显式缓存要求工具定义也放进缓存，所以带 tools 的请求不使用显式缓存。

- **注册表**存在 `StateStore`：`内容哈希 × 目标 → 缓存引用、过期时间、状态`。
- **创建防惊群**：未命中时用条件写抢占 `pending_until` 租约，只有抢到的一个实例异步创建；其他请求本次直接发完整提示，不等待。
- **负缓存**：创建失败（上游不支持、内容过短）记录 24h 负缓存，避免反复尝试。
- **I/O 小预算**：注册表读写总计 ≤ 250ms，任何失败都退回完整提示，**缓存永远不是失败原因**。
- **失效重发**：上游明确返回"缓存引用不存在/已过期"时，比较并删除注册表条目，并允许用完整提示**额外重发一次**（这是唯一允许在已提交确定失败后对同一目标重发的情况，因为上游明确拒绝、未生成）。
- 兜底到不支持缓存的目标时，自动使用完整提示。

### 8.3 预处理管线 `Preprocessor`（媒体准备等）

多模态请求经常需要在调用模型前处理媒体：下载外部 URL、转存到上游可访问的对象存储、生成签名 URL、压缩/降采样、转 base64。这部分作为**正式的预处理阶段**进入执行器，而不是散落在各渠道的适配逻辑里：

```yaml
object_stores:
  media-bucket:                 # 任意 S3 兼容存储（S3 / MinIO / R2 / OSS / GCS 互操作）
    kind: s3
    endpoint: https://s3.us-east-1.amazonaws.com
    region: us-east-1
    bucket: zr-media
    prefix: gateway/
    access_key: {ref: secret://media-ak}
    secret_key: {ref: secret://media-sk}
    uri_prefix: gs://zr-media/  # object_uri 输出的前缀，默认 s3://<bucket>/

preprocessors:
  media-rehost:
    kind: media                 # 内置：media（下载/转存/签名/内联）
    store: media-bucket         # local 后端输出 signed_https / object_uri 时使用
    signed_ttl_ms: 3600000
    backends:
      - {name: local, weight: 80, max_concurrency: 16}
      - {name: remote-service, kind: remote, weight: 20, url: https://media-prep.internal/v1/prepare, credential: {ref: secret://prep-token}}
      - {name: serverless-prep, kind: remote, weight: 0, url: https://prep.example.com/v1/prepare}   # weight 0：只作溢出目标
    overflow:                   # 某后端拒绝时溢出到另一后端；只溢出一次，不重置预算
      - {from: remote-service, when: [http_429, unavailable], to: serverless-prep}
      - {from: local, when: [admission_full], to: remote-service}
    limits: {max_asset_bytes: 50MiB, max_batch_bytes: 200MiB, allowed_hosts: ["*.cdn.example.com"], allow_private: false}

targets:
  flash@official:
    preprocess: {pipeline: media-rehost, output: object_uri, timeout_ms: 10000}
  flash@relay-a:
    preprocess: {pipeline: media-rehost, output: inline_base64, timeout_ms: 3000, on_failure: original_refs}
```

- **远端后端协议**：`POST url`，请求体 `{"output", "ttl_ms", "max_asset_bytes", "assets": [{"url"}]}`，返回 `{"assets": [{"url"}]}`（按顺序一一对应）；带 credential 时发 `Authorization: Bearer`。HTTP 429 记为 `http_429`，5xx 与连接错误记为 `unavailable`，其余非 200 直接失败。
- **SSRF 防护**：local 后端下载时只允许 http(s)、不带账号密码的 URL；`allowed_hosts` 非空时按 glob 限制主机；默认拒绝私网、回环、链路本地、CGNAT 等地址（在连接建立时按实际 IP 判断，DNS 重绑定无效）；重定向最多 3 次且每一跳重新校验。
- **对象键**：local 后端转存时以内容哈希为键（`media/<sha256 前 40 位>.<ext>`），同一媒体只存一份。
- **预算**：预处理从同一个绝对截止时间里切片，`timeout_ms` 与 Stage 窗口取小；预处理不重置预算。
- **失败语义**：预处理发生在提交之前，失败一律是 `skipped:preprocess_failed`，可安全兜底；`on_failure` 可选 `skip_target`（默认，剔除该目标）或 `original_refs`（用原始媒体引用直接发给该目标）。
- **复用**：同一请求内，预处理产物按 `(pipeline, output)` 缓存；兜底到另一个输出格式兼容的目标时直接复用，不重复下载。
- **并发隔离**：每个预处理后端独立信号量 + 排队（排队等待受截止时间约束），与请求准入分开计量。
- **流式上传**：大媒体以流式写入上游请求体，不在内存中拼完整 JSON；上传过程中断属于"可能已提交"（`broken`），按重放策略处理。
  - 实现说明（M8）：local 后端下载的媒体超过 `limits.stream_over_bytes`（默认 1MiB）时写入网关的磁盘暂存区（`--media-spool-dir`，总量上限 `--media-spool-max`，超出时预处理失败），下载同时计算 SHA-256。`inline_base64` 输出在请求中以 40 字符的占位符（base64 字母表、长度为 4 的倍数）代替数据，因此协议族转换与映射操作无需感知；`Client` 发送时把占位符替换为文件内容的流式 base64 编码，并预先计算 `Content-Length`。对象存储输出直接从暂存文件流式 PUT。暂存文件归属请求级预处理缓存，请求的全部尝试结束后删除，进程启动时清理遗留文件。带 `transform_request` / `sign` 插件的方言在发送前于内存中展开请求体；前缀含暂存媒体时不创建显式上下文缓存（占位符逐请求不同、文件随请求删除，而缓存在后台创建），标记式缓存不受影响；调用方内联的 `data:` URL 与远端后端结果仍在内存中处理，受 `max_batch_bytes` 约束。
- **前置检查与输出模式**（M19）：`limits.probe_size: range` 在下载或发送之前用一字节的 Range GET 取每个 http(s) 媒体的总长（206/416 读 `Content-Range`，200 读 `Content-Length`，并发 4 个，拿不到长度时跳过），超限时请求以 413 `media_too_large` 终止，归 `RequestInvalid`，不计入熔断、不再尝试后续候选；开启探测后，下载中超限也按此处理。`output: public_https` 返回对象存储 `public_base_url` + 对象键（与 `prefix` 拼接规则一致）。`limits.rehost_hosts`（精确 host）限定转存范围，名单外的引用按 `on_unlisted` 原样发送或失败。Target `original_refs_hosts` 约束 `original_refs` 回退：引用须为 https 且 host 在名单内，否则记 `skipped:original_refs_refused`。`limits.max_timeout_ms` 按输出模式给 Target 的 `timeout_ms` 设上限。媒体 part 对象里的 `mime_type` 在入口校验，优先于响应头与探测结果，Gemini / Anthropic 协议族用它填媒体类型，OpenAI 协议族发送前删除。
- **影子请求**：影子调用不经过媒体预处理，发送调用方的原始引用；文本预处理照常执行（见下）。
- **文本预处理**（M5）：`kind: text` 的预处理器在进程内改写消息文本，不需要后端与对象存储。
  - `redact`：内置规则按 `secret_key`、`email`、`cn_id`、`phone`、`card`（Luhn 校验）、`ipv4` 顺序执行，再执行自定义 `patterns`；替换为 `replacement`（默认 `[{name}]`）；`roles` 限定改写哪些角色（默认全部）。只改写文本与多模态 `text` 片段，不动媒体引用和工具调用参数。
  - `trim`：总字数超过 `max_chars` 时从最早的对话轮丢弃，保留 system 与最后 `keep_last` 条；工具调用与其结果成组丢弃，保留的历史从 user 消息开始；仍超长则失败（`skipped:preprocess_failed`）。
  - 串联：Target 用 `pipelines: [a, b, ...]` 按顺序执行（至多一个 `media`，`output` 只对 `media` 有意义），与 `pipeline` 互斥。复用键为"预处理器名序列 + output"。
  - 影子请求按影子目标的文本预处理改写；失败时该次影子调用记为 `preprocess_failed`，不发出。
- **可扩展**：`Preprocessor` 接口允许接入其他预处理，统一享有预算、并发、失败语义与指标。

---

## 9. 可观测性

### 9.1 Attempt Trace（每请求一条）

```json
{"request_id":"…","scene":"comment-moderation","variant":"default","release":"r-20261217-03",
 "caller":"svc-comment","features":{"modalities":["text"],"stream":false,"est_input_tokens":812},
 "deadline_ms":8000,"result":"ok","fallback_layer":"L5","total_ms":5210,
 "attempts":[
   {"stage":"discount","target":"flash@relay-a","key":"k1","outcome":"timeout","ms":2000,"ttft":true},
   {"stage":"discount","target":"flash@quota","outcome":"skipped","reason":"fault_domain_degraded"},
   {"stage":"official","target":"flash@official","outcome":"ok","ms":3150,"tokens":{"in":812,"out":64}}
 ]}
```

- 进程内环形缓冲（默认 10k 条，失败与兜底请求优先保留），通过 admin API 提供给 Console 的请求浏览器。
- 结构化日志输出同一结构（可接 Loki / ClickHouse / ES，长期检索由外部系统负责）。
- **永远不记录** prompt、响应内容、凭据值、媒体 URL。
- 实现说明（M20）：
  - **tokens**：attempt 的 `tokens: {in, out, cached_in, cache_write}` 采用 OpenAI 口径，`in` 包含缓存部分。Anthropic 的 `input_tokens` 与 `cache_read_input_tokens`、`cache_creation_input_tokens` 相加后作为 `in`。流式请求从 usage 帧（或协议族自己记录的计数）读取。
  - **完整性规则**：场景与方言的 `integrity` 规则（CEL，变量 `usage` / `features` / `target` / `response`）在缓冲回答通过合法性检查之后、schema 校验之前执行，命中后按规则的 outcome 兜底；流式在结束时执行，只记录（`integrity` 字段与 `zevroute_integrity_total{delivered=true}`）。
  - **用量事件**：每次发出的尝试结束后产生一条用量事件（`internal/usage`），按 sink 独立排队、批量投递，失败只计指标。
  - **上游错误摘要**：从错误体前 4 KiB 提取 `error: {code, type, message}`，message 脱敏并截断到 200 字符。错误规则仍读前 64 KiB。

### 9.2 Prometheus 指标

| 指标 | 标签 |
|---|---|
| `zevroute_requests_total` | `scene, result, fallback_layer` |
| `zevroute_request_duration_seconds` (hist) | `scene, result` |
| `zevroute_attempts_total` | `scene, stage, target, outcome` |
| `zevroute_attempt_duration_seconds` (hist) | `target, outcome` |
| `zevroute_ttft_seconds` (hist) | `scene, target` |
| `zevroute_fallback_total` | `scene, from_stage, to_stage, reason` |
| `zevroute_hedge_total` | `scene, stage, result(not_needed\|limited\|primary_won\|hedge_won\|both_failed)`：对冲 Stage 的结果 |
| `zevroute_stage_total` | `scene, stage, result(served\|next\|ended)`：每个进入的 Stage 记一次去向，Dashboard 的兜底漏斗由它画出 |
| `zevroute_skips_total` | `scene, target, reason` |
| `zevroute_breaker_state` (gauge) | `target, state` |
| `zevroute_admission_rejected_total` | `scene, reason` |
| `zevroute_inflight` (gauge) | `scene` |
| `zevroute_tokens_total` | `scene, target, direction(input\|output\|cached_input\|cache_write)`：input 含缓存部分（M20） |
| `zevroute_integrity_total` | `scene, target, rule, delivered`：完整性规则命中（M20） |
| `zevroute_usage_events_total` | `sink, result(ok\|failed\|dropped)`：用量事件投递（M20） |
| `zevroute_cost_estimated_total` | `scene, target` |
| `zevroute_shadow_total` | `scene, target, outcome` |
| `zevroute_output_schema_total` | `scene, target, result(ok\|mismatch\|not_json\|unsupported\|skipped)`：输出 schema 校验（M16） |
| `zevroute_config_release_info` (gauge=1) | `release, source(etcd|lkg|bootstrap)` |
| `zevroute_rule_matches_total` | `scene, rule` |
| `zevroute_adaptive_factor` (gauge) | `target, scene, state` |
| `zevroute_quota_reservations_total` | `quota, outcome(ok|full|unavailable|released)` |
| `zevroute_state_store_errors_total` | `op` |
| `zevroute_preprocess_total` / `zevroute_preprocess_duration_seconds` | `pipeline, backend, outcome` |
| `zevroute_preprocess_active` / `_waiting` (gauge) | `pipeline, backend` |
| `zevroute_preprocess_bytes` (hist) | `pipeline, kind(asset|batch)` |
| `zevroute_context_cache_total` | `scene, target, outcome(hit|miss|create|negative|invalidated|error)` |
| `zevroute_attempt_phase_duration_seconds` (hist) | `phase(queue|preprocess|upload|model), outcome` |

标签只使用配置内有限集合（scene / stage / target / outcome / reason），request_id 与 caller 原始值不入标签。OpenTelemetry Trace 可选：每个 attempt 一个 span。

OpenTelemetry（M5 已实现）：`--otel-endpoint` 开启 OTLP/HTTP 导出。每个请求一个 server span，每个发出的尝试一个 client 子 span（属性带 stage / target / key 别名 / outcome / 状态码 / 首字时间 / hedge），发送前剔除记为请求 span 的 `skipped` 事件；span 在请求结束后由 attempt trace 生成（时间戳精确到毫秒），请求路径只做 W3C trace context 提取。采样为 `ParentBased(TraceIDRatio)`。

---

## 10. Dashboard（zevroute console）

### 10.1 架构

- Go 后端 + React/Vite SPA，`go:embed` 打包进 `zevroute` 二进制，以 `zevroute console` 子命令运行；小规模部署可 `zevroute serve --with-console` 单进程运行。
  - 实现说明：M2 的最小 Console 用无构建步骤的原生 ES module 实现；M4 迁到 React/Vite（源码 `web/console`，`npm run build` 输出到 `internal/console/web` 并随仓库提交，Go 构建不需要 Node；CI 检查构建产物与源码一致）。图表为自绘 SVG，不引入图表库；页面在严格 CSP（`script-src 'self'; style-src 'self'`）下运行。M7 实现 `serve --with-console`：Console 在同一进程的独立端口上运行（参数带 `console-` 前缀），只与网关共用 etcd 连接，仍通过实例注册访问网关 admin 接口、只持有公钥；需要 `--etcd`，`shadow-worker` 不支持。
  - 实例发现：网关以 `--advertise-admin` 把 admin 地址写进实例注册，Console 并发请求各实例的 `/admin/state`（熔断、进行中、冷却 Key）与 `/admin/traces`，单实例 3s 超时，失败的实例在页面上列出。
- 数据来源：etcd（配置、开关、实例、健康快照、审计）、Prometheus HTTP API（时序）、各实例 `/admin` API（请求 trace、实时状态，通过 etcd 实例注册发现）。
- 写操作：与 `zrctl` 共用 `internal/release` 包——校验 → 编译 → CAS → 审计，Console 不存在"绕过校验的写入"。
- 鉴权：OIDC（推荐）或静态 Token；角色 `viewer` / `operator`（可操作开关）/ `admin`（可发布）。`Authenticator` 为扩展接口。
- 无 Prometheus 时降级：时序图隐藏，仍可展示实例实时计数、熔断状态、trace。

### 10.2 页面

| 页面 | 内容 |
|---|---|
| **Overview** | 全局 QPS、成功率、兜底率（按层）、P50/P95、估算成本；Top 异常场景/渠道；活跃开关；Release 收敛（`N/M 实例在 r-…`） |
| **Scenes** | 场景列表（QPS、成功率、兜底率、预算使用 P95、终局兜底次数）→ 场景详情：兜底链可视化（Stage → 候选，实时权重与熔断状态叠加）、**兜底漏斗**（各 Stage 在此服务 / 转下一 Stage / 在此结束，按 `zevroute_stage_total`）、预算消耗分布、最近失败 trace |
| **Channels（渠道上架）** | 渠道列表（状态、类型、Key 数、健康、成本）；新建渠道向导（选方言 → 地址与密钥 → 拉模型与映射 → 能力 → 一键测试 → 晋级 → 生成 Release 并发布）；探测报告；Key 管理（添加、轮换、自动禁用恢复）；自定义方言编辑器（带"发一个样例请求看映射结果"的试运行） |
| **Targets & Providers** | 健康矩阵（target × instance 熔断状态）、错误分类堆叠图、延迟/TTFT 分位、配额使用、Key 冷却状态、成本 |
| **Switches** | 当前开关（剩余 TTL 倒计时、原因、操作人）；一键创建（禁用/暂停 Stage/强制/调权，必填原因）；到期提醒 |
| **Releases** | 配置编辑（YAML，带 schema 提示）→ 校验 → 与 active diff → **计划模拟** → 发布；历史、回滚、各实例加载状态与拒绝原因 |
| **Plan Simulator** | 输入场景 + 请求特征（模态、是否 JSON、是否流式）+ 时间 + routing key → 展示完整 AttemptPlan：每个候选的排序、被剔除原因、每个 Stage 的时间窗口。复用数据面 planner 代码 |
| **Request Explorer** | 按 request_id / 场景 / 结果筛选，attempt 瀑布图（每跳 outcome、耗时、预算剩余） |
| **Shadow** | 主 vs 影子：成功率、延迟、输出长度、JSON 合法率、自定义对比指标 |
| **Audit** | 发布、回滚、开关变更记录 |

---

## 11. 安全基线

- 调用方鉴权：静态 Token（常量时间比较）或扩展 `Authenticator`；Token 可绑定允许的场景集合。
- 上游：不跟随重定向、不使用环境代理（显式配置除外）、禁止 base_url 携带 userinfo。
- 凭据只以引用出现在配置中；Console 不展示、不回传凭据值。
- etcd 建议 mTLS + RBAC：`zevroute` 只读 `/zevroute/v1/config`、`/zevroute/v1/ops`，只写自己的 `/zevroute/v1/runtime/*`；Console/`zrctl` 写 `config`、`ops`、`audit`。
- 日志与 trace 不包含 prompt、输出、凭据、媒体 URL；上游错误只保留脱敏后的摘要（M20，见 §9.1）。
- admin 端口与业务端口分离，默认只监听内网地址。

---

## 12. 扩展接口

| 接口 | 默认实现 | 典型扩展 |
|---|---|---|
| `Dialect`（数据） | 内置方言目录 | 在 Release / Console 中自定义，无需代码 |
| WASM 插件（沙箱） | 无 | 方言描述不了的签名、异步任务、特殊编解码；无需重新构建网关 |
| 协议族（代码） | `openai_chat`、`anthropic_messages`、`gemini_generate`、`generic_json` | 新协议族（极少需要） |
| `Authenticator` | 静态 Token | OIDC / mTLS / 外部 Key 服务 |
| `CredentialProvider` | `env://`、`file://`、`secret://`（内置托管密钥库，无外部依赖） | K8s Secret API、外部凭据池 |
| `KeyProvider` | 本地私钥文件 | Vault Transit、云厂商 KMS（均为可选插件） |
| `StateStore` | 进程本地 | Redis（配额、共享熔断、上下文缓存注册表） |
| `TraceSink` | 环形缓冲 + stdout JSON + OTel（OTLP/HTTP） | Kafka、ClickHouse |
| `ShadowSink` | 进程内有界队列 | NATS JetStream / Kafka / SQS |
| `Comparator` | 长度 / JSON 合法性 | 语义相似度、业务字段一致率 |
| `Preprocessor` | `media`（下载/转存/签名/内联/压缩） | PII 脱敏、提示词裁剪 |
| `ObjectStore` | 无 | S3 兼容存储、GCS（媒体转存目标） |
| `ContextCacheDriver` | 无 | 各上游的显式缓存创建/删除 API |
| `IngressCodec`（`pkg/ingress`） | 无 | 既有系统的私有请求/响应格式；`POST /v1/ingress/<name>`，始终非流式 |
| `ConfigImporter`（`pkg/importer`） | 无 | 既有路由配置 → Release 的转译器（§16）；可选实现 `LogConverter` 供决策回放 |

---

## 13. 仓库结构

```
zevroute/
├── cmd/                      两个二进制的 main，只调用 app/*
├── app/
│   ├── gateway/              zevroute：serve / console / shadow-worker 子命令（公开包，私有构建可复用）
│   └── zrctl/                运维 CLI（同上）
├── pkg/                      公开扩展接口：私有构建注册实现后链接 app/*
│   ├── ingress/              IngressCodec 接口与注册表
│   └── importer/             ConfigImporter / LogConverter 接口与注册表
├── internal/
│   ├── config/               schema、解码、语义校验、编译为路由表
│   ├── release/              Release 发布/回滚/CAS/审计（zrctl 与 console 共用）
│   ├── store/                etcd 与 file 存储、watch、LKG
│   ├── planner/              纯函数：场景 + 特征 + 开关 + 健康 → AttemptPlan
│   ├── executor/             尝试循环、预算、重放判定、对冲
│   ├── budget/               统一 Budget 对象
│   ├── outcome/              统一 Outcome 分类表
│   ├── breaker/              熔断 + 自适应份额 + 冷却
│   ├── admission/            并发、优先级、排队、draining
│   ├── family/               协议族实现（openai_chat / anthropic_messages / gemini_generate / generic_json）
│   ├── dialect/              方言引擎：鉴权、路径、映射操作、CEL 错误规则、流式解析、WASM 插件宿主
│   ├── probe/                渠道一致性探测
│   ├── secrets/              托管密钥库（HPKE 非对称封存、watch 热更新）
│   ├── credential/           凭据引用解析、Key 池与 Key 级冷却
│   ├── stream/               SSE 首事件确认与转发
│   ├── shadow/               影子派发（inline / durable）与对比
│   ├── state/                StateStore：local / redis（配额、共享熔断、缓存注册表）
│   ├── preprocess/           预处理管线与 media 预处理器
│   ├── ctxcache/             显式上下文缓存
│   ├── telemetry/            指标、attempt trace、环形缓冲
│   └── console/              Console API
├── web/console/              React + Vite（构建产物 go:embed）
├── catalog/
│   ├── dialects/             内置方言（数据）
│   └── models/               模型能力库（数据）
├── api/                      配置 JSON Schema、HTTP OpenAPI
├── deploy/
│   ├── compose/              etcd + zevroute + console + prometheus + mock upstream，一键体验
│   └── helm/
├── examples/                 场景配置样例（审核、多模态分析、长文本规划）
├── test/
│   ├── mockupstream/         可编程故障上游（延迟、429、5xx、断流、非法 JSON）
│   └── chaos/                兜底链端到端场景测试
└── docs/
```

---

## 14. 测试策略

- **planner 表驱动测试**：给定配置 + 特征 + 开关 + 熔断状态，断言候选顺序与剔除原因（覆盖 §3.3 全部优先级）。
- **outcome 分类测试**：每个协议族的原始错误 → Outcome 映射，尤其是"可证明未提交"的判定。
- **方言测试**：每个内置方言附带录制的请求/响应样例（golden files），校验映射、流式解析、错误规则；自定义方言在发布前用同样的样例机制试运行。
- **上架端到端**：mockupstream 模拟一个"新厂商"（自定义头鉴权、模型前缀、200 包裹错误），仅通过 `zrctl provider add/test/promote` 与发布完成接入并承接流量，全程不重启 `zevroute`。
- **executor + mockupstream 端到端**：每一层兜底至少一个真实失败场景：
  - L2：熔断 OPEN 的候选被跳过且份额转移；
  - L3：Key 级 429 换 Key；
  - L4：5xx 换同层候选；
  - L5：Stage 超时后进入下一 Stage 且预算切片正确；
  - L6：链耗尽返回 static；
  - 重放：`billed_once` 渠道超时后**不**切换；
  - 流式：首字节后断流不切换；
  - L7：etcd 断开后继续服务、恢复后追上最新 Release。
- **补充能力端到端**：
  - 场景规则按模型/调用方/原生参数命中不同链；
  - 候选级 `fallback.http_status` 白名单与 `on_timeout=false`；
  - 兼容分桶与给定输入向量的桶号逐一相等；
  - 共享配额在多实例下不超发、存储故障时 fail-closed；
  - 共享自适应份额在多实例下状态一致；
  - 上下文缓存命中、失效重发一次、注册表故障退回完整提示；
  - 预处理溢出到远端、失败后剔除或回退原始引用、兜底时复用产物；
  - durable 影子过期丢弃与代次失效；
  - 开关在预处理期间打开，请求在发送前被拦下。
- **熔断状态机测试**：时钟注入，覆盖探针、ramp、cooldown 翻倍、旧 generation 样本丢弃。
- **兼容性测试**：未知字段的 Release 被拒绝且旧快照保持。
- **压测**：`test/load` 用 mockupstream 验证网关自身开销（目标：P99 额外开销 < 2ms，非流式 1k RPS/核），明确不代表真实上游容量。

---

## 15. 里程碑

| 里程碑 | 交付 | 验收 |
|---|---|---|
| **M0 原型**（已存在） | 单文件配置、tiers + 权重 + 预算预留 + 冷却 + `allow_replay`、etcd watch、CAS publish | — |
| **M1 数据面核心** | 拆分 `internal/*`；统一 Budget / Outcome / Breaker；Provider/Target/Scene/Stage 模型；场景规则；候选级/状态码级兜底条件；同目标重试；资格过滤与原生参数；兼容分桶；Key 池与时段；`StateStore`（local + Redis：配额、共享熔断）；流式首事件确认；LKG；Prometheus + attempt trace；mockupstream；docker compose 一键体验 | §14 中 L2–L7 与补充能力端到端用例全部通过 |
| **M2 发布、运维与渠道上架** | 方言引擎（内置方言目录、映射操作、CEL 错误规则）；托管密钥库；选择器入池；一致性探测；`zrctl provider add/test/promote/disable`；**最小 Console：Channels + Switches + Releases 三页**；Release + active 指针、`zrctl validate/diff/plan/publish/rollback/switch/status`、TTL 开关与 `fail_mode`、实例注册与收敛、schema_version 门禁 | 上架端到端用例通过（零代码、零重启）；发布 → 全部实例收敛可见；回滚 < 5s；开关到期自动恢复 |
| **M3 能力对齐** | 自适应份额 ramp、schedules、variants、提示词变体与 `set_headers`；WASM 插件宿主；`media` 预处理管线（本地 + 远端 + 溢出、`ObjectStore`）；上下文缓存；影子流量（inline + durable）；`IngressCodec`；`zrctl import` 与对齐报告（§16） | 既有配置转译后对齐报告无"不支持"项；决策回放一致率达标（§16.3） |
| **M4 Dashboard** | Overview / Scenes / Targets / Plan Simulator / Request Explorer / Shadow / Audit（Channels / Switches / Releases 已在 M2） | 在 compose 环境中，用 mockupstream 注入故障，Dashboard 可看到兜底漏斗变化并通过开关止损 |
| **M5 生态** | 对冲（`pick: hedged`）；OTel trace 导出；Helm chart；Embedding 场景（`/v1/embeddings`）；厂商内置方言；`generic_json` 协议族；文本预处理（脱敏、裁剪、`pipelines` 串联） | 各项端到端用例通过；Helm chart 在 `helm lint` 与 kubeconform 校验下通过；镜像以只读根文件系统运行时 chat、embeddings 与 OTLP 导出正常 |
| **M6 接入面** | Anthropic 兼容入口（`/v1/messages`）与 Responses 入口（`/v1/responses`，无状态子集）；上架时经网关拉取上游模型列表并按模型添加 Target；`image` / `native` 探测项 | 两种 SDK 形状的请求在跨协议兜底下返回各自格式（含流式与错误）；`zrctl provider models` 与 Console 能列出并添加模型 |
| **M7 部署与鉴权** | `serve --with-console` 单进程模式；方言 `service_account` / `client_credentials` 鉴权（token 换取、缓存、提前刷新、失败分类）；内置 `vertex-gemini` 方言 | 单进程下调用与 Console 操作（含经网关的模型列表）正常；两种换取方式端到端通过，token 复用、错误凭据换 Key、授权服务器不可用时兜底均有用例 |
| **M8 大媒体** | 媒体磁盘暂存区；`inline_base64` 请求体流式 base64；对象存储流式上传；上传中断记 `broken` | 大媒体在 OpenAI 与 Gemini 协议下逐字节正确送达；对象存储内容与 SHA-256 一致；上传中断记为 `broken`；请求结束后暂存区清空；48MiB 媒体经 inline_base64 发送时进程峰值内存远低于媒体大小 |
| **M9 SigV4** | 方言 `sigv4` 鉴权（会话令牌、暂存媒体流式哈希、非 S3 路径编码）；`stream.format: aws_eventstream`；内置 `bedrock-anthropic`；SigV4 签名器抽到 `internal/sigv4` 与对象存储共用 | 签名通过 AWS 官方测试向量；网关发出的非流式、流式与含暂存媒体的请求，上游按收到的内容重新签名结果一致；事件流 CRC 校验、截断与异常映射有用例；凭据格式错误时不发出并兜底 |
| **M10 多模态探测** | `audio`（代码生成的 WAV）与 `video`（内嵌 1 秒 MP4）探测项；晋级时按模态去掉未通过的能力 | OpenAI 与 Gemini 形状的请求携带正确的样本与 MIME；上游拒绝某一模态时只该项失败；无法表达该模态的协议族不发出请求并注明；未声明模态的 Target 跳过 |
| **M11 ndjson 流** | `stream.format: ndjson`；`generic_json` 流式与流字段位置（`text`、`finish_reason`、`usage`、`done_when`） | 三大协议族的事件经 ndjson 送达时转换结果与 SSE 一致；`generic_json` 流按声明的路径拼出增量文本、结束原因与用量；结束标记前 EOF 记断流；首个文本前的错误事件与非 JSON 行可兜底；未声明流字段的 `generic_json` 目标仍判 `ineligible:stream` |
| **M12 Key 自动禁用** | 运维开关 `disable_key`；网关按渠道 `key_auto_disable` 阈值自动写开关（审计、无 TTL、多实例同 id）；最后一把可用 Key 保留；指标 `zevroute_key_auto_disabled_total` | 连续 `upstream_auth` 达到阈值的 Key 被停用并进审计，其后请求不再使用它；成功或超出窗口后重新计数；长冷却不阻断累计；最后一把 Key 不被停用；写开关失败时 Key 恢复可用；删除开关后 Key 立即恢复 |
| **M13 全局模型规则** | `model_rules`（按请求模型 glob 限定 Target）与 `unknown_model`；剔除原因 `ineligible:model_rule` / `ineligible:unknown_model` | 第一条命中的规则生效；未知模型只走 `unknown_model` 列出的 Target；不带模型名或未配置时不受限；目标列表拼写错误、重复规则在发布校验时被拒 |
| **M14 影子输出对比** | 影子规则 `compare.fields`（JSON 路径一致率）与 `compare.similarity`（embedding 余弦相似度）；主请求输出随任务传递；Console 影子页展示 | 字段比较区分 match / mismatch / missing / not_json；相似度与 mock 嵌入的期望值一致；embedding 失败计数且不影响其他比较；concurrent 模式同样比较；任一侧失败时不比较 |
| **M15 Vertex 补全** | `gemini` 方言 `endpoint.embeddings_format: predict`、`cache_path`、`cache_model`；内置 `vertex-gemini` 支持 Embedding 与显式上下文缓存 | Vertex 形状的 `:predict` 请求（instances、维度、task_type）与响应（向量、用量）正确转换；缓存建在项目与区域下并以完整模型资源名创建，后续请求引用完整缓存名；均使用服务账号 token |

> 渠道上架、开关、发布这三页是日常操作入口，随 M2 交付；观测类页面排在能力对齐之后，迁移阶段观测依赖既有监控即可。

---

## 16. 配置转译与迁移

目标：**既有网关的每一项分流能力在本项目中都有原生对应；既有配置不要求字段兼容，通过转译器生成等价 Release。**

### 16.1 能力对照

| 既有能力（通用描述） | 本设计中的承载 |
|---|---|
| 按模型族的路由单元 + 百分比分流 + 默认渠道 | 场景规则按 `model` 匹配 → chain；Stage 权重 + `default` |
| 调用方级覆盖、模型级覆盖、场景级覆盖 | 场景规则 `match.caller` / `match.model` + `override` / `chain_ref`（显式替换，转译器负责把深合并展开成最终值） |
| 忙闲时段百分比、时段 Key 池 | `schedules`、凭据池时段 |
| 端点池（同一渠道多个加权路径前缀，粘性选择） | 拆成多个 Provider/Target，同 Stage 加权；同 `fault_domain` |
| 多套"主渠道车道"（折扣池、低价档、配额渠道优先） | Chain 首个 Stage，`pick: lane` + `default: skip`；车道间优先顺序 = 多个 lane Stage 依次排列 |
| 车道失败回到普通路由且排除所有车道渠道 | 下一 Stage + `exclude_tried` / `exclude_group` |
| 不同决策点不同的分桶输入 | Stage 级 / 影子规则级 `hash` |
| 自适应份额（按渠道或按场景作用域、阶梯恢复、份额溢出到指定车道） | Breaker `state: shared` + `scope` + `spillover` |
| 各渠道 → 官方渠道兜底（超时/状态码白名单/其他错误/预留） | 候选级 `fallback` + Budget `max_reserve_ratio` |
| 一次性跨渠道切换（带最少启动预算） | 两 Stage 链 + `min_start_ms` |
| 声明式多阶段调度（`on` 条件、故障域、预留） | Stage `enter_on` + `fault_domain` + `guarantee_ms` |
| 渠道内重试（次数、退避、超时也重试） | `max_attempts_per_target` + `retry_on` |
| 手动断路器（配置过期 fail-closed、发送前二次检查） | 运维开关 `fail_mode` + 发送前检查点 |
| 进程级端点熔断（快速熔断、单探针恢复）、分布式池熔断 | Breaker `fast_trip`（local）+ `state: shared` |
| 模型级禁用 | `disable_model` 开关 |
| 资格规则（模态、思考参数、分辨率、模型白名单、未知模型只走官方） | 目标能力集 + `native` 白名单 + `model_rules` / `unknown_model` |
| 场景配额（N 次 / 5h）、每 Key 剩余额度 | `StateStore` 窗口配额，作用域 `provider×scene` 等 |
| 按场景独立 Key 做计费归属 | 每场景独立 Target/凭据 |
| 配额渠道专属提示词、兜底时换模型 | `prompt_variants` + 下一 Stage 指向另一模型目标 |
| 服务档位请求头（低价档/优先档） | `set_headers` + `class` |
| 场景级时延预算、调用方截止时间 | `budget_ms` / 规则 `override.budget_ms` / `X-ZR-Deadline` |
| 同步/持久化影子、跨模型影子、代次失效、按场景规则覆盖通用规则 | 影子 `inline` / `durable`、`shadow_generation`、场景规则 |
| 显式上下文缓存 | §8.2 |
| 媒体准备（转存、签名、内联、本地/远端/溢出、失败回退原始引用、产物复用） | §8.3 |
| 准入上限、媒体并发槽、Draining | §8 |
| 私有请求/响应格式与错误类型 | `IngressCodec` |
| 每个渠道一个专用适配器（鉴权、模型前缀、原生/兼容协议、响应信封里的状态码、内容安全关键词） | 方言（§2.8）；转译器为每个既有渠道生成一份方言，渠道新增不再需要代码 |
| 稳定分桶（固定前缀 + 请求 ID，mod 100） | `hash: compat` |

### 16.2 `zrctl import`

```
zrctl import --from <format> --input legacy-routing.json --out release.yaml --report report.md
```

- `--from` 指定 `ConfigImporter` 插件；转译器是代码，针对具体的既有格式实现，不进核心配置模型。
- 输出：
  - `release.yaml`：可直接 `validate` / `plan` / `publish` 的 Release；
  - `report.md`：逐字段对照表，每个源字段标注 `mapped`（已转译，附目标路径）/ `defaulted`（源未配置，使用既有系统的隐式默认值，附默认值来源）/ `unsupported`（必须为空，否则视为能力缺口）。
- 既有系统写死在代码里的行为（特定场景的预算、固定的预留常量、按渠道的重试集合）由转译器以**显式配置**输出，并在报告中标注"原为代码常量"。

### 16.3 对齐验证与切流

1. **决策回放**：用既有系统的请求日志（场景、模型、调用方、请求 ID、特征、时间）驱动新 planner，对比"首选渠道"与既有系统的实际选择。兼容分桶下，首选渠道一致率应为 100%；不一致的样本逐条进入报告。命令：`zrctl replay --config release.yaml --log requests.jsonl [--from <format>] [--min-rate 1.0]`。日志可以是 `importer.Record` 的 JSON Lines；也可以是既有系统的原始格式，由转译器实现 `LogConverter` 来读取。回放时所有目标都按健康、无开关处理，只比较路由策略本身。
2. **兜底行为对照**：在 mockupstream 中复现既有系统的典型故障（渠道超时、429、5xx、连接拒绝、配额满、断路器打开），对比两侧 attempt 序列。
3. **镜像运行**：旧网关把一小部分真实请求镜像给新网关。新网关以 `--mode plan-only` 运行时只计算并记录选路计划、不调用上游（零成本）；以 `--mode mirror` 运行时真实调用但结果只用于对比、不返回调用方（有成本，需限比例）。
4. **按场景切流**：调用方侧按场景 1% → 10% → 50% → 100% 切到新网关；回退 = 把该场景切回旧网关。切流期间两侧使用同一份转译后的策略，变更冻结或双写。
5. **行为差异显式化**：既有系统中渠道之间不一致的重放行为，转译时按渠道分别输出 `submit_semantics` / 场景 `replay`，以保留原行为；若要统一，作为迁移完成后的独立变更。

---

## 附录 A：从一线业务中提炼的经验（设计依据）

这些规则不是凭空设计，而是来自一个在生产环境中服务多类业务场景（内容审核、多模态内容分析、长文本规划、结构化抽取）的内部网关的演化经验。该网关是边用边堆出来的，问题本身很有代表性：

1. **路由键应该是场景**。以模型族为路由键、场景作为覆盖层和旁路"车道"不断叠加，最终会出现 4–5 套互相覆盖的"主渠道"机制，优先级只能写在文档里。
2. **预留时间公式要统一，并按剩余预算封顶**。固定预留 30s 会让 20s 预算的请求永远轮不到主渠道；"预留 ≤ 剩余一半"让两层各得一半。
3. **"已提交且结果不明"必须有统一规则**。在一个渠道上严格不重放、在另一个渠道上超时就切走，这种不一致只会在事故中暴露。
4. **只有可证明未提交的连接错误才算安全重试**。连接拒绝、DNS 失败可以；通用超时、连接重置、写入后断开不可以。
5. **熔断的失败口径只能有一个**。多套"什么算失败"的谓词会导致同一次故障在不同熔断器里表现不同；取消、客户端错误、预处理失败都不应计入。
6. **低流量场景的熔断要能按 target 聚合**，否则永远达不到最小样本数。
7. **自适应份额要渐进恢复**（5%→100% 阶梯 + cooldown 翻倍），并且只用真实请求做探针。
8. **429 不能一码三用**。网关准入拒绝（可安全重试）与上游限流（可能已经触发兜底）对调用方含义完全不同。
9. **便宜/慢/优先这类档位应是属性而非渠道名**，否则路由无法据此推理。
10. **配置兼容性必须是硬门禁**：老版本运行时把新字段当非法配置、静默把场景降级成普通路由，是最隐蔽的事故来源。
11. **"被兜底救回来的失败"必须可见**：主渠道失败率被成功的兜底掩盖时，没有 attempt 级指标就发现不了成本和延迟在悄悄恶化。
12. **临时开关要有 TTL**：为一次故障打开的熔断开关，很容易变成没人记得关的永久配置。
