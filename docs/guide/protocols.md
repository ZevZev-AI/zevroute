# 上游协议与方言

> [ZevRoute](../../README.md) › [文档](../../README.md#文档)

调用方用 OpenAI 形状的接口，ZevRoute 按方言把请求翻译给不同协议的上游；同一条兜底链可以跨协议切换。

## 协议族与方言

Provider 的 `dialect` 决定网关如何与上游通信。方言 = **协议族**（代码实现）+ **一份声明式差异描述**（数据）。接入一个新厂商通常只需要写几行方言，不需要改代码。

四个协议族：

| 协议族 | 上游接口（默认） | 鉴权（默认） |
|---|---|---|
| `openai` | `{base_url}/chat/completions`（Embedding 为 `/embeddings`） | `Authorization: Bearer` |
| `anthropic` | `{base_url}/messages` | `x-api-key` + `anthropic-version` |
| `gemini` | `{base_url}/models/{model}:generateContent`（流式为 `:streamGenerateContent?alt=sse`，Embedding 为 `:batchEmbedContents`） | `x-goog-api-key` |
| `generic_json` | 方言的 `endpoint.path`（必填） | `Authorization: Bearer` |

`anthropic` 与 `gemini` 会把请求（system、多模态内容、工具调用与工具结果、`tool_choice`、`max_tokens`、`stop`、JSON 输出）转成上游格式，再把响应和流式事件转回 OpenAI 的 `chat.completion` / `chat.completion.chunk`。同一条兜底链可以跨协议切换。原生参数通过 `zr_native` 传入，只有 Target 的 `native` 白名单允许才会生效：`thinking_budget` 会映射为 Anthropic 的 `thinking` 和 Gemini 的 `thinkingConfig`，`media_resolution` 会映射为 Gemini 的 `mediaResolution`，其余参数原样放到上游请求体顶层。某个协议表达不了的请求内容（例如向 Anthropic 发音频）会跳过该目标，交给链上的下一个候选。发给 `gemini` 协议族的最终请求体（含原生参数和方言映射的结果）会去掉只有空文本的 part、因此变空的 content，以及只剩空 part 的 `systemInstruction`，因为上游会拒绝空文本。带其他字段的 part（例如 `thoughtSignature`）保留。

内置方言（[catalog/dialects](../../catalog/dialects)，`zrctl dialect list` 查看）：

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
