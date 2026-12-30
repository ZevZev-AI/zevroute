# 输出契约与计量

> [ZevRoute](../../README.md) › [文档](../../README.md#文档)

输出 JSON Schema 校验、完整性规则、token 与缓存计量、用量事件和上游错误摘要。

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
