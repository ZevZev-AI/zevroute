# 快速体验

> [ZevRoute](../../README.md) › [文档](../../README.md#文档)

需要 Docker。启动 etcd + Redis + ZevRoute + Console + 可编程故障上游 + Prometheus + 演示流量（`zrload`，每秒 5 个请求）：

```sh
cd deploy/compose
docker compose up -d --build
```

发一个请求（`comment-moderation` 场景，配置见 [examples/config.yaml](../../examples/config.yaml)）：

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
