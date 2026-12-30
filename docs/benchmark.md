# 性能基线

这些基准测试衡量网关本身增加的开销：鉴权、规划、准入、方言渲染、执行器和 trace。上游是进程内的模拟上游（`test/mockupstream`），立即返回结果，所以这里的数字不包含真实模型的延迟。

## 运行

```sh
go test ./internal/server/ -run '^$' -bench . -benchtime 2s -count 3
go test ./internal/planner/ -run '^$' -bench Build
```

| 基准 | 内容 |
|---|---|
| `BenchmarkUpstreamDirect` | 不经过网关，直接调用模拟上游。这是对照组，网关的数字要减去它 |
| `BenchmarkGatewayChat` | 经过网关的完整非流式请求（`basic` 场景） |
| `BenchmarkGatewayChatStream` | 同上，但是流式响应 |
| `BenchmarkGatewayChatTargetDown` | 首选目标一直返回 500。前几个请求会同层切换到下一个目标，之后首选目标熔断、被规划器剔除，这是上游故障期间的稳定状态 |
| `BenchmarkBuild/weighted`、`/ab` | 只测规划一个请求：加权选择、自适应份额与 spillover，或者 variants 与规则 |

网关基准用 `b.RunParallel` 并发发送请求，所以 `ns/op` 是总吞吐量的倒数，不是单个请求的延迟。

## 参考数字（v0.1.0）

测试环境：Apple M6，12 核，Go 1.24，`GOMAXPROCS=12`。客户端、网关和模拟上游在同一个进程里，共用这些 CPU。

| 基准 | ns/op | 折合吞吐 | B/op | allocs/op |
|---|---:|---:|---:|---:|
| `UpstreamDirect` | 7,330 | 约 13.6 万次/秒 | 8,740 | 97 |
| `GatewayChat` | 18,750 | 约 5.3 万次/秒 | 29,900 | 355 |
| `GatewayChatStream` | 29,600 | 约 3.4 万次/秒 | 64,500 | 400 |
| `GatewayChatTargetDown` | 19,000 | 约 5.3 万次/秒 | 30,800 | 371 |
| `Build/weighted` | 627 | — | 1,344 | 17 |
| `Build/ab` | 241 | — | 440 | 6 |

这些数字说明：

- 经过网关的请求比直连多一次回环往返。扣掉这次往返之后，每个请求在网关里的 CPU 开销是几微秒，规划只占其中不到 1 微秒。
- 上游故障时，被熔断的目标直接在规划阶段剔除，吞吐和正常情况基本相同。
- 流式响应要逐帧确认首个内容事件、逐帧转发，所以开销比非流式高。

数字会随机器变化，所以只用于同一台机器上的前后对比。改动热路径时，用 `-count 6` 前后各跑一次，再用 `benchstat` 比较。
