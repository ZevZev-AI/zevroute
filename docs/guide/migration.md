# 影子流量与迁移

> [ZevRoute](../../README.md) › [文档](../../README.md#文档)

用影子流量评估新目标，用转译、回放和 plan-only / mirror 模式从既有网关迁移。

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
