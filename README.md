<div align="center">

# ZevRoute

**按业务场景路由、多层兜底的开源 AI 网关**

调用方只声明“我在做什么”，ZevRoute 决定由哪个上游、哪个模型、哪把 Key 来服务；<br>失败时逐层降级，并为每个请求记录完整的尝试轨迹。

[![Release](https://img.shields.io/github/v/release/ZevZev-AI/zevroute?sort=semver)](https://github.com/ZevZev-AI/zevroute/releases)
[![License](https://img.shields.io/github/license/ZevZev-AI/zevroute)](LICENSE)
[![Go](https://img.shields.io/github/go-mod/go-version/ZevZev-AI/zevroute)](go.mod)
[![Image](https://img.shields.io/badge/image-ghcr.io%2Fzevzev--ai%2Fzevroute-blue)](https://github.com/orgs/ZevZev-AI/packages/container/package/zevroute)

[快速体验](#快速体验) · [安装](#安装) · [文档](#文档) · [设计](docs/design.md) · [变更记录](CHANGELOG.md)

</div>

## 为什么用 ZevRoute

同一个模型，往往有官方渠道、云平台和多家转售渠道可选，它们的价格、稳定性和协议各不相同。一般的网关按模型名转发；ZevRoute 按**场景**组织路由：评论审核要在 8 秒内给出结论，长文分析可以等一分钟但要省钱。每个场景声明自己的预算、能力需求和兜底链，网关负责在预算内把请求可靠地交付出去。

- **多层兜底**：发送前剔除、换 Key、同层切换、跨层降级，直到场景预设的终局结果；所有判断共用一套预算和失败分类。
- **跨协议**：调用方统一用 OpenAI 接口（也支持 Anthropic Messages 与 Responses 入口）；上游可以是 OpenAI 兼容、Anthropic、Gemini 或任意 JSON 接口，同一条兜底链可以跨协议切换。
- **方言即数据**：厂商差异写在方言配置里，覆盖鉴权（服务账号、OAuth、SigV4）、参数映射、错误识别和流式格式；特殊需求可用 WebAssembly 插件。
- **输出契约**：JSON Schema 校验和完整性规则，不合规的输出与超时、5xx 一样触发兜底。
- **安全发布**：配置是 etcd 里的不可变 Release，严格校验、diff、灰度、一键回滚；运维开关即时止损，到期自动恢复。
- **看得见**：每个请求的尝试轨迹、Prometheus 指标、OpenTelemetry、成本估算，以及带兜底漏斗和请求瀑布图的 Console。

## 工作方式

```mermaid
flowchart LR
    C[调用方<br/>X-ZR-Scene: comment-moderation] --> A[准入<br/>并发与优先级]
    A --> P[规划<br/>规则 · 灰度 · 份额 · 熔断剔除]
    P --> S1
    subgraph chain [场景的兜底链]
        direction TB
        S1[Stage 1 · 转售渠道] -->|失败或超时| S2[Stage 2 · 官方渠道]
        S2 -->|失败或超时| S3[Stage 3 · 自托管小模型]
        S3 -->|全部失败| E[终局结果<br/>如转人工审核]
    end
    S1 & S2 & S3 --> U[(上游<br/>OpenAI · Anthropic · Gemini · …)]
    R[(etcd<br/>不可变 Release)] -. 热加载 .-> P
```

一个场景的配置大致如下（完整示例见 [examples/config.yaml](examples/config.yaml)）：

```yaml
scenes:
  comment-moderation:
    budget_ms: 8000                     # 整个请求的时延预算，跨所有兜底层
    contract: {json_output: true}       # 输出必须是合法 JSON，否则视为失败、继续兜底
    on_exhausted: {action: static, body: {decision: needs_human_review}}
    chain:
      - name: discount                  # 先走便宜的转售渠道
        candidates: [{target: flash@relay}]
        attempt_timeout_ms: 3000
      - name: official                  # 不行就走官方渠道，并为它预留 2.5 秒
        candidates: [{target: flash@official}]
        guarantee_ms: 2500
      - name: degraded                  # 最后退到自托管小模型
        candidates: [{target: small@self}]
        guarantee_ms: 1500
```

## 快速体验

需要 Docker。下面会启动 etcd、Redis、ZevRoute、Console、可编程的故障上游、Prometheus 和演示流量：

```sh
cd deploy/compose
docker compose up -d --build
```

这个场景要求 JSON 输出，先让模拟上游返回 JSON，再发请求：

```sh
for m in flash-relay flash-official small-self; do
  curl -s -X PUT localhost:8000/_mock/behaviors/$m -d '{"content":"{\"decision\":\"pass\"}"}'
done

curl -s localhost:8080/v1/chat/completions \
  -H 'Authorization: Bearer demo-token-change-me-0001' \
  -H 'X-ZR-Scene: comment-moderation' \
  -d '{"messages":[{"role":"user","content":"is this ok?"}]}' -D -
```

让第一层渠道故障，再发一次，看请求怎样降级到官方渠道：

```sh
curl -s -X PUT localhost:8000/_mock/behaviors/flash-relay -d '{"status":503}'
```

响应头 `X-ZR-Target`、`X-ZR-Stage`、`X-ZR-Fallback` 会告诉你这次由谁服务、是否发生了兜底。Console 在 <http://localhost:9300>，用 `console-admin-change-me-0001` 登录。

更完整的演练（故障注入、Dashboard 止损、热发布）见[快速体验指南](docs/guide/quickstart.md)。

## 安装

| 方式 | |
|---|---|
| 二进制 | [GitHub Releases](https://github.com/ZevZev-AI/zevroute/releases) 提供 linux / darwin（amd64、arm64）归档，含 `zevroute`、`zrctl` 与示例配置 |
| 镜像 | `docker pull ghcr.io/zevzev-ai/zevroute:0.2.0`（linux/amd64、linux/arm64） |
| Kubernetes | `helm install zr deploy/helm/zevroute -f my-values.yaml`，取值说明见 [chart README](deploy/helm/zevroute/README.md) |
| 源码 | `go install github.com/ZevZev-AI/zevroute/cmd/...@v0.2.0` |

Helm chart 包含网关（Deployment、Service、PDB，可选 HPA），以及可选的 Console、durable 影子 worker、ServiceMonitor 和 NetworkPolicy。配了 `etcd.endpoints` 时是集群模式，否则用 `bootstrapConfig` 文件模式。令牌一律从已有 Secret 引用，Pod 以非 root、只读根文件系统运行。

## 文档

| 主题 | 内容 |
|---|---|
| [快速体验](docs/guide/quickstart.md) | 本地完整环境、故障注入、Dashboard 止损演练 |
| [上游协议与方言](docs/guide/protocols.md) | 内置方言、服务账号 / OAuth / SigV4、`generic_json`、WebAssembly 插件、Anthropic 入口、Embedding |
| [路由与兜底](docs/guide/routing.md) | 共享状态、自适应份额、时段与灰度、兜底时机、熔断作用域、模型规则、优先级档位 |
| [输出契约与计量](docs/guide/output.md) | 输出 Schema 校验、完整性规则、缓存 token、用量事件、错误摘要 |
| [请求处理](docs/guide/requests.md) | 提示词变体与请求头、上下文缓存、媒体预处理、文本脱敏与裁剪 |
| [运维](docs/guide/operations.md) | 命令行、发布与回滚、运维开关、渠道上架、Console、托管密钥、OpenTelemetry |
| [影子流量与迁移](docs/guide/migration.md) | 影子对比、配置转译、决策回放、plan-only / mirror 模式 |
| [设计文档](docs/design.md) | 配置模型、预算与六层兜底、失败分类、数据面结构 |
| [版本与发布](docs/releasing.md) · [性能基线](docs/benchmark.md) · [路线图](docs/roadmap.md) | 兼容性约定、发布流程、基准数字、里程碑 |

## 开发

```sh
go test -race ./...
go run ./cmd/zrctl validate --config examples/config.yaml
```

端到端测试（`internal/server/e2e*_test.go`）用可编程的模拟上游（`test/mockupstream`）覆盖每一层兜底，共享状态测试使用内嵌的 miniredis，不需要外部服务。Console 前端在 `web/console`，构建产物随仓库提交，Go 构建不需要 Node。

## 状态

当前版本 **v0.2.0**。`1.0` 之前，次版本之间仍可能有不兼容变更，每一项都会写进 [CHANGELOG](CHANGELOG.md) 的升级说明；同一个配置 `schema_version` 内只增加字段，详见[兼容性约定](docs/releasing.md#兼容性约定)。

## 许可

Apache-2.0，见 [LICENSE](LICENSE) 与 [NOTICE](NOTICE)。
