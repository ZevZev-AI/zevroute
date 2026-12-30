# 请求处理

> [ZevRoute](../../README.md) › [文档](../../README.md#文档)

请求发给上游之前的改写：提示词变体、请求头、上下文缓存、媒体与文本预处理。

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
