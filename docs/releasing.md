# 版本、兼容性与发布流程

## 版本号

- 版本号遵循语义化版本，tag 形如 `v0.1.0`，预发布版本形如 `v0.2.0-rc.1`。
- 网关、`zrctl`、`mockupstream`、`zrload` 用同一个版本号，都来自 `internal/version`。
  - `zevroute version` 输出版本号。
  - `zrctl version` 另外输出它能处理的 `schema_version`。
  - 实例注册信息（`zrctl status`、Console 的 Release 页）里也带版本号。
- 镜像 tag 和 Helm chart 的 `appVersion` 不带 `v`，例如 `0.1.0`。
- 每个版本的变更写在 [CHANGELOG.md](../CHANGELOG.md)。

## 兼容性约定

`1.0` 之前，次版本号（`0.x`）可以有不兼容变更，修订号（`0.x.y`）不会有。所有不兼容变更都写在 CHANGELOG 对应版本的「升级说明」里。

### 配置文档

- 配置按 `schema_version` 区分。同一个 `schema_version` 内，新版本只会增加字段，不会删除字段或改变已有字段的含义。需要删除或改义时，`schema_version` 加一。
- 运行时严格校验配置：遇到不认识的字段，就拒绝整个 Release，不会忽略这个字段继续运行。所以新字段有这样的后果：
  - 旧版本网关会拒绝用了新字段的 Release，继续使用上一个 Release，并在 `zrctl status` 和 Console 中报告这次拒绝。
  - 升级顺序是**先升级全部网关实例，再发布用到新字段的配置**。
  - `zrctl publish --wait` 会等到全部实例加载完成，有实例拒绝时报错。
- `zrctl publish` 发布前会检查在线实例是否支持文档的 `schema_version`，不支持时拒绝发布。

### 接口

- 调用方入口（`/v1/chat/completions`、`/v1/embeddings`、`/v1/messages`、`/v1/responses`）遵循各自上游协议的形状。
- 以下内容在 `0.x.y` 修订版本之间只增不减：`X-ZR-*` 请求头和响应头、错误码（`error.type` / `error.code`），以及 trace 字段。
- Prometheus 指标名、admin API 和 Console API 可能在次版本之间调整，调整都写进 CHANGELOG。
- etcd 中的数据放在 `--prefix`（默认 `/zevroute/v1`）下。数据布局如果有不兼容变化，会换新的前缀，并在升级说明中给出迁移步骤。

## 发布一个版本

1. 在 `main` 上准备发布提交：
   - CHANGELOG 新增 `## [X.Y.Z]` 小节，写明变更和升级说明；
   - `deploy/helm/zevroute/Chart.yaml` 的 `appVersion` 改为 `X.Y.Z`；
   - 如果 chart 本身有变化，同时提升 chart 的 `version`；
   - README「状态」一节和「安装」表格里的版本号同步更新。
2. 合并后，在本地运行一次 `./scripts/dist.sh vX.Y.Z`，确认可以构建。如果 `appVersion` 与版本号不一致，脚本会直接失败。
3. 给合并提交打 tag 并推送：`git tag -a vX.Y.Z -m vX.Y.Z && git push origin vX.Y.Z`。
4. [release 工作流](../.github/workflows/release.yml)会依次执行：
   1. 运行全部检查；
   2. 用 `scripts/dist.sh` 构建 linux / darwin 的 amd64 / arm64 归档，生成 `SHA256SUMS` 和 chart 包；
   3. 以 CHANGELOG 中对应的小节作为说明，创建 GitHub Release，版本号带 `-` 时标为预发布；
   4. 构建并推送多架构镜像 `ghcr.io/zevzev-ai/zevroute:X.Y.Z`。
5. 首次发布后，在 GitHub 的 Packages 设置中把镜像设为公开，否则匿名用户无法拉取。

### 工作流无法运行时

产物也可以在本地生成。镜像构建需要 buildx 和对 ghcr.io 的写权限，chart 包需要本地装有 helm。

```sh
./scripts/dist.sh vX.Y.Z
gh release create vX.Y.Z dist/* --title vX.Y.Z --notes-file <(awk -v h="## [X.Y.Z]" '$0 == h {on=1; next} /^## / && on {exit} on' CHANGELOG.md) --verify-tag
docker buildx build --push --platform linux/amd64,linux/arm64 --build-arg VERSION=vX.Y.Z -t ghcr.io/zevzev-ai/zevroute:X.Y.Z .
```
