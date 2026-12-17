# ZevRoute

按业务场景（Scene）路由、多层兜底的 AI 网关。调用方只声明"我在做什么"，ZevRoute 按场景的时延预算、能力需求、成本偏好和兜底链决定由哪个上游、哪个模型、哪把凭据来服务；失败时逐层降级，并为每个请求记录完整的 attempt trace。

- Go 单二进制数据面，etcd 存放不可变 Release，控制面不在请求路径上
- 统一的预算模型、Outcome 分类、熔断器和重放规则
- 调用方统一使用 OpenAI Chat Completions 接口；上游可以是 OpenAI 兼容、Anthropic Messages 或 Gemini generateContent，同一条兜底链可以跨协议切换

完整设计见 [docs/design.md](docs/design.md)。

> 状态：**M1（数据面核心）**，尚未发布正式版本，配置格式可能变化。

## 快速体验

需要 Docker。启动 etcd + Redis + ZevRoute + 可编程故障上游 + Prometheus：

```sh
cd deploy/compose
docker compose up -d --build
```

发一个请求（`comment-moderation` 场景，配置见 [examples/config.yaml](examples/config.yaml)）：

```sh
# 让模拟上游返回 JSON，满足该场景的结构化输出契约
for m in flash-relay flash-official small-self; do
  curl -s -X PUT localhost:8000/_mock/behaviors/$m -d '{"content":"{\"decision\":\"pass\"}"}'
done

curl -s localhost:8080/v1/chat/completions \
  -H 'Authorization: Bearer demo-token-change-me-0001' \
  -H 'X-ZR-Scene: comment-moderation' \
  -d '{"messages":[{"role":"user","content":"is this ok?"}]}' -D - 
```

注入故障，观察兜底：

```sh
curl -s -X PUT localhost:8000/_mock/behaviors/flash-relay    -d '{"status":503}'      # L5：降级到官方渠道
curl -s -X PUT localhost:8000/_mock/behaviors/flash-official -d '{"delay_ms":5000}'   # 再降级到自托管
curl -s -X PUT localhost:8000/_mock/behaviors/small-self     -d '{"status":500}'      # L6：返回场景预设结果
curl -s 'localhost:9090/admin/traces?limit=1'                                        # 查看 attempt trace
```

响应头 `X-ZR-Target` / `X-ZR-Stage` / `X-ZR-Fallback` 说明了本次由谁服务、是否发生兜底。指标在 `localhost:9090/metrics`，Prometheus 在 `localhost:9091`。

热发布新 Release：

```sh
docker compose run --rm publish --release r-demo-2 --note "my change"
```

## 命令

| 命令 | 说明 |
|---|---|
| `zevroute serve` | 数据面。`--etcd` 为空时使用 `--config` 文件模式 |
| `zrctl validate --config FILE` | 严格校验配置（未知字段、悬空引用、预算不可行都会拒绝） |
| `zrctl plan --config FILE --scene S [...]` | 计划模拟：展示该请求会按什么顺序尝试哪些目标、谁因何被剔除；`--at` 模拟时间（看时段权重），`--factor target=0.1` / `--open target` 模拟恢复中或熔断中的目标 |
| `zrctl publish --etcd URL --config FILE --release ID` | 以 CAS 方式发布不可变 Release 并切换活动指针；Release 引用了不存在的 `secret://` 会被拒绝 |
| `zrctl secrets init/put/list/delete/rotate/activate/reseal` | 托管密钥库，见下文 |

## 开发

```sh
go test -race ./...
go run ./cmd/zrctl validate --config examples/config.yaml
```

端到端测试（`internal/server/e2e*_test.go`）用可编程的模拟上游（`test/mockupstream`，支持三种协议）覆盖每一层兜底：发送前剔除（资格、熔断）、Key 轮换、同层切换、跨层降级、故障域跳过、预算预留、重放保护、候选级兜底条件、场景规则、兼容分桶、流式首字节边界、终局兜底、跨协议兜底、多实例共享配额、variants 与 spillover。共享状态测试使用内嵌的 miniredis，不需要外部 Redis。

## 上游协议与方言

Provider 的 `dialect` 决定网关如何与上游通信。方言 = **协议族**（代码实现）+ **一份声明式差异描述**（数据）。接入一个新厂商通常只需要写几行方言，不需要改代码。

三个协议族：

| 协议族 | 上游接口（默认） | 鉴权（默认） |
|---|---|---|
| `openai` | `{base_url}/chat/completions` | `Authorization: Bearer` |
| `anthropic` | `{base_url}/messages` | `x-api-key` + `anthropic-version` |
| `gemini` | `{base_url}/models/{model}:generateContent`（流式为 `:streamGenerateContent?alt=sse`） | `x-goog-api-key` |

`anthropic` 与 `gemini` 会把请求（system、多模态内容、工具调用与工具结果、`tool_choice`、`max_tokens`、`stop`、JSON 输出）转成上游格式，再把响应和流式事件转回 OpenAI 的 `chat.completion` / `chat.completion.chunk`。同一条兜底链可以跨协议切换。原生参数通过 `zr_native` 传入，只有 Target 的 `native` 白名单允许才会生效：`thinking_budget` 会映射为 Anthropic 的 `thinking` 和 Gemini 的 `thinkingConfig`，`media_resolution` 会映射为 Gemini 的 `mediaResolution`，其余参数原样放到上游请求体顶层。某个协议表达不了的请求内容（例如向 Anthropic 发音频）会跳过该目标，交给链上的下一个候选。

内置方言（[catalog/dialects](catalog/dialects)，`zrctl dialect list` 查看）：`openai`、`anthropic`、`gemini`、`azure-openai`、`openai-noauth`（自托管推理）、`openai-compatible-strict`（识别"HTTP 200 包着错误"与余额耗尽的中转渠道）。

Release 里可以定义自己的方言，或用同名方言覆盖内置方言（`extends` 自己即可在内置版本上追加）：

```yaml
dialects:
  relay-gemini:
    extends: gemini                         # 继承：请求映射按"父在前"执行，错误规则按"子在前"匹配
    endpoint: {path: "/v1beta/models/{model}:generateContent", stream_path: "/v1beta/models/{model}:streamGenerateContent?alt=sse"}
    auth: {type: header, name: X-Relay-Key} # bearer | header | query | basic | none
    headers: {X-Region: "{region}"}
    vars: {region: tokyo}                   # Provider 可用 dialect_vars 覆盖
    model: {template: "relay/{model}", map: {flash: gemini-flash-002}}
    request:                                # 在协议族生成的上游请求体上按顺序执行
      - {op: move, from: "$.zr_native.media_resolution", to: "$.generationConfig.mediaResolution", map: {medium: MEDIA_RESOLUTION_MEDIUM}}
      - {op: default, path: "$.generationConfig.maxOutputTokens", value: 8192}
      - {op: set, path: "$.safetySettings", value: [...], when: "scene == 'moderation'"}
    response:
      usage: {input: "$.usage.in", output: "$.usage.out"}
      request_id_header: X-Relay-Request-Id # 记入 attempt trace，方便找厂商排查
    errors:                                 # CEL 条件；第一条命中生效，未命中再走协议族内置分类
      - {when: "status == 400 && body.contains('quota_spent')", outcome: overloaded, key_cooldown_ms: 600000, retry_after_header: x-relay-retry}
      - {when: "status == 200 && body.contains('\"code\":503')", on_2xx: true, outcome: unavailable}
providers:
  relay: {dialect: relay-gemini, base_url: "https://relay.example.com", dialect_vars: {region: osaka}}
```

- 映射操作：`set`、`default`、`delete`、`map`（枚举转换）、`move` / `rename`、`copy`，都可以带 `when` 条件（可用变量：`model`、`logical_model`、`scene`、`caller`、`stream`、`native`、`vars`）。路径语法是 JSON path 子集：`$.a.b[0]["k"]`。
- 错误规则的条件可用 `status`、`body`（前 64 KiB）、`header`（小写键）、`stream`。默认只看非 2xx 响应，`on_2xx: true` 的规则也会检查成功的非流式响应体。`key_cooldown_ms` 只冷却当次使用的 Key，同渠道其他 Key 继续服务。
- CEL 在沙箱里执行，每次求值都有成本上限；条件求值出错按"未命中"处理。
- 模板里引用未定义的变量、方言继承成环、敏感请求头写进 `headers` 都会在发布校验时被拒绝。
- `zrctl dialect render --config FILE --target T [--scene S] [--native k=v] [--stream]` 会打印该目标实际会发出的请求（URL、请求头、请求体，凭据用占位符代替），方便调试方言。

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

## 托管密钥（secret://）

上游 Key 可以不放环境变量或文件，而是密封后存进 etcd，配置里写 `credentials: [{ref: "secret://relay-key"}]`。之后增删、换 Key 都不需要重新发布 Release，也不需要重启网关。

- **加密方式**：用 HPKE（RFC 9180：X25519 + HKDF-SHA256 + ChaCha20-Poly1305）密封到公钥。etcd 里只有密文和末 4 位，私钥只在网关所在机器上。密文绑定了 secret id 和密钥 id，把一条密文挪到别的 id 下会解不开。不依赖云 KMS。
- **写入方**：`zrctl` 和 Console 只需要公钥就能写入。值从 stdin 或 `--from-env VAR` 读取，不经过命令行参数。
- **网关**：`zevroute serve --etcd ... --secrets-key key.pem` 启动时全量同步，之后 watch 变更。etcd 不可用时继续使用内存里已解开的值。
  - 某个值解不开时（例如重新密封到了本实例还没有的新密钥），网关会继续用最后一次解开的值，同时报 WARN，并在指标 `zevroute_secrets{state="failed"}` 中计数。
  - Key 池里解不开或已删除的 Key 会被跳过，改用池里的其他 Key；整池都不可用时，该目标以 `no_credential` 跳过（L2）。

```bash
export ZEVROUTE_ETCD=http://127.0.0.1:2379
zrctl secrets init --out /secure/zevroute-k1.pem      # 生成私钥（0600）并登记公钥；请立即备份
printf '%s' "$RELAY_KEY" | zrctl secrets put relay-key
zrctl secrets list                                      # ID / 末 4 位 / 密钥 / 创建人，不显示明文
zrctl secrets delete relay-key                          # 当前活动 Release 仍在引用时会拒绝，--force 可跳过
```

**轮换密钥**。按这个顺序操作，每一步都不会中断服务：

1. `zrctl secrets rotate --out k2.pem`：登记一把备用密钥，此时还不启用。
2. 用 `--secrets-key k1.pem,k2.pem` 重启所有网关。
3. `zrctl secrets activate <kid>`：之后新写入的 secret 密封到新密钥。
4. `zrctl secrets reseal --key k1.pem`：把存量 secret 重新密封到新密钥。
5. `zrctl secrets list` 里不再出现 `(reseal)` 标记后，网关去掉 k1。

## 实现状态

| 已完成（M1） | 下一步 |
|---|---|
| OpenAI / Anthropic / Gemini 三种上游协议与跨协议兜底；方言引擎（内置方言目录、映射操作、CEL 错误规则、鉴权方式、模型改名）；Provider / Target / Scene / Stage 模型与严格校验；场景规则；候选级与状态码级兜底条件；同目标重试；资格过滤与原生参数；兼容分桶与车道；Key 池与 Key 级冷却；统一 Budget / Outcome / Breaker；故障域；配额（进程内或 Redis 共享，按渠道或渠道×场景）与实例并发；共享熔断（Redis）；自适应份额恢复与 spillover；时段权重；灰度 / A/B variants；流式首事件确认；etcd + LKG + bootstrap 加载；准入与 draining；Prometheus 指标与 attempt trace；`zrctl validate/plan/publish`；docker compose | **M2**（进行中）：方言引擎与托管密钥库已完成；接下来是运维开关与发布管理、零代码渠道上架、最小 Console。方言里的 SigV4 / 服务账号鉴权、`generic_json` 协议族与 WASM 插件放在后续里程碑 |

## 许可

Apache-2.0，见 [LICENSE](LICENSE) 与 [NOTICE](NOTICE)。
