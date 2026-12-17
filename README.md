# ZevRoute

按业务场景（Scene）路由、多层兜底的 AI 网关。调用方只声明"我在做什么"，ZevRoute 按场景的时延预算、能力需求、成本偏好和兜底链决定由哪个上游、哪个模型、哪把凭据来服务；失败时逐层降级，并为每个请求记录完整的 attempt trace。

- Go 单二进制数据面，etcd 存放不可变 Release，控制面不在请求路径上
- 统一的预算模型、Outcome 分类、熔断器和重放规则
- OpenAI Chat Completions 兼容接口

完整设计见 [docs/design.md](docs/design.md)。

> 状态：**M1a（数据面核心）**，尚未发布正式版本，配置格式可能变化。

## 快速体验

需要 Docker。启动 etcd + ZevRoute + 可编程故障上游 + Prometheus：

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
| `zrctl plan --config FILE --scene S [...]` | 计划模拟：展示该请求会按什么顺序尝试哪些目标、谁因何被剔除 |
| `zrctl publish --etcd URL --config FILE --release ID` | 以 CAS 方式发布不可变 Release 并切换活动指针 |

## 开发

```sh
go test -race ./...
go run ./cmd/zrctl validate --config examples/config.yaml
```

端到端测试（`internal/server/e2e_test.go`）用可编程的模拟上游（`test/mockupstream`）覆盖每一层兜底：发送前剔除（资格、熔断）、Key 轮换、同层切换、跨层降级、故障域跳过、预算预留、重放保护、候选级兜底条件、场景规则、兼容分桶、流式首字节边界、终局兜底。

## 实现状态

| 已完成（M1a） | 下一步 |
|---|---|
| Provider / Target / Scene / Stage 模型与严格校验；场景规则；候选级与状态码级兜底条件；同目标重试；资格过滤与原生参数；兼容分桶与车道；Key 池与 Key 级冷却；统一 Budget / Outcome / Breaker；故障域；进程内配额与并发；流式首事件确认；etcd + LKG + bootstrap 加载；准入与 draining；Prometheus 指标与 attempt trace；`zrctl validate/plan/publish`；docker compose | **M1b**：共享状态（Redis：配额、共享熔断）、schedules、variants、自适应份额 ramp。**M2**：方言引擎与零代码渠道上架、托管密钥库、运维开关、最小 Console |

## 许可

Apache-2.0，见 [LICENSE](LICENSE) 与 [NOTICE](NOTICE)。
