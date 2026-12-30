# 路由与兜底

> [ZevRoute](../../README.md) › [文档](../../README.md#文档)

场景怎样选目标、什么时候兜底、熔断与份额怎样恢复，以及响应模型名和优先级档位。

## 共享状态、自适应份额、时段与灰度

**共享状态**：`zevroute serve --redis redis://host:6379/0`（或 `--redis env://VAR`）启用 Redis。不加时所有状态都在进程内。

- 窗口配额（`limits.window_quota`）在所有副本间共享，`scope: provider_scene` 让每个场景在该渠道有独立额度。Redis 不可用时配额**拒绝使用**（`skipped:quota_unavailable`），请求走同层其他候选，宁可少用也不超用。
- 并发上限仍按实例计算。
- 熔断器设置 `breaker: {state: shared}` 后，全集群共用一个熔断状态和恢复份额，半开探针全集群只放行一个请求。本地熔断仍然保留，用于快速熔断。Redis 不可用时共享熔断**保持最后一次读到的状态**（从未读到则视为健康），并计入 `zevroute_state_store_errors_total`。

**自适应份额**：熔断恢复后不再直接放开全部流量，而是按 `ramp_steps`（默认 5% → 10% → 25% → 50% → 100%）逐级放量。每一级至少持续 60 秒、积累 20 个样本，且失败率低于 25% 才进入下一级；某一级失败率达到 `open_ratio` 就重新熔断，冷却时间翻倍。候选设置 `adaptive: true` 后，它的权重会乘以当前份额，让出的份额交给 `spillover` 指定的目标（未指定则按比例分给同层其他候选）。熔断打开时，它的全部份额也会交给 `spillover`，请求留在本层，不再降级到下一层。`pick: lane` 车道同样适用，并保持粘性：份额变大时，原本留在车道里的请求不会被移出。

```yaml
candidates:
  - {target: flash@relay, weight: 70, adaptive: true, spillover: flash@official}
  - {target: flash@official, weight: 30}
```

**多跳溢出**：默认只溢出一跳，收到份额的目标照单全收。Stage 设置 `spillover_max_depth`（1–4）后，份额可以沿链继续溢出：

```yaml
- name: discount
  spillover_max_depth: 3
  candidates:
    - {target: flash@relay-a, weight: 60, adaptive: true, spillover: flash@relay-b}
    - {target: flash@relay-b, weight: 20, adaptive: true, spillover: flash@quota}
    - {target: flash@quota, weight: 20, adaptive: true, spillover: flash@official}
```

- 从第二跳起，收到份额的目标如果本身是带 `spillover` 的 adaptive 候选，只留下"份额 × 自己的恢复系数"，其余继续往下溢出；它的熔断打开时整份往下传。不是候选、或没有 `spillover` 的目标就是链的终点。
- `pick: lane` 车道按位置粘性分配，不按系数折算：被让出的请求沿链往下走，只跳过熔断打开的目标。
- 设置了大于 1 的深度时，发布校验拒绝成环的链和长于 `spillover_max_depth` 的链。
- `zrctl plan` 和 Console 计划模拟会列出每一跳（`~ spill a -> b (hop 1) share 30`）。

**时段权重（schedules）**：在指定时区的忙时窗口内覆盖某一层的候选权重。窗口可以跨午夜，跨午夜的窗口算作开始那一天。

```yaml
schedules:
  - {name: cn-evening, tz: Asia/Shanghai, busy: "19:00-01:00", days: [fri, sat], stage: discount, weights: {flash@relay: 30, flash@official: 70}}
```

**灰度 / A/B（variants）**：把场景默认链上固定比例的请求（按 `routing_key` 稳定分桶，精度 0.01%）切到另一条链。命中规则并换了链的请求不参与切分。响应头 `X-ZR-Variant`、trace 和 `zevroute_requests_total{variant}` 都会标出所属 variant。

```yaml
variants:
  - {name: self-hosted-trial, percent: 5, chain_ref: post-analysis-self-hosted}
```

## 兜底时机与熔断作用域

**按失败耗时分流**：快速失败（连接被拒、立即返回的 503）换同级渠道通常就能成功；拖到很久才失败的，再试同级多半还是慢，应该直接去最终兜底。

```yaml
scenes:
  chat:
    budget_ms: 20000
    max_peer_hops: 1                 # 整个请求在 Stage 内最多换一次 target
    chain:
      - name: primary
        pick: ordered
        candidates:
          - {target: flash@relay-a, fallback: {max_elapsed_ms: 3000}}   # 慢于 3s 的失败不换 relay-b
          - {target: flash@relay-b}
      - name: final
        candidates: [{target: flash@official}]
```

- 候选 `fallback.max_elapsed_ms`：失败耗时超过它时，本 Stage 余下候选记 `skipped:elapsed_exceeded`，直接由下一 Stage 的 `enter_on` 决定。
- Stage `enter_on` 可以写 `"elapsed<3000"` 或 `"elapsed>=3000"`（毫秒），与 outcome 条件同时满足才进入。只写耗时条件时 outcome 用默认集合。只有耗时条件不满足时，这个 Stage 被跳过（`skipped:elapsed_exceeded` / `skipped:elapsed_below`），请求继续看后面的 Stage。
- `max_peer_hops` 限制 Stage 内换 target 的次数，同 target 重试和对冲不计；用完后记 `skipped:peer_hops_exceeded` 并进入下一 Stage。

**熔断作用域与失败口径**：

```yaml
providers:
  relay:
    breaker:
      scope: target_scene            # target（默认）| provider | target_scene
      count_on: [unavailable, timeout, overloaded]
```

- `scope: provider` 让同一 provider 的所有 target 共用一个熔断器；`target_scene` 每个场景一个，某个场景的失败不影响其他场景的份额。`state: shared` 同样按作用域共享。
- `count_on` 只把列出的 outcome 计为失败，必须是默认计入失败的类别；其余结果不计入。去掉 `connect_failed` 后，快速熔断也不会被连接失败触发。
- `/admin/state` 和 Console 的熔断键为 `<target>`、`provider:<provider>` 或 `<target>|<scene>`。

## 全局模型规则

`model_rules` 按调用方请求的模型声明哪些 Target 可以承接，`unknown_model` 限定没有规则命中的模型。两者对所有场景生效，是资格过滤的底线：场景链、选择器、`force_target` 开关都绕不过去。

```yaml
model_rules:
  - {model: "flash-3.8", targets: ["flash@official"]}   # 新版本先只走官方渠道
  - {model: "flash-*", targets: ["flash@*"]}            # 其余 flash 系列可以走转售渠道
unknown_model: {targets: ["*@official"]}                # 没有规则命中的模型只走官方渠道
```

- `model` 是请求模型名的 glob，不区分大小写，比较前先去掉 `models/` 等前缀（与场景规则的 `match.model` 一致）。规则按顺序匹配，第一条命中的生效。
- `targets` 写 Target 名或名字的 glob。每一项至少要匹配一个 Target，否则发布校验失败，避免拼写错误让模型悄悄无处可去。
- 被排除的候选记为 `ineligible:model_rule` 或 `ineligible:unknown_model`，在 trace、Plan Simulator 和 `zrctl plan` 里可见。
- 请求没有带模型名时不受限制。不配 `unknown_model` 时，未知模型也不受限制。
- 影子流量不受这两条规则限制：影子目标是运维显式指定的评估对象，可以评估别的模型。

## 响应模型名与优先级档位

### 响应里的 model

场景的 `response.model` 决定返回给调用方的 `model` 字段：

```yaml
scenes:
  chat:
    response: {model: logical}   # upstream（默认）/ logical
```

- `upstream`（默认）：上游实际回答的模型名，和以往一样。
- `logical`：调用方请求里写的 `model`。缓冲响应、流式的每个 chunk、Embedding，以及 `/v1/messages`、`/v1/responses` 入口都会改写。请求里没写 `model` 时仍返回上游名。
- 不论哪种模式，上游模型名都在响应头 `X-ZR-Upstream-Model` 里。

### 优先级档位

调用方用请求头 `X-ZR-Priority: critical | standard | batch` 指定这次请求的优先级。

- **只能降，不能越级升**：上限是场景的 `priority`（默认 `standard`）和 `max_priority` 中较高的一个，超过上限按上限处理；不认识的值返回 400。
- 生效的级别同时用于准入排队，并在响应头 `X-ZR-Priority-Effective`、trace 的 `priority` 里回显。
- 级别映射到上游档位，靠方言的 `priority` 块和 provider / target 的 `priority_values`（target 覆盖 provider，provider 覆盖方言）：

```yaml
dialects:
  my-vendor:
    extends: openai
    priority:
      header: X-Vendor-Tier          # 或 field: "$.service_tier"，二选一
      values: {batch: flex}
      traffic_header: X-Vendor-Traffic   # 上游回报的流量类型；traffic_field 按响应体路径读（仅缓冲响应）
providers:
  openai-main:
    dialect: openai
    priority_values: {critical: priority, batch: flex}
targets:
  gemini-pt:
    provider: vertex-main
    priority_values: {critical: dedicated}   # 预置吞吐量的 target
```

- 内置方言已经声明好位置，但不带档位值，需要在 provider 或 target 上显式写 `priority_values` 才会发送：
  - `openai`：`service_tier` 字段；
  - `anthropic`：`service_tier` 字段，流量类型读 `usage.service_tier`；
  - `vertex-gemini`：`X-Vertex-AI-LLM-Request-Type` 头，流量类型读 `usageMetadata.trafficType`。
- 某个级别没有档位值就什么都不发。实际发出的档位记在 attempt 的 `tier`。上游回报的流量类型记在 `traffic_type`，并通过响应头 `X-ZR-Upstream-Traffic-Type` 回显。流式响应只能从响应头读流量类型。
