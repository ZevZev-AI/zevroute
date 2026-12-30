# ZevRoute

按业务场景（Scene）路由、多层兜底的 AI 网关。调用方只声明"我在做什么"，ZevRoute 按场景的时延预算、能力需求、成本偏好和兜底链决定由哪个上游、哪个模型、哪把凭据来服务；失败时逐层降级，并为每个请求记录完整的 attempt trace。

- Go 单二进制数据面，etcd 存放不可变 Release，控制面不在请求路径上
- 统一的预算模型、Outcome 分类、熔断器和重放规则
- 调用方统一使用 OpenAI Chat Completions 接口；上游可以是 OpenAI 兼容、Anthropic Messages 或 Gemini generateContent，同一条兜底链可以跨协议切换

完整设计见 [docs/design.md](docs/design.md)，后续里程碑见 [docs/roadmap.md](docs/roadmap.md)，版本与发布流程见 [docs/releasing.md](docs/releasing.md)。

> 状态：**v0.1.0**，首个版本，包含路线图 M1–M21。`1.0` 之前次版本之间仍可能有不兼容变更，见[兼容性约定](docs/releasing.md#兼容性约定)与 [CHANGELOG](CHANGELOG.md)。

## 快速体验

需要 Docker。启动 etcd + Redis + ZevRoute + Console + 可编程故障上游 + Prometheus + 演示流量（`zrload`，每秒 5 个请求）：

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

Console 在 <http://localhost:9300>，用 `console-admin-change-me-0001`（admin）或 `console-ops-change-me-0001`（operator）登录。compose 已初始化托管密钥库，可以直接在“渠道”页新建渠道（Base URL 填 `http://mockupstream:8000/v1`），然后探测、灰度、启用。

在 Dashboard 上演练一次止损（演示流量一直在跑，看板选“15 分钟”）：

```sh
# 中转渠道变慢但仍然成功：熔断器不会动，P95 从几十毫秒涨到 1s 以上
curl -s -X PUT localhost:8000/_mock/behaviors/flash-relay -d '{"delay_ms":1200}'
```

1. 打开“场景 → comment-moderation”：耗时分布移到 1–4s 档，P95 / 预算升高，兜底漏斗里 `discount` 仍在服务。
2. 在兜底链 `discount` 卡片上点 `flash@relay` 旁的“摘除”，填原因后生效（开关带 TTL，到期自动恢复）。
3. 一两分钟后：漏斗里 `discount` 全部转入 `official`，“发送前剔除”出现 `switch_disabled`，P95 回落；请求页的瀑布图里 `flash@relay` 显示为跳过。

换成 `{"content":"not json"}`（输出不合规）或 `{"status":503}` 可以看到熔断器自动接管：漏斗转向下一 Stage，Target 页熔断状态变为“熔断”。

## 安装

每个版本在 [GitHub Releases](https://github.com/ZevZev-AI/zevroute/releases) 提供 linux / darwin（amd64、arm64）的归档，内含 `zevroute`、`zrctl`、`mockupstream`、`zrload` 和示例配置，校验和见 `SHA256SUMS`。镜像：

```sh
docker pull ghcr.io/zevzev-ai/zevroute:0.1.0
docker run --rm ghcr.io/zevzev-ai/zevroute:0.1.0 version
```

从源码安装：`go install github.com/ZevZev-AI/zevroute/cmd/...@v0.1.0`。

## 部署到 Kubernetes

[deploy/helm/zevroute](deploy/helm/zevroute) 是 Helm chart：网关（Deployment + Service + PDB，可选 HPA），可选 Console（含 Ingress）和 durable 影子 worker，可选 ServiceMonitor 与 NetworkPolicy。有 `etcd.endpoints` 时是集群模式（Release 由 `zrctl publish` 发布），否则用 `bootstrapConfig` 文件模式。所有令牌都从已有 Secret 引用，chart 不接收明文令牌。Pod 以非 root、只读根文件系统运行。

```sh
helm install zr deploy/helm/zevroute -f my-values.yaml
```

取值说明见 chart 的 [README](deploy/helm/zevroute/README.md)。

## 命令

| 命令 | 说明 |
|---|---|
| `zevroute serve` | 数据面。`--etcd` 为空时使用 `--config` 文件模式；`--mode plan-only\|mirror` 用于迁移对齐，见下文；`--otel-endpoint` 导出 OpenTelemetry trace |
| `zevroute shadow-worker` | 执行 durable 影子任务，见下文 |
| `zevroute console --etcd URL --users FILE [--prometheus URL]` | Console：Dashboard 与渠道 / 开关 / 发布，见下文 |
| `zrctl validate --config FILE` | 严格校验配置（未知字段、悬空引用、预算不可行都会拒绝） |
| `zrctl plan --config FILE --scene S [...]` | 计划模拟：展示该请求会按什么顺序尝试哪些目标、谁因何被剔除；`--at` 模拟时间（看时段权重），`--factor target=0.1` / `--open target` 模拟恢复中或熔断中的目标 |
| `zrctl publish --config FILE --release ID [--wait 30s]` | 以 CAS 方式发布不可变 Release 并切换活动指针；`--wait` 等全部实例加载完成。以下情况拒绝发布：引用了不存在的 `secret://`；引用了未推送的插件；在线实例不支持该 `schema_version` |
| `zrctl diff --config FILE` / `--to RELEASE` | 与当前活动 Release（或 `--from`）做结构化 diff；`--old FILE` 时离线比较 |
| `zrctl rollback [RELEASE]` | 改活动指针；不带参数时回到上一个 Release |
| `zrctl releases` / `zrctl status` / `zrctl audit` | Release 历史、各实例加载的 Release 与收敛情况、审计日志 |
| `zrctl switch set/list/delete` | 运维开关，见下文 |
| `zrctl provider add/test/promote/disable/remove/list` | 零代码渠道上架，见下文 |
| `zrctl import` / `zrctl replay` | 配置转译与决策回放，见下文 |
| `zrctl plugin push/inspect/run` | WebAssembly 方言插件，见下文 |
| `zrctl secrets init/put/list/delete/rotate/activate/reseal` | 托管密钥库，见下文；`init --if-missing` 可重复执行，用于自动化引导 |
| `zevroute version` / `zrctl version` | 版本号；`zrctl version` 还输出它能处理的 `schema_version` |

## 开发

```sh
go test -race ./...
go run ./cmd/zrctl validate --config examples/config.yaml
```

性能基线与基准测试见 [docs/benchmark.md](docs/benchmark.md)。

端到端测试（`internal/server/e2e*_test.go`）用可编程的模拟上游（`test/mockupstream`，支持三种协议）覆盖每一层兜底：发送前剔除（资格、熔断）、Key 轮换、同层切换、跨层降级、故障域跳过、预算预留、重放保护、候选级兜底条件、场景规则、兼容分桶、流式首字节边界、终局兜底、跨协议兜底、多实例共享配额、variants 与 spillover。共享状态测试使用内嵌的 miniredis，不需要外部 Redis。

## 上游协议与方言

Provider 的 `dialect` 决定网关如何与上游通信。方言 = **协议族**（代码实现）+ **一份声明式差异描述**（数据）。接入一个新厂商通常只需要写几行方言，不需要改代码。

四个协议族：

| 协议族 | 上游接口（默认） | 鉴权（默认） |
|---|---|---|
| `openai` | `{base_url}/chat/completions`（Embedding 为 `/embeddings`） | `Authorization: Bearer` |
| `anthropic` | `{base_url}/messages` | `x-api-key` + `anthropic-version` |
| `gemini` | `{base_url}/models/{model}:generateContent`（流式为 `:streamGenerateContent?alt=sse`，Embedding 为 `:batchEmbedContents`） | `x-goog-api-key` |
| `generic_json` | 方言的 `endpoint.path`（必填） | `Authorization: Bearer` |

`anthropic` 与 `gemini` 会把请求（system、多模态内容、工具调用与工具结果、`tool_choice`、`max_tokens`、`stop`、JSON 输出）转成上游格式，再把响应和流式事件转回 OpenAI 的 `chat.completion` / `chat.completion.chunk`。同一条兜底链可以跨协议切换。原生参数通过 `zr_native` 传入，只有 Target 的 `native` 白名单允许才会生效：`thinking_budget` 会映射为 Anthropic 的 `thinking` 和 Gemini 的 `thinkingConfig`，`media_resolution` 会映射为 Gemini 的 `mediaResolution`，其余参数原样放到上游请求体顶层。某个协议表达不了的请求内容（例如向 Anthropic 发音频）会跳过该目标，交给链上的下一个候选。发给 `gemini` 协议族的最终请求体（含原生参数和方言映射的结果）会去掉只有空文本的 part、因此变空的 content，以及只剩空 part 的 `systemInstruction`，因为上游会拒绝空文本。带其他字段的 part（例如 `thoughtSignature`）保留。

内置方言（[catalog/dialects](catalog/dialects)，`zrctl dialect list` 查看）：

- 通用：`openai`、`anthropic`、`gemini`、`azure-openai`、`vertex-gemini`（云平台上的 Gemini，服务账号鉴权，见下文）、`bedrock-anthropic`（云平台上的 Anthropic 模型，SigV4 签名，见下文）、`openai-noauth`（自托管推理）、`openai-compatible-strict`（识别"HTTP 200 包着错误"与余额耗尽的中转渠道）。
- 厂商：`deepseek`、`dashscope`（阿里云百炼兼容模式）、`moonshot`、`zhipu`（智谱 GLM v4）、`mistral`。它们在 `openai` 基础上补了各家的错误码：余额耗尽或欠费会冷却当前 Key 并换 Key，内容审核拒绝归为 `content_filtered`，限流和过载归为 `overloaded`。

Release 里可以定义自己的方言，或用同名方言覆盖内置方言（`extends` 自己即可在内置版本上追加）：

```yaml
dialects:
  relay-gemini:
    extends: gemini                         # 继承：请求映射按"父在前"执行，错误规则按"子在前"匹配
    endpoint: {path: "/v1beta/models/{model}:generateContent", stream_path: "/v1beta/models/{model}:streamGenerateContent?alt=sse"}
    auth: {type: header, name: X-Relay-Key} # bearer | header | query | basic | none | service_account | client_credentials | sigv4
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

### 服务账号与 OAuth 鉴权

有些上游不收固定 Key，而要求先用服务账号或应用凭据换一个短期 access token。方言的 `auth` 支持两种换取方式，网关负责换取、缓存和提前刷新：

| `auth.type` | 凭据内容 | 换取方式 |
|---|---|---|
| `service_account` | 服务账号的 JSON 密钥文件（`client_email`、`private_key`、`private_key_id`、`token_uri`） | 用私钥签一个 RS256 JWT，按 JWT bearer 授权（RFC 7523）向 `token_url`（默认取密钥文件里的 `token_uri`）换 token |
| `client_credentials` | `{"client_id": "...", "client_secret": "..."}` 或 `id:secret` | OAuth client credentials 授权；`client_auth: body`（默认，id 和 secret 放表单）或 `basic` |

```yaml
dialects:
  entra-openai:
    extends: azure-openai
    auth: {type: client_credentials, token_url: "https://login.example.com/{tenant}/oauth2/v2.0/token", scope: "https://cognitiveservices.example.com/.default"}
providers:
  vertex:
    dialect: vertex-gemini            # 内置：auth: {type: service_account, scope: .../cloud-platform}
    base_url: https://us-central1-aiplatform.googleapis.com
    dialect_vars: {project: my-project, location: us-central1}
    credentials: [{ref: "secret://vertex-sa", alias: sa}]   # 整个 JSON 密钥文件作为一把凭据
  entra:
    dialect: entra-openai
    base_url: https://my-resource.example.com
    dialect_vars: {tenant: my-tenant}
    credentials: [{ref: "secret://entra-app"}]
```

- `token_url`、`audience` 可以引用方言变量；`scope` 是空格分隔的 scope 列表，`audience` 用于需要它的授权服务器（`service_account` 时作为 JWT 的 `aud`，默认等于 token 地址）。
- token 默认放在 `Authorization: Bearer`；设置 `name` / `prefix` 可以换成别的请求头。
- 缓存按"凭据 + token 地址 + scope"区分，同一份凭据同时只有一个换取请求；到期前（剩余寿命的 1/5，介于 10 秒到 5 分钟）刷新。刷新失败而旧 token 尚未过期时继续用旧 token。
- 换取失败的计数方式：授权服务器拒绝（4xx，如 `invalid_client`）记为 `upstream_auth`，和 Key 失效一样冷却这把凭据并换 Key，30 秒内不再重试；授权服务器 429 记为 `overloaded`；不可达或 5xx 记为 `connect_failed`，请求从未发到模型上游，按兜底链继续。trace 里只记录 OAuth 错误码，不记录响应正文，避免回显凭据。
- 这类凭据同样可以密封进托管密钥库：`zrctl provider add` 用 `--keys-from-env VAR` 读整段 JSON（可以多行）；`--keys-stdin` 按行读取，JSON 密钥文件要先压成一行（`jq -c . key.json`）。探测和模型列表使用同一套换取逻辑。`zrctl dialect render` 会注明"发送前由网关换取 token"。
- `vertex-gemini` 覆盖对话（含流式）、Embedding 和显式上下文缓存：
  - Embedding 走 `:predict`（`instances` / `predictions`），`dimensions` 映射为 `outputDimensionality`，`zr_native.task_type` / `title` 按白名单放进每个 instance，用量取 `statistics.token_count` 之和。每次请求的条数受模型限制（部分模型一次只接受一条），超出时上游返回 400，按 `request_invalid` 处理。
  - 显式缓存建在 `/v1/projects/{project}/locations/{location}/cachedContents`，缓存里的模型写完整资源名（`projects/…/publishers/google/models/{model}`），请求引用返回的完整缓存名。
  - 自定义 Gemini 形状的方言也可以用这几个字段：`endpoint.embeddings_format: predict`、`endpoint.cache_path`、`endpoint.cache_model`（可用方言变量）。声明了自定义 `path` 却没有 `cache_path` 的方言仍然不建显式缓存。

### SigV4 签名

`auth: {type: sigv4, service: ..., region: ...}` 用 AWS Signature Version 4 给每个请求签名（`service`、`region` 可以引用方言变量）。凭据是一对访问密钥：`ACCESS_KEY:SECRET` 或 `ACCESS_KEY:SECRET:SESSION_TOKEN`，也可以写成 JSON `{"access_key_id", "secret_access_key", "session_token"}`；有会话令牌时以 `x-amz-security-token` 发送并参与签名。

```yaml
providers:
  bedrock:
    dialect: bedrock-anthropic      # 内置：anthropic 协议族 + sigv4（service: bedrock）+ 二进制事件流
    base_url: https://bedrock-runtime.us-west-2.amazonaws.com
    dialect_vars: {region: us-west-2}
    credentials: [{ref: "secret://bedrock-key", alias: k1}]
targets:
  sonnet@bedrock: {provider: bedrock, model: "anthropic.claude-sonnet-4-v1:0"}
```

- 签名在发送前的最后一步完成（在插件钩子之后），覆盖最终的 URL、`Content-Type`、`x-amz-*` 头和请求体的 SHA-256。请求体含暂存的大媒体时，哈希通过流式读取计算，不会把媒体读进内存。
- 非 S3 服务的路径按 AWS 规则严格编码后再签（模型名里的 `:` 发送为 `%3A`）。
- 凭据格式不对记为 `upstream_auth`，请求不会发出，按兜底链继续。
- 方言的 `stream: {format: aws_eventstream}` 用来读取 AWS 的二进制事件流：逐条校验 CRC，取出每个事件里的协议族事件（例如 Anthropic 的 `content_block_delta`），再按协议族正常转换；流中的 `throttlingException` 等异常记为 `overloaded`，其他异常记为 `unavailable`。
- `bedrock-anthropic` 在 `anthropic` 协议族基础上把模型放进路径（`/model/{model}/invoke`，流式为 `invoke-with-response-stream`），请求体去掉 `model`、`stream`，加上 `anthropic_version: bedrock-2023-05-31`；限流和凭据失效有对应的错误规则。

### generic_json：非 OpenAI 形状的 HTTP 接口

协议族 `generic_json` 用来接入"JSON 进、JSON 出"、但请求和响应都不是三大协议形状的接口（自研推理服务、内部问答 API 等），不需要写插件。上游请求体从空对象开始，由方言的 `request` 操作从中立视图 `$.zr_input` 拼出来；响应按 `response` 里的路径读取。

```yaml
dialects:
  qa-api:
    family: generic_json
    endpoint: {path: "/api/answer/{model}"}
    request:
      - {op: copy, from: "$.zr_input.prompt", to: "$.input.question"}
      - {op: copy, from: "$.zr_input.system", to: "$.input.instructions"}
      - {op: copy, from: "$.zr_input.max_tokens", to: "$.params.max_len"}
    response:
      text: "$.output.segments[*].text"    # 多个值按顺序拼接
      finish_reason: "$.output.stop"
      finish_map: {END: stop, MAX_LEN: length}
      usage: {input: "$.meter.in", output: "$.meter.out"}
```

- `$.zr_input` 提供：`model`、`system`、`prompt`（最后一条 user 消息）、`text`（`role: 内容` 逐行拼接的全文）、`messages`（原始消息数组）、`max_tokens`、`temperature`、`top_p`、`stop`、`json`、`stream`。只有 `generic_json` 方言能读取 `$.zr_input`。
- 网关把响应转成 OpenAI 的 `chat.completion` 返回给调用方。
- `generic_json` 不支持工具调用：带工具的请求会跳过这类目标（`ineligible:tools`）。
- 声明了 `stream.text` 的 `generic_json` 方言可以流式，否则流式请求跳过这类目标（`ineligible:stream`）。流里的每个事件按 `stream` 下的路径读取，网关转成 OpenAI 的 `chat.completion.chunk`：

```yaml
dialects:
  qa-api-stream:
    extends: qa-api
    request:
      - {op: copy, from: "$.zr_input.stream", to: "$.stream"}
    stream:
      format: ndjson                       # sse | ndjson（每行一个 JSON）| aws_eventstream
      text: "$.delta.text"                 # 增量文本，多个值按顺序拼接
      finish_reason: "$.stop"              # 经 response.finish_map 映射
      usage: {input: "$.meter.in", output: "$.meter.out"}   # 取最后一次出现的值
      done_when: "event.done == true"      # CEL 条件，event 是当前事件；事件缺少该字段时视为未结束
```

- 结束判定：声明了 `done_when` 时以它为准；否则出现结束原因即结束；两者都没有时读到 EOF 即结束。声明了结束标记却在标记前读到 EOF，记为断流。
- 首个文本之前出现 `error` 字段的事件按错误处理并兜底（限流类为 `overloaded`，审核类为 `content_filtered`，其余为 `unavailable`）；非 JSON 的行记 `invalid_output`。
- `ndjson` 也可用于三大协议族：每行是一个该协议族的事件（不带 `data:` 前缀）。网关发送 `Accept: application/x-ndjson`，上游的 `Content-Type` 须是 ndjson、jsonl、`application/json` 或 `text/plain`。

## 方言插件（WebAssembly）

有些情况方言的声明式字段表达不了，比如非常规的请求签名、厂商自定义的响应信封、HTTP 200 里包着的错误码。这些可以交给 WebAssembly 插件处理，网关不需要重新构建：

```bash
GOOS=wasip1 GOARCH=wasm go build -buildmode=c-shared -o envelope.wasm ./examples/plugins/envelope
zrctl plugin inspect envelope.wasm                 # 本地加载，列出导出的钩子
echo '{"url":"https://x","headers":{},"body":"{}","credential":"k","time":"2026-01-01T00:00:00Z"}' \
  | zrctl plugin run envelope.wasm sign            # 按网关的方式调用一个钩子
zrctl plugin push envelope.wasm                    # 存进 etcd（按内容哈希分块），打印 sha256
```

```yaml
plugins:
  envelope: {sha256: 6372d0…a534, timeout_ms: 200, memory_mib: 32}   # 或加 url: https://… / file://…
dialects:
  vendor-x: {extends: openai, auth: {type: none}, plugin: envelope}
```

- **钩子**：插件可以导出四个钩子，均为可选：
  - `transform_request`：改写请求的 URL、头和请求体；
  - `sign`：拿到凭据，给请求签名；
  - `transform_response`：改写缓冲响应，流式响应逐个事件调用；
  - `classify_error`：把响应映射为 outcome，HTTP 200 的响应也会经过它。
  - ABI 见 `internal/plugin` 的包文档，示例见 `examples/plugins/envelope`。
- **沙箱**：
  - 运行时是纯 Go 的 wazero，只提供 WASI preview 1。
  - 不挂载文件系统，也没有环境变量；WASI 本身不提供网络。
  - 内存按 `memory_mib` 封顶，每次调用受 `timeout_ms` 限制，超时直接终止实例。
- **失败语义**：
  - 请求侧钩子出错，或超时，表示请求还没有发出：记为 `skipped`，然后兜底到下一个目标。
  - `transform_response` 出错记为 `invalid_output`。
  - `classify_error` 出错时退回方言的错误规则。
- **加载**：
  - Release 生效前，必须加载完它引用的所有插件，并通过哈希校验；有一个失败，这个 Release 就会被拒绝，网关继续使用当前配置。
  - `zrctl publish` 会检查插件是否已经推送。
  - 拉取过的插件按哈希缓存在 `--plugin-cache`（默认是 `--lkg` 所在目录下的 `plugins/`）。etcd 不可用时，网关仍能从 LKG 冷启动。
- **指标**：`zevroute_plugin_calls_total{plugin, hook, result}`、`zevroute_plugin_duration_seconds`。
- **模块选择**：Go 编出的插件约 5 MB，启动也较慢。热路径建议用 TinyGo 或 Rust。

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

## 输出 Schema 校验

调用方用 `response_format: {type: json_schema, json_schema: {schema: ...}}` 给出 JSON Schema 时，场景可以按它校验上游的回答：

```yaml
scenes:
  extract:
    output: {schema: enforce, max_errors: 3}   # off（默认）| observe | enforce
```

- `observe` 只校验和记录，不改变结果，适合上线前评估不匹配率；`enforce` 下回答不符合 schema 或不是 JSON，记为 `schema_mismatch`，计入熔断并兜底到下一个候选，全部不符合时返回 502。
- 校验第一个 choice 的文本，容忍一层 ```json 代码块；以工具调用作答的不校验。使用 JSON Schema 2020-12（`$schema` 可另指草案），不加载外部 `$ref`；编译不了的 schema 记 `unsupported`，不影响结果。
- 流式请求不校验，记 `skipped`（原因 `stream`）。
- trace 的每次尝试带 `schema: {result, errors: [{schema_path, keyword, missing}]}`，只有 schema 里的位置、关键字和缺失的属性名，不含输出内容；指标为 `zevroute_output_schema_total{scene,target,result}`。
- 影子目标按同一模式校验：`enforce` 下不符合即影子侧失败。

部分上游只接受 JSON Schema 的一个子集。方言可以声明发送前的降级，校验仍用调用方的原 schema：

```yaml
dialects:
  my-gemini:
    extends: gemini
    schema_lowering:
      field: responseSchema          # gemini 协议族：responseJsonSchema（默认）或 responseSchema
      ops: [drop_unique_items, nullable_union, strip_null_enum, numeric_enum_to_range]
      drop_keywords: [format]
```

- `nullable_union` 把 `type: [T, "null"]` 和 `anyOf: [S, {type: null}]` 改成 `T` 加 `nullable: true`；`strip_null_enum` 去掉 `enum` 里的 `null`；`numeric_enum_to_range` 把全数字的 `enum` 改成 `minimum` / `maximum`（有损，所以校验必须用原 schema）。
- 只沿子 schema 递归，属性名和 `enum` / `const` 里的值不会被误删。
- 降级后仍含 `additionalProperties` 的 schema 一律放进 `responseJsonSchema`。内置方言不带默认降级。
- `zrctl dialect render` 能看到降级后的请求体。

## 用量、完整性与错误摘要

### 缓存 token

三种协议族的缓存用量统一读进 attempt 的 `tokens`：

| 协议族 | 来源 | 说明 |
|---|---|---|
| OpenAI | `usage.prompt_tokens_details.cached_tokens` | `prompt_tokens` 本身已包含缓存部分 |
| Anthropic | `cache_read_input_tokens`、`cache_creation_input_tokens` | `input_tokens` 不含缓存，网关把三者相加作为输入总数 |
| Gemini | `usageMetadata.cachedContentTokenCount` | `promptTokenCount` 已包含缓存部分 |

- 口径统一为 OpenAI 的：输入 token 包含缓存命中（`cached_in`）和写入缓存（`cache_write`，仅 Anthropic）的部分。返回给调用方的 `usage` 也带 `prompt_tokens_details.cached_tokens`。Anthropic 兼容入口（`/v1/messages`）按 Anthropic 口径返回 `input_tokens`（不含缓存）和 `cache_read_input_tokens`；Responses 入口带 `input_tokens_details.cached_tokens`。
- 指标 `zevroute_tokens_total{direction}` 新增 `cached_input` 和 `cache_write`；流式请求的 usage 也会计入（从最后的 usage 帧读取）。
- 自定义方言可以用 `response.usage.cached_input`（以及 `stream.usage.cached_input`）指定位置。
- 定价可以分开设缓存价格，成本估算按"未缓存部分 × 输入价 + 缓存部分 × 缓存价"计算：

```yaml
targets:
  sonnet: {provider: an, model: claude-x, pricing: {input_per_mtok: 3, output_per_mtok: 15, cached_input_per_mtok: 0.3, cache_write_per_mtok: 3.75}}
```

### 完整性规则

上游返回成功、但 usage 显示它其实没读输入时（比如带了图片却只算了几十个 token），可以用规则把这次回答判为失败并兜底：

```yaml
scenes:
  vision:
    integrity:
      - {name: media_ingestion, when: "features.images > 0 && usage.input < features.images * 200"}
dialects:
  my-relay:
    extends: openai
    integrity:
      - {name: stub_backend, when: "response.headers['x-backend'] == 'stub'", outcome: unavailable}
```

- `when` 是 CEL，可用的变量：
  - `usage`：`input`、`output`、`cached_input`、`cache_write`；
  - `features`：`images`、`audios`、`videos`、`files`、`messages`（个数），以及 `stream`、`json`、`tools`；
  - `target`：`name`、`provider`、`model`；
  - `response`：`status`、`headers`（小写键）。
- `outcome` 可选 `invalid_output`（默认）、`unavailable`、`content_filtered`；`detail` 默认是规则名。命中后按该 outcome 计入熔断并兜底，trace 的 attempt 带 `integrity: <规则名>`。
- 先查方言里的规则（渠道指纹这类厂商相关的写在这里），再查场景的；第一条命中的生效。规则出错按不命中处理。
- 只对 chat 请求生效。流式请求在结束时检查：内容已经发给调用方，所以只记录不兜底，attempt 结果仍是 `ok`。
- 指标 `zevroute_integrity_total{scene, target, rule, delivered}`，`delivered=true` 表示流式只记录、未兜底。

### 用量事件

每次真正发出的上游尝试（无论成功失败）都产生一条不含内容的用量事件：

```json
{"time":"…","request_id":"…","scene":"vision","caller":"svc-a","stage":"s1","target":"o","provider":"po","model":"m-o",
 "key":"k1","upstream_id":"req_abc","outcome":"ok","status":0,"stream":false,"delivered":true,"ms":812,
 "tokens":{"in":1000,"out":64,"cached_in":800},"integrity":""}
```

```bash
zevroute serve ... --usage-log                                    # 每条事件写一行日志（msg=usage）
zevroute serve ... --usage-webhook https://billing.internal/v1/usage --usage-webhook-headers "authorization=env://USAGE_TOKEN"
```

- webhook 收到的是批量 POST `{"events": [...]}`，最多 100 条或每秒一批，每个 sink 有独立队列（`--usage-queue`，默认 10000）。投递失败或队列满只计指标 `zevroute_usage_events_total{sink, result}`（`ok` / `failed` / `dropped`），不重试，也不影响请求。
- 上游请求 id（方言 `request_id_header`）在读响应头时就取到了；读体失败、上游错误的尝试也带着它，方便和厂商账单对账。
- OpenTelemetry 的尝试 span 带 `gen_ai.usage.input_tokens` / `gen_ai.usage.output_tokens`，以及缓存 token、完整性规则和错误摘要属性。

### 上游错误摘要

上游返回错误时，attempt 带一份脱敏后的摘要：`error: {code, type, message}`（HTTP 状态码在 `status` 里）。

- 能识别 OpenAI、Anthropic、Gemini 三种错误格式；其他格式只取开头的文字（去掉 HTML 标签）。只读响应的前 4 KiB。
- `code` / `type` 只保留短的标识符；`message` 截断到 200 字符，并去掉以下内容：
  - 当前使用的 Key；
  - 形如 Key 的字符串，以及 `Bearer` 凭据；
  - URL 的查询参数；
  - 邮箱；
  - 引号里 24 个字符以上的片段（上游经常在这里回显请求内容）。
- 摘要进 trace、日志和 OTel；原始错误体不落盘。拉取上游模型列表的错误信息也按同一规则脱敏。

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

## Embedding 场景

`POST /v1/embeddings` 与 OpenAI 接口一致，同样用 `X-ZR-Scene` 选场景，同样有预算、熔断、兜底和 trace。

```yaml
targets:
  embed-small@official: {provider: official, model: text-embedding-3-small, capabilities: {embedding: true}}
  embed@gemini:         {provider: gemini,   model: gemini-embedding-001,   capabilities: {embedding: true}, native: {task_type: []}}
scenes:
  doc-embedding:
    budget_ms: 5000
    contract: {operation: embeddings}
    chain:
      - {name: primary, pick: ordered, candidates: [{target: embed-small@official}, {target: embed@gemini}]}
```

- OpenAI 兼容上游原样转发；Gemini 上游自动转成 `batchEmbedContents`，响应转回 OpenAI 格式（含 `dimensions` 和 `encoding_format: base64`）。Anthropic 协议族没有 Embedding，会被跳过。
- 返回的向量个数、下标或维度不对，记为 `invalid_output` 并兜底到下一个候选。
- Embedding 场景只能用 Embedding 模型，聊天场景不能用 Embedding 模型，发布时校验。调错端点返回 400 `operation_mismatch`。
- 模型能力库已收录常见 Embedding 模型，`zrctl provider add` 上架时会自动标上 `embedding: true`；一致性探测对它们改测 `embed`。

## Anthropic 兼容入口（`/v1/messages`）

调用方可以直接用 Anthropic SDK 接入：把 base URL 指向网关，Key 换成网关的调用方 Token（`x-api-key` 或 `Authorization: Bearer` 都可以），再加上 `X-ZR-Scene` 头。

```python
client = anthropic.Anthropic(base_url="http://zevroute:8080", api_key="<caller token>",
                             default_headers={"X-ZR-Scene": "chat"})
client.messages.create(model="claude-sonnet", max_tokens=512, messages=[{"role": "user", "content": "hi"}])
```

- 请求先转成网关内部的聊天请求，再按场景路由和兜底，上游可以是任意协议族；响应（含流式事件和错误）再转回 Messages 格式。上游从 Anthropic 切到别的协议时，调用方看不出差别。
- 支持：`system`、文本 / 图片 / PDF 文档块、`tool_use` / `tool_result`、客户端工具与 `tool_choice`（含 `disable_parallel_tool_use`）、`stop_sequences`、`temperature`、`top_p`、`metadata.user_id`、`stream`。`thinking` 转成原生参数 `thinking_budget`，只发给 `native` 白名单允许的目标。
- 不支持：服务端工具（如 web search）、`top_k`（忽略）、`cache_control`（忽略；需要缓存时用场景的 `context_cache`）。历史里的 `thinking` 块不会发给上游。
- 错误体为 `{"type":"error","error":{"type":"...","message":"...","code":"<网关错误码>","retryable":...},"request_id":"..."}`；流式中途出错时以 `event: error` 结束。


延迟敏感的场景可以把某一层设为 `pick: hedged`：首个候选在 `hedge_after_ms` 内还没开始返回内容，就同时把同一请求发给下一个候选，谁先写出谁赢，另一个立即取消。

```yaml
chain:
  - name: fast
    pick: hedged
    hedge_after_ms: 800        # 首个候选 800ms 还没开始返回就对冲
    hedge_max_ratio: 0.05      # 对冲请求最多占本层请求的 5%（默认 10%）
    candidates:
      - {target: flash@relay, weight: 80}
      - {target: flash@official, weight: 20}
```

- 只允许 `replay: full` 且候选都是 `submit_semantics: stateless` 的场景，否则发布校验会拒绝。对冲会让上游多收一次费，`hedge_max_ratio` 用来封顶。
- 首个候选在对冲时间点之前就失败了，按普通顺序兜底，不额外并发。
- trace 里被取消的那一个记为 `cancelled`（reason `hedge_lost`），不计入熔断。对冲发起的尝试标 `hedge: true`，Dashboard 的请求瀑布图会标出“对冲”。
- 指标 `zevroute_hedge_total{scene,stage,result}` 统计是否需要对冲、是否被占比限制、谁赢。

## OpenTelemetry

`zevroute serve --otel-endpoint http://otel-collector:4318` 用 OTLP/HTTP 导出 trace：每个请求一个 server span（场景、调用方、Release、结果、兜底层级），每个真正发出的尝试一个子 client span（Stage、Target、Key 别名、Outcome、HTTP 状态码、首字时间、是否对冲），发送前被剔除的候选记为请求 span 上的 `skipped` 事件。调用方带 W3C `traceparent` 时挂到调用方的 trace 下。

- `--otel-sample 0.1` 只采样 10% 的根请求；调用方已采样的 trace 总会跟随。
- `--otel-headers "x-api-key=env://OTEL_KEY"` 给 collector 带请求头，值可以引用环境变量。
- span 在请求结束后由 attempt trace 生成并批量发送，请求路径上只有提取 trace context 的开销。
- 尝试 span 带 token 用量（`gen_ai.usage.*`）、完整性规则命中和脱敏后的上游错误摘要（见「用量、完整性与错误摘要」）。

## 发布、回滚与运维开关

**发布与回滚**：
- Release 不可变。发布、回滚都只是改活动指针，并在同一个 etcd 事务里做 CAS 校验，同时写一条审计记录。
- 实例每 5s 把自己的状态写到 `/runtime/instances/<id>`，lease 15s。状态包括：当前 Release、来源、最近一次拒绝的 Release 和原因、开关数量与是否过期、密钥状态。
- `zrctl status` 和 `--wait` 用这些数据判断是否收敛；实例退出时会主动注销。

```bash
export ZEVROUTE_ETCD=http://127.0.0.1:2379
zrctl diff --config next.yaml                  # ~ scenes.chat.budget_ms: 3000 -> 5000
zrctl publish --config next.yaml --release r-20261217-02 --note "放宽预算" --wait 30s
zrctl rollback --wait 10s                      # 回到上一个 Release
```

**运维开关**：用于"线上出事，现在立刻要改"，不走发布流程，到期自动恢复。

| 类型 | 作用 | 默认失效模式 |
|---|---|---|
| `disable_target` / `disable_provider` | 从候选中剔除（`switch_disabled`，L2）；可加 `--scene` 只影响一个场景 | fail_closed |
| `disable_model` | 按上游模型名 glob 剔除，可配合 `--provider` | fail_closed |
| `pause_stage` | 跳过某场景的某个 Stage | fail_closed |
| `force_target` | 场景先走指定 target，原链作为兜底；`--exclusive` 时只走它。仍要过资格和禁用检查 | fail_open |
| `scale_weight` | 临时把某 target 的权重乘以系数（0, 10]，对 lane 无效 | fail_open |
| `disable_key` | 停用某渠道的一把 Key（`--provider P --key 别名`），同渠道其余 Key 照常；网关自动禁用 Key 时也用它 | fail_closed |

- **必填项与有效期**：每个开关都必须带 `--reason`。`--ttl` 默认 2h，最长 7d，到期由 etcd lease 删除；`--ttl none` 表示永不过期，会打印警告。
- **设置前校验**：设置时会对照当前活动 Release 检查引用的 target、场景、Stage 是否存在。
- **生效检查点**：开关在选路时检查一次，真正发出上游请求前再检查一次，所以排队或重试期间打开的开关也能拦下还没提交的请求。
- **etcd 失联时的行为**：网关 watch 开关，同时每 10s 全量重读一次。超过 `--switch-stale-after`（默认 60s）连不上 etcd 时，`fail_open` 的开关停止生效，回到 Release 里的静态策略；`fail_closed` 的开关保持生效（宁可不用，也不多用）。此时指标 `zevroute_switches_stale` 为 1。
- **Key 自动禁用**：一把 Key 连续收到 `upstream_auth`（401/403、方言规则判定的余额耗尽）达到阈值、中间没有成功时，网关写一个 `disable_key` 开关把它停用，并进审计日志。开关 id 为 `key-<哈希>`，操作人为 `zevroute/<实例 id>`，不过期；Key 换好后删除开关即恢复（`zrctl switch delete` 或 Console）。
  - 阈值在渠道上配：`key_auto_disable: {failures: 5, window_ms: 600000}` 为默认值，`off: true` 关闭。两次失败之间，扣掉 Key 的冷却时间后，间隔超过 `window_ms` 就重新计数，所以冷却 1 小时的余额耗尽同样能累计到阈值。
  - 渠道最后一把可用的 Key 不会被自动禁用：所有 Key 同时失败时，原因多半不在 Key 本身，这时只冷却。
  - 各实例分别计数，最先达到阈值的实例写开关，其他实例经 watch 生效。需要 etcd；只用 bootstrap 文件运行时不启用。
  - 指标：`zevroute_key_auto_disabled_total{provider,key}` 可直接用于告警；`zevroute_key_auto_disable_spared_total` 记录因为是最后一把 Key 而保留的次数。
- **可观测**：trace 的 `switches` 字段列出影响本次请求的开关；`zrctl plan --switches-from ENDPOINTS` 可以把线上开关代入计划模拟。

```bash
zrctl switch set disable_target --target relay-a --reason "relay 5xx spike" --ttl 30m --ticket INC-42
zrctl switch set force_target --scene post-analysis --target official --reason "drill" --ttl 15m
zrctl switch list
zrctl switch delete <id>
```

## 渠道上架（零代码、零重启）

新渠道从接入到承接流量，不改代码、不重启网关：

```bash
export ZEVROUTE_ETCD=http://127.0.0.1:2379
# 1) 新建：Key 从 stdin 读入（每行一把），密封进托管密钥库；渠道默认 status: testing，不接流量
printf '%s\n' "$KEY1" "$KEY2" | zrctl provider add acme --base-url https://api.acme.example/v1 \
    --models gpt-4o-mini,acme-large --tags discount --weight 50 --keys-stdin
#    非标准厂商可带自定义方言：--dialect-file vendor.yaml（自定义鉴权头、模型前缀、200 包裹错误等）
#    --models 可以留空：先建渠道，再从上游拉模型列表
zrctl provider models acme                       # 经在线网关调用方言的 models_endpoint，标出已有 Target 和能力库匹配
zrctl provider models acme --add acme-large      # 或 --add-new：为列表里所有还没有 Target 的模型各建一个
# 2) 一致性探测：由在线网关执行（只有网关能解开密钥），结果存档
zrctl provider test acme            # auth / chat / stream / json / image / audio / video / native / invalid / latency，--items 可加 tools
# 3) 晋级：探测未通过的能力（json / tools / stream / 图片、音频、视频输入 / 单个原生参数）会自动去掉；auth / chat / invalid 未通过时拒绝晋级
zrctl provider promote acme --to canary
zrctl provider promote acme --to enabled
zrctl provider disable acme         # 下架；remove 在仍被场景显式引用时拒绝，并列出引用位置
```

**每一步都生成新 Release**：
- 以当前活动 Release 为基础，打印 diff，再走与 `publish` 相同的校验 + CAS + 审计流程；加 `--dry-run` 只看 diff、不发布。
- 新 target 的能力从内置模型能力库（`catalog/models`）预填；不认识的模型只声明文本能力。
- **模型列表**：内置方言里 `openai`（及继承它的厂商方言）、`anthropic`、`gemini`、`openai-noauth` 声明了 `models_endpoint`；`azure-openai` 的 Target 是部署名，列表不适用，已用 `models_endpoint: {disabled: true}` 关闭。自定义方言可声明 `models_endpoint: {path, list, strip_prefix}`。
- **给接流量的渠道加 Target**：`enabled` / `canary` 渠道的新 Target 可能在探测前就被标签选择器选中，所以 `provider models --add` 要求 `--force`（Console 里需要管理员确认）；建议先把渠道置回 `testing`。
- **探测项 `image` 和 `native`**：`image` 发一张内联小图，只对声明了 `image` 的 Target 执行；`native` 对 `native` 白名单里的每个参数各发一次请求（取白名单第一个值，未限定取值时用内置样例值，如 `thinking_budget: 1024`、`reasoning_effort: low`），未通过的参数在晋级时从白名单移除。没有样例值的参数只报告"未检查"。
- Console 的渠道页同样提供"模型"（拉取列表、勾选添加）和"探测"操作。

**选择器：新渠道自动入池**。Stage 可以用 `select` 代替（或配合）显式候选，在 Release 编译期展开：

```yaml
providers:
  acme: {dialect: openai, base_url: "...", tags: [discount], weight: 50, priority: 0, status: canary}
scenes:
  chat:
    chain:
      - name: discount
        select: {model: "gpt-4o-mini", tags: [discount]}   # status 默认 [enabled, canary]
        weights: {acme-gpt-4o-mini: 20}                      # 可选：覆盖展开后候选的权重
      - {name: official, candidates: [{target: official}]}
```

- **排序与权重**：先按 provider 的 `priority` 分组，高优先级组先尝试；同组内按 `weight` 分流。
- **canary 份额**：canary 渠道在每个优先级组内的份额被 `defaults.canary_max_percent`（默认 5%）封顶。
- **不接流量的状态**：`testing` / `shadow` / `disabled` 的渠道即使被显式列出也不接流量（planner 剔除原因为 `provider_<status>`）。`shadow` 状态的渠道可以作为影子目标，见下文“影子流量”。
- **与其他规则一致**：资格、熔断、开关、故障域等规则对展开出来的候选同样生效。

## Console

`zevroute console` 是一个独立进程，只连 etcd，不在请求路径上。它与 `zrctl` 共用同一套发布、开关和审计逻辑，所以两边的操作效果一致，也都会进审计日志。

```bash
export ZR_CONSOLE_ADMIN=$(openssl rand -hex 24)
cat > users.yaml <<'YAML'
users:
  - {name: ada, role: admin, token: env://ZR_CONSOLE_ADMIN}   # 也可以写 file:///path；不接受明文
YAML
zevroute console --listen 127.0.0.1:9300 --etcd http://127.0.0.1:2379 --users users.yaml
# 非本机访问请加 --tls-cert / --tls-key，或放在 TLS 反向代理后面
# 加 --prometheus http://prometheus:9090 才有趋势图、漏斗和成本；不加时只显示实例实时状态与 trace
```

小规模部署可以让网关和 Console 跑在同一个进程里：

```bash
zevroute serve --etcd http://127.0.0.1:2379 --callers callers.yaml \
  --with-console --console-listen 127.0.0.1:9300 --console-users users.yaml
# Console 的其他参数同样带 console- 前缀：--console-tls-cert / --console-tls-key / --console-prometheus
```

单进程模式下 Console 与网关共用 etcd 连接，其余行为与独立进程完全一致（同样通过实例注册找到网关 admin 地址，同样只持有公钥）。Console 监听独立端口，不会出现在业务 API 端口上；生产环境仍建议分开部署，避免 Console 与数据面一起暴露在业务网络里。

Console 通过 etcd 里的实例注册找到各网关的 admin 地址（`serve --advertise-admin`），实时汇总熔断、进行中请求、冷却中的 Key 和请求 trace；历史数据来自 Prometheus。

观测页：

| 页面 | 内容 |
|---|---|
| 总览 | 请求数、成功率、兜底率（按层）、P50/P95、估算成本、进行中请求、熔断中的 Target、冷却中的 Key；QPS / 成功率 / 兜底层 / P95 趋势；问题场景与 Target；生效中的开关 |
| 场景 | 场景列表（请求、成功率、兜底率、P95 / 预算）→ 详情：兜底链（叠加实时熔断状态和生效中的开关，可一键“摘除”）、**兜底漏斗**（每个 Stage 在此服务 / 转下一 Stage / 在此结束）、耗时分布与预算线、各 Stage 服务量、Target 结果构成、发送前剔除原因、Target × 实例熔断矩阵、最近失败或兜底的请求 |
| Target | 渠道状态、熔断（取各实例最差）、尝试数、失败率、P50/P95、首字 P95、成本、剔除原因；失败率与结果趋势；各实例熔断详情；冷却中的 Key |
| 请求 | 按请求 ID / 场景 / 结果 / 失败 / 兜底筛选各实例内存里的 trace；单个请求的尝试瀑布图（开始时间、耗时、首字、预算截止线） |
| 影子流量 | 每条影子规则的样本数、成功率与 P95（影子 vs 主）、输出长度比、JSON 合法率、一致性分布；最近的影子请求 |
| 计划模拟 | 输入场景与请求特征（模型、调用方、模态、JSON、流式、路由键、时间），按实时或“全部健康”的熔断状态（可假设某些 Target 熔断）算出每个 Stage 的候选顺序、剔除原因和预算预留，不发上游请求 |
| 审计 | 发布、回滚、开关、渠道状态变更 |

成本是估算：在 target 上配置单价（每百万 token），按 `zevroute_tokens_total` 计算，只用于看板，不是账单。可以另设缓存命中与写入缓存的单价（`cached_input_per_mtok`、`cache_write_per_mtok`，默认按输入价），见「缓存 token」。

```yaml
targets:
  flash@relay: {provider: discount-relay, model: flash-relay, pricing: {input_per_mtok: 0.05, output_per_mtok: 0.2, currency: USD}}   # currency 默认 USD
```

操作页：

| 页面 | 内容 |
|---|---|
| 渠道 | 渠道列表（状态、标签、Key 数、各 target 的能力与最近一次探测结果）。新建渠道：可预览 diff；Key 直接密封进密钥库，之后无法读出。另有探测（由在线网关执行）、灰度 / 启用、下架 |
| 开关 | 当前生效的运维开关和剩余时间。新建或删除开关；开关不走发布流程 |
| 发布 | 各实例加载的 Release 与收敛情况；Release 历史和 diff、回滚；以当前 Release 为底稿编辑 YAML，校验、预览 diff 后发布；审计日志 |

**角色**：

| 角色 | 权限 |
|---|---|
| `viewer` | 只读 |
| `operator` | 新建渠道、探测、下架；开关（不能设 `ttl: none`） |
| `admin` | 另外可以灰度 / 启用、强制越过探测闸门（审计备注里会标明）、编辑发布、回滚、永久开关 |

## 提示词变体与请求头

某些渠道要换一套提示词才能达到同等效果。提示词放在文档顶层，场景按 target 引用：

```yaml
prompts:
  strict-json: "Answer with one JSON object and nothing else."
scenes:
  moderation:
    prompt_variants:
      flash-relay: {prompt: strict-json, mode: prepend_system}   # replace_system（默认）/ prepend_system / append_system
```

- 提示词随 Release 一起校验，也会出现在 diff 里。
- 改写只作用于发给该 target 的那一次尝试；兜底到其他 target 时用的仍是调用方的原始提示词。
- 非密钥请求头（例如服务档位）写在 provider 或 target 的 `headers` 上。密钥类请求头会被拒绝，只能来自凭据。

## 上下文缓存

长系统提示或长文档反复出现的场景，可以让支持缓存的目标复用已缓存的前缀：

```yaml
scenes:
  doc-qa:
    context_cache:
      targets: [gemini-pro, claude-sonnet]
      key: system_and_prefix    # 缓存系统提示 + 请求里 zr_cache_prefix 指定的前 N 条消息；默认 system 只缓存系统提示
      ttl_ms: 3600000           # 显式缓存的有效期
      refresh_before_ms: 300000 # 到期前这么久异步重建
      min_tokens: 1024          # 太短不缓存（按 4 字符 ≈ 1 token 估算）
```

**两种缓存方式**：
- **Gemini**（显式缓存）：首次遇到某个前缀时，由一个实例在后台创建 `cachedContents`，这次请求照常发送完整提示。
  - 注册表放在 StateStore 里，配了 `--redis` 时整个集群共享。
  - 之后的请求只发送剩余消息和缓存引用。
- **Anthropic**（标记缓存）：在系统提示和前缀的最后一块打上 `cache_control`，由上游自行缓存，不需要注册表。

**缓存永远不会导致请求失败**：
- 注册表读写总共只有 250ms 的预算，出错时就发送完整提示。
- 创建失败的前缀会被记住 24 小时，期间不再重试创建。
- 上游表示缓存引用已失效时，删除注册表条目，并用完整提示对同一目标重发一次。这是唯一允许对同一目标重发的情况，而且不算兜底。

**观测**：指标 `zevroute_context_cache_total{target, result}`。

## 媒体预处理

多模态请求里的 `image_url` / `video_url` / `audio_url` 可以在发给上游之前先处理：下载后内联成 base64，或转存到 S3 兼容存储，再换成签名 URL 或对象 URI。

```yaml
object_stores:
  media: {kind: s3, endpoint: "https://s3.us-east-1.amazonaws.com", region: us-east-1, bucket: zr-media,
          access_key: {ref: "secret://media-ak"}, secret_key: {ref: "secret://media-sk"}}
preprocessors:
  rehost:
    kind: media
    store: media
    backends:
      - {name: local, max_concurrency: 16}
      - {name: farm, kind: remote, weight: 0, url: "https://prep.internal/v1/prepare"}
    overflow: [{from: local, when: [admission_full], to: farm}]
    limits: {max_asset_bytes: 50MiB, allowed_hosts: ["*.cdn.example.com"]}
targets:
  vision: {provider: p, model: m, preprocess: {pipeline: rehost, output: signed_https, timeout_ms: 5000}}
```

- 预处理在发出请求之前完成。失败时跳过该目标（`skipped:preprocess_failed`），然后兜底到下一个目标；配置 `on_failure: original_refs` 时，改为把原始引用直接发出。
- 同一请求内，预处理结果按 (pipeline, output) 复用，兜底时不会重复下载。
- 默认拒绝私网和回环地址（按连接时的实际 IP 判断）；重定向最多 3 跳，每跳都重新校验。
- 远端后端的协议见 `docs/design.md` §8.3。HTTP 429 和不可用可以触发溢出，溢出只发生一次。
- 指标：`zevroute_preprocess_total{pipeline, backend, result}` 和 `zevroute_preprocess_duration_seconds`。

### 前置检查与输出模式

```yaml
object_stores:
  media: {..., public_base_url: "https://cdn.example.com/media"}   # public_https 输出用
preprocessors:
  rehost:
    kind: media
    store: media
    limits:
      max_asset_bytes: 20MiB
      probe_size: range                        # 下载前探测大小
      rehost_hosts: [img.example.com]          # 只转存这些 host（精确匹配）
      on_unlisted: original                    # 其余 host：original 原样发送（默认）| reject 预处理失败
      max_timeout_ms: {inline_base64: 8000, signed_https: 15000}   # 按输出模式给 timeout_ms 设上限
    backends: [{name: local}]
targets:
  cdn:   {provider: p, model: m, preprocess: {pipeline: rehost, output: public_https}}
  relay: {provider: q, model: m, preprocess: {pipeline: rehost, output: inline_base64,
          on_failure: original_refs, original_refs_hosts: [img.example.com]}}
```

- `probe_size: range`：每个 http(s) 媒体先发一次 `Range: bytes=0-0` 的 GET，从 `Content-Range`（206 或 416）或 200 的 `Content-Length` 取总长；`data:` URL 按长度估算。单个超过 `max_asset_bytes` 或合计超过 `max_batch_bytes` 时，请求直接以 413 `media_too_large` 结束（`RequestInvalid` 类，不计入熔断，不再尝试其他候选，因为换目标媒体也一样大）。拿不到长度时照常下载，下载中超限同样记 `media_too_large`。探测与下载遵守相同的私网与 host 限制。不开 `probe_size` 时行为不变，超限仍是 `preprocess_failed` 并兜底。
- `public_https`：转存后返回 `public_base_url` + 对象键的不签名地址，用于公开读的桶或 CDN。
- `rehost_hosts`：只转存这些 host 上的媒体；其他 http(s) 引用原样发出，或在 `on_unlisted: reject` 时预处理失败。`data:` URL 始终处理。
- `original_refs_hosts`：`on_failure: original_refs` 回退原始引用时，要求每个 http(s) 引用都是 https 且 host 在列表内，否则跳过该目标（`skipped:original_refs_refused`）。
- `max_timeout_ms`：目标的 `timeout_ms` 与对应输出模式的上限取小。
- 显式 MIME：调用方可以在 `image_url` / `video_url` / `audio_url` 对象里带 `mime_type`（如 `image/webp`），它优先于响应头与内容探测，用于内联 data URL、Gemini 的 `mimeType` 和 Anthropic 的 `media_type`；发往 OpenAI 协议族上游前会去掉这个字段。格式不是 `type/subtype` 时返回 400。

### 大媒体流式上传

local 后端下载的媒体超过 `limits.stream_over_bytes`（默认 1MiB）时，会边下载边写入磁盘上的媒体暂存区，不在内存里保留完整内容：

- `inline_base64`：请求体里只放一个固定长度的占位符；发往上游时，网关边读文件边做 base64 编码写进请求体，并预先算好 `Content-Length`，不使用分块传输。OpenAI、Anthropic、Gemini 三种协议族和映射操作都按普通 base64 字符串处理这个占位符。
- `signed_https` / `object_uri`：从暂存文件直接流式上传到对象存储，SHA-256 在下载时就已算好，签名不需要再读一遍。
- 上传到一半连接断开时记为 `broken`（请求可能已提交），按重放规则处理，不会当作"未发出"直接兜底。
- 暂存文件在请求结束后删除（包括对冲和兜底的所有尝试结束之后）；网关重启时清理上次遗留的文件。

```bash
zevroute serve ... --media-spool-dir /var/cache/zevroute/spool --media-spool-max 4GiB
# 默认目录：--lkg 所在目录下的 spool/，没有 --lkg 时用系统临时目录；默认目录不可写时自动退回内存模式
# --media-spool-dir off：不使用暂存区，所有媒体都在内存里处理
```

- 暂存区总量超过 `--media-spool-max` 时，新请求的预处理失败（`preprocess_failed`），按兜底链继续。
- 以下情况仍在内存中处理：调用方直接内联的 `data:` URL（本来就在请求体里）、远端后端返回的结果、小于阈值的媒体。
- 前缀里含暂存媒体的请求不创建显式上下文缓存（Gemini `cachedContents`）：暂存媒体只属于当前请求，无法跨请求复用；`cache_control` 标记式缓存不受影响。
- 目标的方言如果配置了 `transform_request` 或 `sign` 插件，发送前会在内存里展开完整请求体，因为插件需要看到（并签名）整个请求体。
- 实测：一张 48MiB 图片以 `inline_base64` 发往上游，网关进程峰值内存约 36MB，关掉暂存区时约 480MB。

## 文本预处理：脱敏与裁剪

`kind: text` 的预处理器在发给上游之前改写消息文本。一个 Target 可以用 `pipelines` 串起多个预处理器（至多一个 `media`），按顺序执行：

```yaml
preprocessors:
  pii:
    kind: text
    redact:
      builtins: [secret_key, email, cn_id, card, phone, ipv4]
      patterns: [{name: order, regex: "ORD-[0-9]{6}"}]
      replacement: "[{name}]"        # 默认值；{name} 换成命中的规则名
      roles: [user, tool]            # 默认所有角色（system、developer、user、assistant、tool）
  fit-8k:
    kind: text
    trim: {max_chars: 24000, keep_last: 2}
targets:
  external: {provider: p, model: m, preprocess: {pipelines: [pii, fit-8k]}}
  vision:   {provider: p, model: v, preprocess: {pipelines: [pii, rehost], output: signed_https}}
```

- **脱敏**：内置规则依次为 `secret_key`（常见 API Key 格式）、`email`、`cn_id`（18 位身份证号）、`phone`（中国大陆手机号与 `+` 开头的国际号码）、`card`（银行卡号，过 Luhn 校验才算命中）、`ipv4`，与 `builtins` 里的书写顺序无关；之后再执行自定义 `patterns`。自定义正则不能匹配空字符串。只改写文本内容（含多模态消息里的 `text` 片段），图片引用和工具调用参数保持原样。
- **裁剪**：消息文本总字数超过 `max_chars` 时，从最早的对话轮开始丢弃，system 消息和最后 `keep_last` 条消息始终保留；工具调用和它的结果一起丢弃，保留下来的历史从一条 user 消息开始。只保留这些仍然超长时，预处理失败。
- 失败语义与媒体预处理相同：跳过该目标（`skipped:preprocess_failed`），兜底到下一个。
- 影子请求同样会经过影子目标的文本预处理；预处理失败时这次影子调用记为 `preprocess_failed`，不会发出。
- 只有发往该 Target 的请求被改写，调用方原始请求、trace 和其他目标都不受影响。

## 影子流量

把一部分请求复制给另一个 target 做对比，调用方无感知：

```yaml
scenes:
  chat:
    shadow_generation: 1          # 对比口径变化时递增，队列里旧代次的任务直接丢弃
    shadow:
      - {name: eval-new, target: new-flash, percent: 5}                           # inline，主请求结束后执行
      - {name: eval-long, target: big-model, percent: 1, mode: concurrent}        # 与主请求同时开始
      - {name: batch-eval, target: new-flash, percent: 20, delivery: durable}     # 进外部队列，由 worker 执行
```

**执行方式**：
- 影子请求只发一次，不兜底，始终非流式；不进主请求的指标，也不进目标的熔断样本。
- 运维开关、渠道并发上限和窗口配额对影子请求同样生效。
- `status: shadow` 的渠道可以作为影子目标，但不接真实流量。

**对比内容**：两侧是否成功（`zevroute_shadow_agreement_total{kind}`）、输出长度比、JSON 合法性、延迟。每次影子调用在 `/admin/traces?shadow=1` 留一条 trace。

**输出对比（`compare`）**：两侧都成功时，还可以比较输出内容本身：

```yaml
shadow:
  - name: eval-new
    target: new-flash
    percent: 5
    compare:
      fields: ["$.label", "$.score", "$.items[*].id"]   # 业务字段一致率
      similarity: {target: embed-small}                 # 语义相似度，用一个 embedding Target
```

- `fields`：把两侧输出按 JSON 解析（容忍 ```json 代码块），逐个路径比较取值。结果为 `match`、`mismatch`、`missing`（任一侧没有该路径）、`not_json`（任一侧不是 JSON），计入 `zevroute_shadow_field_total{field,result}`。最多 16 个路径。
- `similarity`：用指定的 embedding Target 一次请求嵌入两侧输出（各截断到 `max_chars`，默认 8000 字符），记录余弦相似度到 `zevroute_shadow_similarity` 直方图。该调用单次、不兜底，超时 `timeout_ms` 默认 10s；失败计为 `zevroute_shadow_total{result="similarity_failed"}`。
- 结果也写进影子 trace 的 `shadow.fields` / `shadow.similarity`；Console 影子页显示每个字段的一致率和相似度 P50 / P10。
- 配了 `compare` 的规则会把主请求的输出随任务一起传给影子调用；durable 模式下输出也会写进 Redis Stream（与请求体一样计入 `max_message_bytes`）。trace 和日志里不记录输出内容。

**inline 模式**：进程内有界队列（`--shadow-queue`，默认 1000；`--shadow-workers`，默认 8），队列满了直接丢弃并计数。

**durable 模式**：网关用 `--shadow-sink redis://...` 写入 Redis Stream，独立的 `zevroute shadow-worker` 消费执行：

```sh
zevroute shadow-worker --etcd http://127.0.0.1:2379 --secrets-key key.pem --shadow-sink redis://redis:6379/0 --shadow-workers 16
```

worker 与网关加载同一份 Release、密钥和开关，并注册到实例列表（`role: shadow-worker`）。

## 迁移：转译、回放与对齐

从既有网关迁移时，不要求旧配置字段兼容，而是转译成等价的 Release，再逐步验证。

1. **转译**：`zrctl import --from <format> --input legacy.json --out release.yaml --report report.md`
   - 报告里每个源字段标为 `mapped` / `defaulted` / `unsupported`；原来写死在代码里的行为也会写成显式配置，并标注出来。
   - 有任何 `unsupported` 时，命令以非零退出。
2. **决策回放**：`zrctl replay --config release.yaml --log requests.jsonl [--min-rate 1.0]`
   - 用旧系统的请求日志驱动新 planner，比较首选渠道。日志格式是 `pkg/importer.Record` 的 JSON Lines；转译器实现了 `LogConverter` 的，可以用 `--from` 直接读原始日志。
   - 不一致的请求会打印出来，或用 `--report` 写成 JSON Lines。
3. **镜像运行**：旧网关把一部分流量镜像过来。
   - `zevroute serve --mode plan-only`：只计算并记录选路计划，响应体就是计划，不调用上游。
   - `--mode mirror`：真实调用上游，但只返回结果摘要（命中的目标、兜底层级、attempt 序列），不返回内容。

**扩展点**：
- 具体格式的转译器（`pkg/importer`）和私有请求格式的接入编解码器（`pkg/ingress`）是代码插件，开源仓只提供接口。
- 编解码器挂在 `POST /v1/ingress/<name>`，与 `/v1/chat/completions` 走同一套鉴权和路由，响应始终是非流式的。
- 私有构建注册自己的实现，再链接 `app/gateway` 或 `app/zrctl` 即可：

```go
package main

import (
	"github.com/ZevZev-AI/zevroute/app/gateway"
	_ "example.com/internal/zevroute-plugins" // init() 中调用 ingress.Register / importer.Register
)

func main() { gateway.Main() }
```

## 托管密钥（secret://）

上游 Key 可以不放环境变量或文件，而是密封后存进 etcd，配置里写 `credentials: [{ref: "secret://relay-key"}]`。之后增删、换 Key 都不需要重新发布 Release，也不需要重启网关。

- **加密方式**：用 HPKE（RFC 9180：X25519 + HKDF-SHA256 + ChaCha20-Poly1305）密封到公钥。etcd 里只有密文和末 4 位，私钥只在网关所在机器上。密文绑定了 secret id 和密钥 id，把一条密文挪到别的 id 下会解不开。不依赖云 KMS。
- **写入方**：`zrctl` 和 Console 只需要公钥就能写入。值从 stdin 或 `--from-env VAR` 读取，不经过命令行参数。
- **网关**：`zevroute serve --etcd ... --secrets-key key.pem` 启动时全量同步，之后 watch 变更。etcd 不可用时继续使用内存里已解开的值。
  - 某个值解不开时（例如重新密封到了本实例还没有的新密钥），网关会继续用最后一次解开的值，同时报 WARN，并在指标 `zevroute_secrets{state="failed"}` 中计数。
  - Key 池里解不开或已删除的 Key 会被跳过，改用池里的其他 Key；整池都不可用时，该目标以 `no_credential` 跳过（L2）。

**Key 与地址一起轮换**。有的渠道每把 Key 对应不同的接入地址（不同区域、不同账号）。provider 写了 `key_base_url_hosts` 时，secret 的值可以是 `{"key": "...", "base_url": "https://..."}`：

```yaml
providers:
  relay:
    dialect: openai
    base_url: https://api.relay.example/v1
    key_base_url_hosts: [eu.relay.example, us.relay.example]
    credentials: [{ref: "secret://relay-eu"}, {ref: "secret://relay-us"}]
```

- 每次请求都重新解析，换 Key 时连地址一起换，不需要发布 Release。
- `base_url` 的主机必须是 provider 自己 `base_url` 的主机，或列在 `key_base_url_hosts` 里；不能带用户信息、查询参数，也不能从 https 降到 http。不满足的 Key 按不可用处理，改用池里其他 Key。
- 没写 `key_base_url_hosts` 时，JSON 形式的值按原样当作凭据（服务账号 JSON 等不受影响）。
- 只有 `{"key"}`、没有 `base_url` 时，用 provider 的地址。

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

| 已完成 | 下一步 |
|---|---|
| OpenAI / Anthropic / Gemini 三种上游协议与跨协议兜底；方言引擎（内置方言目录、映射操作、CEL 错误规则、鉴权方式、模型改名）；Provider / Target / Scene / Stage 模型与严格校验；场景规则；候选级与状态码级兜底条件；同目标重试；资格过滤与原生参数；兼容分桶与车道；Key 池与 Key 级冷却；统一 Budget / Outcome / Breaker；故障域；配额（进程内或 Redis 共享，按渠道或渠道×场景）与实例并发；共享熔断（Redis）；自适应份额恢复与 spillover；时段权重；灰度 / A/B variants；流式首事件确认；etcd + LKG + bootstrap 加载；准入与 draining；Prometheus 指标与 attempt trace；`zrctl validate/plan/publish`；docker compose（以上为 M1）。**M2**：托管密钥库（HPKE）；运维开关；发布管理（diff / 回滚 / 收敛 / 审计）；零代码渠道上架（选择器、模型能力库、一致性探测、`zrctl provider`）；最小 Console（渠道 / 开关 / 发布，三级角色）。**M3**：提示词变体与 `set_headers`；WASM 方言插件；`media` 预处理（本地 + 远端 + 溢出、S3 兼容 ObjectStore）；上下文缓存；影子流量（inline + durable）；`IngressCodec` / `ConfigImporter` 扩展点；`zrctl import` 对齐报告与决策回放；plan-only / mirror 模式。**M4**：Dashboard（总览、场景与兜底漏斗、Target、请求瀑布图、影子对比、计划模拟、审计；Console 前端迁到 React/Vite）；Stage 去向指标；Target 定价与成本估算；`zrload` 演示流量。**M5**：对冲请求（`pick: hedged`）；Embedding 场景（`/v1/embeddings`，OpenAI 与 Gemini 上游）；OpenTelemetry trace 导出；Helm chart；厂商内置方言（deepseek / dashscope / moonshot / zhipu / mistral）；`generic_json` 协议族；文本预处理（脱敏、裁剪、`pipelines` 串联）。**M6**：Anthropic 兼容入口（`/v1/messages`）与 Responses 入口（`/v1/responses`）；上架时拉取上游模型列表（`zrctl provider models`、Console）；`image` / `native` 探测项。**M7**：`serve --with-console` 单进程模式；方言里的服务账号与 OAuth client credentials 鉴权（token 缓存与提前刷新）；内置 `vertex-gemini` 方言。**M8**：大媒体流式上传（磁盘暂存区、请求体流式 base64、对象存储流式上传）。**M9**：SigV4 签名鉴权（含会话令牌、暂存媒体的流式哈希）；AWS 二进制事件流；内置 `bedrock-anthropic` 方言。**M10**：`audio` / `video` 探测项（内置 WAV 与 MP4 样本）。**M11**：方言流 `ndjson` 格式；`generic_json` 流式（流字段位置与 `done_when` 声明）。**M12**：Key 自动禁用（`disable_key` 开关）。**M13**：全局模型规则 `model_rules` / `unknown_model`。**M14**：影子输出对比（业务字段一致率、语义相似度）。**M15**：`vertex-gemini` 的 Embedding（`:predict`）与显式上下文缓存。**M16**：输出 JSON Schema 校验（`output.schema`、`schema_mismatch`）与方言 schema 降级（`schema_lowering`）。**M17**：按失败耗时分流（`fallback.max_elapsed_ms`、`enter_on` 耗时条件）、`max_peer_hops`、熔断作用域（`scope: provider | target_scene`）与 `count_on`。**M18**：多跳溢出链（`spillover_max_depth`）。**M19**：媒体前置检查（`probe_size`、`media_too_large`）、`public_https` 输出、`rehost_hosts` / `original_refs_hosts`、按输出模式的超时上限、显式 `mime_type`。**M20**：缓存 token（三种协议族、指标、定价）、完整性规则（`integrity`）、用量事件（日志 / webhook / OTel 属性）、上游错误摘要脱敏。**M21**：响应 `model` 字段模式（`response.model`、`X-ZR-Upstream-Model`）、Gemini 空 part 清理、优先级档位（`X-ZR-Priority`、`max_priority`、方言 `priority`、`priority_values`、流量类型回显）、Key 与地址一起轮换（`key_base_url_hosts`） | 见 [docs/roadmap.md](docs/roadmap.md) |

## 许可

Apache-2.0，见 [LICENSE](LICENSE) 与 [NOTICE](NOTICE)。
