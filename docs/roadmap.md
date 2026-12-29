# ZevRoute 后续方案与里程碑（M16 起）

> 状态：规划中。M1–M15 的完成情况见 [README](../README.md#实现状态)，设计依据见 [design.md](design.md)。
> 本文按优先级排列。每个里程碑都写明配置面、行为、可观测性和验收方式，实现时以 design.md 中对应章节的"实现说明"为准。

## 0. 背景

M1–M15 已覆盖路由、兜底、预算、熔断、方言、媒体准备、影子与发布治理的主干。对照生产网关近期的演进，剩下的缺口集中在五类：

| 类别 | 现状 | 缺口 |
|---|---|---|
| 结构化输出 | `json_contract` 只校验 JSON 是否合法 | 不按调用方 schema 校验；schema 不按厂商方言降级 |
| 兜底时机 | `enter_on` 只看状态码 / outcome | 没有"失败得快才切同级"的耗时条件；单请求的同级切换次数不受限 |
| 熔断作用域 | design.md §5 定义了 `scope`，代码只按 target 区分 | `provider` / `target×scene` 未实现；计入失败的 outcome 不可配 |
| 份额溢出 | 只有一跳 `spillover` | 不支持多跳链、逐跳衰减、成环检查 |
| 媒体与计量 | 下载时限制大小；usage 只有输入/输出 token | 没有发送前大小探测；没有缓存 token；没有用 usage 判定结果是否完整；上游错误摘要未统一脱敏 |

原则不变：

- 厂商差异写在方言数据里，不写进代码；
- 只有一个失败口径（outcome 表）；
- 新字段一律经严格校验，老版本运行时必须拒绝含新字段的 Release；
- trace 和日志不记录模型输出与请求内容。

---

## M16：输出 Schema 契约

**目标**：输出不符合调用方给的 JSON Schema 时，记为一次可兜底的失败，并计入健康度。

### 配置

```yaml
scenes:
  extract:
    output:
      schema: enforce        # off（默认）| observe | enforce
      max_errors: 3          # trace 中记录的校验错误条数上限
```

- `observe`：只校验、记指标，不改变结果，用于上线前评估不匹配率；
- `enforce`：不匹配记为 `schema_mismatch`，按兜底链继续。

### Schema 来源（入口协议）

| 入口 | 字段 |
|---|---|
| OpenAI | `response_format.json_schema.schema`（`strict` 不影响网关校验） |
| Gemini | `generationConfig.responseJsonSchema`，其次 `responseSchema`（OpenAPI 子集，先升级为 JSON Schema） |
| Responses | `text.format.schema` |
| Anthropic | 无标准字段，不校验 |

### 行为

- 新 outcome `schema_mismatch`：`DefiniteFailure`、计入失败、可兜底、调用方状态码 502。可以在 `enter_on` / `retry_on` 中引用。
- 校验器使用 JSON Schema 2020-12，第三方库需要 Apache-2.0 兼容、纯 Go。每个 Release 编译期缓存 schema，按请求 schema 的哈希做 LRU，避免重复编译。不支持的关键字视为通过，并记一次指标。
- 流式：只有启用了首事件确认、需要整段缓冲的场景才能 `enforce`。已经开始回写的流只能 `observe`，配置校验阶段会拦下 `stream + enforce` 且未缓冲的组合。
- 影子：两侧分别校验，结果写进影子对比（新增字段 `schema: both_ok / primary_only / ...`）。

### Schema 降级（方言）

上游对 schema 的支持各不相同。降级规则声明在方言里，只作用于发往上游的副本，校验始终用原 schema：

```yaml
# dialect
request:
  schema_lowering:
    field: responseJsonSchema     # 或 responseSchema；含 additionalProperties 时强制 responseJsonSchema
    ops: [drop_unique_items, nullable_union, strip_null_enum, numeric_enum_to_range]
```

- `nullable_union`：`type: [T, "null"]` → `type: T, nullable: true`；
- `strip_null_enum`：从 `enum` 中去掉 `null`，并改为 nullable；
- `numeric_enum_to_range`：数字 `enum` → `minimum` / `maximum`（有损，所以必须用原 schema 校验）；
- `drop_unique_items`、`drop_keywords: [...]`：通用的删除关键字。

内置 `gemini` / `vertex-gemini` 方言给出默认降级集合。

### 可观测性

- `zevroute_output_schema_total{scene,target,result=ok|mismatch|unsupported|skipped}`；
- trace 记录 `schema_path`、`keyword`、缺失属性名，不记输出值。

### 验收

mockupstream 增加"返回缺字段 / 类型错误的 JSON"场景，验证以下几点：

- `enforce` 下兜底到下一个候选；
- 熔断计数增加；
- `observe` 下结果不变，只有指标变化；
- 降级后的请求体与快照一致，校验用的是原 schema。

---

## M17：兜底时机与熔断作用域

**目标**：一是让"快速失败"和"慢失败"走不同的兜底路径；二是实现 design.md §5 已定义的熔断作用域。

### 耗时条件

```yaml
fallback:
  on: [connect_failed, overloaded, unavailable]
  max_elapsed_ms: 3000      # 失败那次耗时不超过 3s 才进入该候选
stages:
  - name: peer
    enter_on: ["overloaded", "elapsed<3000"]
```

- 候选级 `fallback.max_elapsed_ms` 和 Stage `enter_on` 的 `elapsed<N` 条件，比较对象都是"上一次 attempt 的耗时"；
- 超时类失败（`timeout`）天然不满足条件，直接进入后续 Stage（通常是最终兜底）。

### 同级切换次数

```yaml
scenes:
  x:
    limits:
      max_peer_hops: 1   # 同 Stage 内跨 target 的切换次数上限，不含同 target 重试
```

### 熔断作用域与失败口径

- Breaker `scope: target | provider | target×scene` 落地。键分别为 `target`、`provider`、`target|scene`，三种作用域都支持 `state: shared`。
- Breaker `count_on: [...]`：从默认的计入失败集合里收窄。例如只统计大概率已经计费的失败，排除 `connect_failed`。不能加入默认集合之外的 outcome。
- 迁移：默认值保持 `scope: target`，行为不变。

### 可观测性

- `zevroute_breaker_state` 增加 `scope` 标签；
- trace 中的 attempt 增加 `skip_reason: elapsed_exceeded | peer_hops_exceeded`。

### 验收

- mockupstream 构造"快速 503"和"慢 503"两种故障，验证前者进 peer、后者进最终兜底；
- 低流量场景用 `target×scene` 作用域时，不影响其他场景的份额。

---

## M18：多跳溢出链

**目标**：主车道让出的份额可以沿链路继续溢出，健康度逐跳衰减。

```yaml
candidates:
  - target: a
    spillover: b
  - target: b
    spillover: c          # a 让出的份额先给 b，b 不健康时再给 c
spillover:
  max_depth: 3
  decay: multiply        # 下游份额 = 上游让出份额 × 下游自适应因子
```

- 编译期做成环检查和深度检查，超过 `max_depth` 时拒绝发布；
- planner 每个请求最多沿链走一次，`zrctl plan` 输出完整的溢出路径和每一跳的有效份额；
- 验收：决策回放覆盖三跳场景；Console 的计划模拟能展示链路。

---

## M19：媒体前置检查与输出模式

**目标**：在下载或发送之前拦下过大的媒体，并把转存与回退的边界收紧。

| 功能 | 配置 | 行为 |
|---|---|---|
| 大小探测 | `media.probe_size: range` | 发 `Range: bytes=0-0` 读 `Content-Range` 总长；超限记 `media_too_large`（`RequestInvalid` 类，不计入熔断，不兜底）；拿不到长度时照常继续 |
| 公开 https 输出 | `output: public_https` + `public_base_url` | 转存后返回不签名的公开地址，适用于公开读的桶或 CDN |
| 转存来源白名单 | `rehost_hosts: [exact hosts]` | 只转存精确匹配的 host，其余按原引用发送或拒绝（由 `on_unlisted` 决定） |
| 回退约束 | `on_failure: original_refs` + `original_refs_hosts` | 回退原始 URL 时只允许 HTTPS 且 host 在白名单内，否则直接失败 |
| 分输出模式超时 | `timeouts: {inline_base64: 8s, signed_https: 15s}` | 同一管线按输出模式分别设上限 |
| 显式 MIME | 请求 part 的 `mime_type`（或 `zr_native.mime_type`） | 优先于探测结果，避免上游误判 |

验收：mockupstream 媒体服务支持 Range 请求、不返回长度、返回 416 三种情况；SSRF 相关用例（私网、重定向到私网）继续通过。

---

## M20：用量、完整性与错误脱敏

**目标**：计量完整，能用 usage 发现"上游返回成功但实际没读输入"这类静默失败。

### 缓存 token

- 统一用量结构增加 `cached_input_tokens`，来源：OpenAI `prompt_tokens_details.cached_tokens`、Anthropic `cache_read_input_tokens`（加 `cache_creation_input_tokens`）、Gemini `cachedContentTokenCount`；
- 进指标 `zevroute_tokens_total{kind=cached_input}`、trace 和成本估算（Target 定价增加缓存价格）。

### 完整性规则（方言或场景）

```yaml
integrity:
  - name: media_ingestion
    when: "features.images > 0 && usage.input_tokens < features.images * 200"
    outcome: invalid_output
    detail: media_ingestion
```

- CEL，可用变量为 `usage`、`features`（图片数、音视频时长等计数）、`target`、`response.headers`；
- 渠道指纹这类厂商相关规则写在方言里，不进核心。

### 用量事件

- 每次 attempt 拿到 usage 后、做输出校验之前，发出一条不含内容的用量事件（scene、target、key 别名、上游请求 id、token 数、outcome）；
- 投递目标可插拔：日志、OTel span event、HTTP webhook，失败只记指标；
- 上游请求 id 在读取响应体之前就写入事件，读体失败也能对账。

### 上游错误摘要脱敏

- trace 和日志只保留上游错误的 `status`、`code`、`type`，message 截断到 200 字符；读取上限 4 KiB；
- 内置规则过滤 Key、URL 查询参数、邮箱等疑似敏感串。

验收：三种协议族的缓存 token 解析都有用例；完整性规则命中后按 `invalid_output` 兜底；错误摘要的快照测试中不出现输入内容。

---

## M21：兼容性小项

| 项 | 说明 |
|---|---|
| 响应里的 model 字段 | 增加 `response.model: logical | upstream`（默认 `logical`，先核实当前行为）；upstream 模型名放在 `X-ZR-Upstream-Model` 头 |
| Gemini 空内容清理 | 原生 Gemini 请求去掉空 text part，以及只含空 part 的 `systemInstruction` |
| 优先级档位 | 入口头 `X-ZR-Priority` 映射到 Target `class` / 方言头；响应回显 `X-ZR-Priority-Effective` 和上游返回的流量类型 |
| Key 与地址一起轮换 | 托管 secret 可以是 `{key, base_url}` 结构，每个请求解析；`base_url` 只能是 Release 中该 provider 允许的 host 之一 |

---

## 排期与依赖

| 里程碑 | 依赖 | 规模估计 | 说明 |
|---|---|---|---|
| M16 | — | 大 | 改动最大、收益最高；schema 降级与校验一起做 |
| M17 | — | 中 | 和 M16 相互独立，可以并行 |
| M18 | M17（作用域落地后再加衰减） | 中 | |
| M19 | — | 中 | |
| M20 | M16（完整性规则复用输出校验的 outcome 路径） | 中 | |
| M21 | — | 小 | 可以穿插在任意里程碑之间 |

每个里程碑统一要求：

- 文档：design.md 对应章节补"实现说明"，README 实现状态同步更新；
- 配置：`zrctl validate` 覆盖新字段，`zrctl plan` 能展示新行为；
- 测试：mockupstream 故障场景、e2e、`go test -race ./...`；
- 迁移：`zrctl import` 的对齐报告把新映射到的字段从 `unsupported` 改为 `mapped`。
