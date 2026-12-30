# ZevRoute 后续方案与里程碑（M16 起）

> 状态：M16–M21 已完成，随 v0.1.0 发布（版本与发布流程见 [releasing.md](releasing.md)）。M1–M21 的完成情况见 [CHANGELOG](../CHANGELOG.md)，用法见 [docs/guide](guide/)，设计依据见 [design.md](design.md)。
> 本文按优先级排列。每个里程碑都写明配置面、行为、可观测性和验收方式，实现时以 design.md 中对应章节的"实现说明"为准。

## 0. 背景

M1–M15 已覆盖路由、兜底、预算、熔断、方言、媒体准备、影子与发布治理的主干。对照生产网关近期的演进，剩下的缺口集中在六类：

| 类别 | 现状 | 缺口 |
|---|---|---|
| 结构化输出 | M16 已补：`output.schema` 与 `schema_lowering` | 流式回答暂不校验 |
| 兜底时机 | M17 已补：耗时条件与 `max_peer_hops` | — |
| 熔断作用域 | M17 已补：`scope` 与 `count_on` | — |
| 份额溢出 | M18 已补：`spillover_max_depth` | — |
| 媒体前置检查 | M19 已补：`probe_size`、`public_https`、`rehost_hosts`、`original_refs_hosts` | — |
| 计量与错误脱敏 | M20 已补：缓存 token、`integrity`、用量事件、错误摘要 | — |
| 兼容性小项 | M21 已补：`response.model`、Gemini 空 part 清理、优先级档位、Key 与地址一起轮换 | — |

原则不变：

- 厂商差异写在方言数据里，不写进代码；
- 只有一个失败口径（outcome 表）；
- 新字段一律经严格校验，老版本运行时必须拒绝含新字段的 Release；
- trace 和日志不记录模型输出与请求内容。

---

## M16：输出 Schema 契约（已完成）

**目标**：输出不符合调用方给的 JSON Schema 时，记为一次可兜底的失败，并计入健康度。

落地内容（细节见 [输出契约与计量](guide/output.md#输出-schema-校验)、design.md §2.3 `output`、§2.8 `schema_lowering`、§4.4）：

- 场景 `output: {schema: off | observe | enforce, max_errors}`；新 outcome `schema_mismatch`（确定失败、计入熔断、可兜底、502），已加入默认 `enter_on`。
- Schema 来源：各入口先归一成 chat 请求，统一读 `response_format.json_schema.schema`；Responses 入口的 `text.format` 在归一时已转成这个字段。Anthropic 兼容入口没有标准 schema 字段，不校验；网关没有 Gemini 形状的入口，不需要另读 `responseSchema`。
- 校验器：JSON Schema 2020-12（Apache-2.0 的纯 Go 实现），不加载外部 `$ref`，编译结果按内容哈希做 LRU 缓存。
- 流式：与规划不同，流式请求一律不校验，记 `skipped`。网关目前没有"整段缓冲后再回写"的流式模式，等有了再支持 `enforce`。
- 影子：没有单独加 `schema` 对比字段，而是影子目标沿用场景的模式。`enforce` 下不符合即影子侧失败，体现在现有的 `primary_only` 等一致性分类里。
- 降级：方言顶层 `schema_lowering: {field, ops, drop_keywords}`（规划里写在 `request` 下，但 `request` 是映射操作列表，所以挪到了顶层）。为避免改变现有部署的行为，内置 `gemini` / `vertex-gemini` 不带默认降级，需要时由 extends 出来的方言开启。
- 可观测：`zevroute_output_schema_total{scene,target,result}`；trace 的尝试记录 `schema_path`、`keyword`、缺失属性名，不记输出值。Console 把 `schema_mismatch` 归入"输出无效"一类。

---

## M17：兜底时机与熔断作用域（已完成）

**目标**：一是让"快速失败"和"慢失败"走不同的兜底路径；二是实现 design.md §5 已定义的熔断作用域。

落地内容（细节见 [路由与兜底](guide/routing.md#兜底时机与熔断作用域)、design.md §2.4、§5）：

- 候选 `fallback.max_elapsed_ms`：失败耗时超过它时跳过本 Stage 余下候选（`skipped:elapsed_exceeded`），由下一 Stage 的 `enter_on` 决定去向。规划里写成"才进入该候选"，实现时明确为"该候选失败后能否换同级"。
- Stage `enter_on` 支持 `"elapsed<N"` 和 `"elapsed>=N"`。只有耗时条件不满足时跳过该 Stage 继续往后判断（outcome 不满足仍结束请求，行为不变）；`>=` 是为"慢失败专用 Stage"补的，规划里没有。
- `max_peer_hops` 放在场景顶层（场景没有 `limits` 字段）。
- 熔断 `scope: target | provider | target_scene`（规划里的 `target×scene` 不便在 YAML 里书写，改名 `target_scene`），`count_on` 收窄失败口径。规划器的健康接口带上场景名；Console 场景页按场景取对应熔断器，Target 页对 `target_scene` 取最差状态，计划模拟同时接受 target 名和熔断键。
- 可观测：跳过原因写进 trace 的 `skipped` 尝试与 `zevroute_skips_total{reason}`，没有另加 `skip_reason` 字段。design.md 指标表里的 `zevroute_breaker_state` 目前并未实现，熔断状态通过 `/admin/state` 与 Console 查看，因此没有加 `scope` 标签。

---

## M18：多跳溢出链（已完成）

**目标**：主车道让出的份额可以沿链路继续溢出，健康度逐跳衰减。

落地内容（细节见 [路由与兜底](guide/routing.md)「多跳溢出」、design.md §5）：

- Stage `spillover_max_depth`（默认 1，即原有一跳行为，上限 4）。规划里写成独立的 `spillover: {max_depth, decay}` 块，但候选的 `spillover` 已是目标名字段，所以改为 Stage 字段；衰减方式只有"乘以下游自适应因子"一种，没有设 `decay` 选项。
- 链沿本 Stage 的候选声明走：收到份额的目标是带 `spillover` 的 adaptive 候选时继续往下，否则就是链尾。
- 车道（`pick: lane`）不按系数折算，只越过熔断打开的目标。
- 深度大于 1 时编译期拒绝成环与超长的链；深度为 1 时不检查，现有配置不受影响。
- 规划结果新增 `spills`（每一跳的 `from / to / weight / hop`），`zrctl plan` 与 Console 计划模拟展示。验收用规划器单测覆盖三跳折算、全部熔断时传到链尾和车道越过熔断目标，没有单独做决策回放用例。

---

## M19：媒体前置检查与输出模式（已完成）

**目标**：在下载或发送之前拦下过大的媒体，并把转存与回退的边界收紧。

落地内容（细节见 [请求处理](guide/requests.md#前置检查与输出模式)、design.md §8.3）：

- 大小探测放在管线的 `limits.probe_size: range`。超限记 `media_too_large`：413、`RequestInvalid` 类、不计入熔断，并且终止整个请求（不只是不兜底），因为换目标媒体也一样大。只有开了探测的管线才这样处理；没开时下载中超限仍是 `preprocess_failed`，保持原有兜底行为。开了探测但拿不到长度时，下载中超限同样记 `media_too_large`。
- `public_https` 的基地址配在对象存储上（`public_base_url`），对象键拼接与 `prefix` 规则一致。
- `rehost_hosts` / `on_unlisted` 放在管线 `limits` 里；`data:` URL 不受名单限制。
- `original_refs_hosts` 拒绝时记 `skipped:original_refs_refused`，与 `preprocess_failed` 区分。
- 分输出模式超时改为管线级上限 `limits.max_timeout_ms: {output: ms}`，与 Target `timeout_ms` 取小。规划里的 `timeouts` 写法会和 Target 的单值超时形成两套口径，所以只做上限。
- 显式 MIME 只支持媒体 part 对象里的 `mime_type`，入口校验格式（不合法返回 400）；没有做 `zr_native.mime_type`，因为它是请求级字段，无法对应到具体某个媒体。
- 验收：端到端用例覆盖支持 Range（206）、不返回长度、返回 416 三种来源，以及超限不下载、终止请求、名单外原样发送与拒绝、回退拒绝、公开地址、MIME 透传与剥离、超时上限；原有私网与重定向用例继续通过。

---

## M20：用量、完整性与错误脱敏（已完成）

**目标**：计量完整，能用 usage 发现"上游返回成功但实际没读输入"这类静默失败。

落地内容（细节见 [输出契约与计量](guide/output.md#用量完整性与错误摘要)、design.md §9）：

- **缓存 token**：用量结构增加 `cached_input`，另加 Anthropic 专有的 `cache_write`。
  - 口径统一为 OpenAI 的"输入含缓存"：Anthropic 的三个输入计数相加作为输入总数。
  - 指标标签沿用已有的 `direction`（规划里写成 `kind`），新增取值 `cached_input`、`cache_write`。
  - 定价增加 `cached_input_per_mtok`、`cache_write_per_mtok`，看板成本按差价折算。
  - 顺带补上了流式请求的 token 计数，以前流式不计数。
- **完整性规则**：场景和方言都可以配 `integrity`，变量与规划一致。差异：
  - `features` 给的是媒体个数，没有音视频时长：入口不解析媒体内容，拿不到时长。
  - `outcome` 限定为 `invalid_output`、`unavailable`、`content_filtered`。
  - 流式只记录不兜底，因为内容已经发给调用方。
- **用量事件**：
  - 投递目标是日志（`--usage-log`）和 HTTP webhook（`--usage-webhook`）。
  - OTel 没有单独做 sink，改为在尝试 span 上加 `gen_ai.usage.*` 属性，因为 span 本来就是按尝试生成的。
  - 事件在尝试结束时产生，规划里写的是"输出校验之前"。所有发出的尝试都产生事件，所以校验失败的尝试同样有事件，规划的目的已经达到。
  - 上游请求 id 在读响应头时取得，读体失败、超限的尝试也带着它。
- **错误摘要**：
  - 摘要只读错误体的前 4 KiB；错误规则（CEL）仍读前 64 KiB，避免已有规则失效。
  - 状态码沿用 attempt 已有的 `status`。
  - 脱敏规则比规划多一条：引号里 24 个字符以上的片段视为回显的请求内容，一并去掉。
- **验收**：
  - 三种协议族的缓存 token（缓冲与流式）都有端到端用例。
  - 完整性规则命中后按 outcome 兜底；流式命中只记录。
  - 用量事件带上游请求 id 和 token；被剔除的候选不产生事件。
  - 错误摘要用例中，trace 里不出现请求内容、Key、查询参数和邮箱。

---

## M21：兼容性小项（已完成）

落地内容（细节见 [路由与兜底](guide/routing.md#响应模型名与优先级档位)、[运维](guide/operations.md#托管密钥secret)、design.md §2.6 / §2.8 / §2.3）：

| 项 | 落地 |
|---|---|
| 响应里的 model 字段 | 场景 `response.model: upstream \| logical`；上游模型名总在 `X-ZR-Upstream-Model` 头 |
| Gemini 空内容清理 | `gemini` 协议族的最终请求体去掉空 text part、变空的 content、只剩空 part 的 `systemInstruction` |
| 优先级档位 | `X-ZR-Priority` → 方言 `priority`（头或字段）+ provider / target `priority_values`；回显 `X-ZR-Priority-Effective` 与 `X-ZR-Upstream-Traffic-Type` |
| Key 与地址一起轮换 | provider `key_base_url_hosts`；凭据值 `{key, base_url}`，每次请求解析 |

与规划的差异：

- **model 默认值是 `upstream`**，规划写的是 `logical`。核实后，当前行为是返回上游名：OpenAI 协议族原样透传，转译协议族也填上游名。默认改成 `logical` 会让已有调用方看到的 `model` 变掉，所以默认保持现状，需要时按场景打开。
- **Target `class` 没有单独做**：用 target 上的 `priority_values` 覆盖档位值来表达（例如预置吞吐量的 target 把 `critical` 映射成 `dedicated`）。路由上不按档位挑 target。
- **`X-ZR-Priority` 不能越级升**：上限是场景 `priority` 与新增的 `max_priority` 中较高者。生效的级别也用于准入排队。
- **内置方言只声明档位位置，不带档位值**：`service_tier=priority` 这类档位会改变计费，必须显式配置。
- **流式响应的流量类型只从响应头读**：流量类型在响应体里的上游（OpenAI、Vertex）流式时拿不到，因为响应头在第一个内容帧前就已发出。
- `base_url` 的约束比规划多两条：不能从 https 降为 http；provider 自己 `base_url` 的主机总是允许。
- `zrctl import` 的对齐报告不在本仓库：具体转译器在私有仓库，本仓库只提供通用框架，字段状态由转译器自己报告。

验收：

- e2e 覆盖两种 model 模式（缓冲、流式、Gemini 转译、`/v1/messages` 入口）。
- 优先级：降级、越级被限、`max_priority` 放开、未知值 400、头与字段两种承载、target 覆盖、流量类型（字段与头）。
- Gemini 清理：经方言映射写入的空 `systemInstruction` 被去掉。
- Key 地址：请求发往 Key 的地址；不在白名单内的地址使 Key 不可用；池里其他 Key 继续服务。

---

## 排期与依赖

| 里程碑 | 依赖 | 规模估计 | 说明 |
|---|---|---|---|
| M16 | — | 大 | 已完成 |
| M17 | — | 中 | 已完成 |
| M18 | M17（作用域落地后再加衰减） | 中 | 已完成 |
| M19 | — | 中 | 已完成 |
| M20 | M16（完整性规则复用输出校验的 outcome 路径） | 中 | 已完成 |
| M21 | — | 小 | 已完成 |

每个里程碑统一要求：

- 文档：design.md 对应章节补"实现说明"，CHANGELOG 与 docs/guide 同步更新；
- 配置：`zrctl validate` 覆盖新字段，`zrctl plan` 能展示新行为；
- 测试：mockupstream 故障场景、e2e、`go test -race ./...`；
- 迁移：`zrctl import` 的对齐报告把新映射到的字段从 `unsupported` 改为 `mapped`。
