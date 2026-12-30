# 运维

> [ZevRoute](../../README.md) › [文档](../../README.md#文档)

命令行、发布与回滚、运维开关、渠道上架、Console、托管密钥与 OpenTelemetry。

## 命令

| 命令 | 说明 |
|---|---|
| `zevroute serve` | 数据面。`--etcd` 为空时使用 `--config` 文件模式；`--mode plan-only\|mirror` 用于迁移对齐，见[影子流量与迁移](migration.md)；`--otel-endpoint` 导出 OpenTelemetry trace |
| `zevroute shadow-worker` | 执行 durable 影子任务，见[影子流量](migration.md#影子流量) |
| `zevroute console --etcd URL --users FILE [--prometheus URL]` | Console：Dashboard 与渠道 / 开关 / 发布，见[Console](#console) |
| `zrctl validate --config FILE` | 严格校验配置（未知字段、悬空引用、预算不可行都会拒绝） |
| `zrctl plan --config FILE --scene S [...]` | 计划模拟：展示该请求会按什么顺序尝试哪些目标、谁因何被剔除；`--at` 模拟时间（看时段权重），`--factor target=0.1` / `--open target` 模拟恢复中或熔断中的目标 |
| `zrctl publish --config FILE --release ID [--wait 30s]` | 以 CAS 方式发布不可变 Release 并切换活动指针；`--wait` 等全部实例加载完成。以下情况拒绝发布：引用了不存在的 `secret://`；引用了未推送的插件；在线实例不支持该 `schema_version` |
| `zrctl diff --config FILE` / `--to RELEASE` | 与当前活动 Release（或 `--from`）做结构化 diff；`--old FILE` 时离线比较 |
| `zrctl rollback [RELEASE]` | 改活动指针；不带参数时回到上一个 Release |
| `zrctl releases` / `zrctl status` / `zrctl audit` | Release 历史、各实例加载的 Release 与收敛情况、审计日志 |
| `zrctl switch set/list/delete` | 运维开关，见[发布、回滚与运维开关](#发布回滚与运维开关) |
| `zrctl provider add/test/promote/disable/remove/list` | 零代码渠道上架，见[渠道上架](#渠道上架零代码零重启) |
| `zrctl import` / `zrctl replay` | 配置转译与决策回放，见[迁移](migration.md#迁移转译回放与对齐) |
| `zrctl plugin push/inspect/run` | WebAssembly 方言插件，见[方言插件](protocols.md#方言插件webassembly) |
| `zrctl secrets init/put/list/delete/rotate/activate/reseal` | 托管密钥库，见[托管密钥](#托管密钥secret)；`init --if-missing` 可重复执行，用于自动化引导 |
| `zevroute version` / `zrctl version` | 版本号；`zrctl version` 还输出它能处理的 `schema_version` |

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
- **不接流量的状态**：`testing` / `shadow` / `disabled` 的渠道即使被显式列出也不接流量（planner 剔除原因为 `provider_<status>`）。`shadow` 状态的渠道可以作为影子目标，见[影子流量](migration.md#影子流量)。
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

成本是估算：在 target 上配置单价（每百万 token），按 `zevroute_tokens_total` 计算，只用于看板，不是账单。可以另设缓存命中与写入缓存的单价（`cached_input_per_mtok`、`cache_write_per_mtok`，默认按输入价），见[缓存 token](output.md#缓存-token)。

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

## OpenTelemetry

`zevroute serve --otel-endpoint http://otel-collector:4318` 用 OTLP/HTTP 导出 trace：每个请求一个 server span（场景、调用方、Release、结果、兜底层级），每个真正发出的尝试一个子 client span（Stage、Target、Key 别名、Outcome、HTTP 状态码、首字时间、是否对冲），发送前被剔除的候选记为请求 span 上的 `skipped` 事件。调用方带 W3C `traceparent` 时挂到调用方的 trace 下。

- `--otel-sample 0.1` 只采样 10% 的根请求；调用方已采样的 trace 总会跟随。
- `--otel-headers "x-api-key=env://OTEL_KEY"` 给 collector 带请求头，值可以引用环境变量。
- span 在请求结束后由 attempt trace 生成并批量发送，请求路径上只有提取 trace context 的开销。
- 尝试 span 带 token 用量（`gen_ai.usage.*`）、完整性规则命中和脱敏后的上游错误摘要（见[用量、完整性与错误摘要](output.md#用量完整性与错误摘要)）。
