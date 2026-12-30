#!/bin/sh
# dist.sh VERSION builds the release archives into dist/:
#   zevroute_VERSION_OS_ARCH.tar.gz  (zevroute, zrctl, mockupstream, zrload,
#                                     LICENSE, NOTICE, README.md, examples/)
#   zevroute-chart-CHARTVERSION.tgz  (when helm is installed)
#   SHA256SUMS
# The release workflow runs it; it also works on a workstation.
set -eu
version=${1:?usage: scripts/dist.sh VERSION (for example v0.1.0)}
case $version in v[0-9]*.[0-9]*.[0-9]*) ;; *) echo "dist.sh: version must look like vX.Y.Z" >&2; exit 2 ;; esac
cd "$(dirname "$0")/.."
chart=$(sed -n 's/^appVersion: *"\{0,1\}\([^"]*\)"\{0,1\}$/\1/p' deploy/helm/zevroute/Chart.yaml)
if [ "$chart" != "${version#v}" ]; then
  echo "dist.sh: deploy/helm/zevroute/Chart.yaml appVersion is $chart, want ${version#v}" >&2; exit 1
fi
rm -rf dist && mkdir -p dist
ldflags="-s -w -X github.com/ZevZev-AI/zevroute/internal/version.Version=$version"
for target in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64; do
  os=${target%/*} arch=${target#*/}
  name=zevroute_${version#v}_${os}_${arch}
  stage=dist/$name
  mkdir -p "$stage"
  for cmd in zevroute zrctl mockupstream zrload; do
    CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath -ldflags "$ldflags" -o "$stage/$cmd" "./cmd/$cmd"
  done
  cp LICENSE NOTICE README.md "$stage/"
  cp -R examples "$stage/examples"
  tar -C dist -czf "dist/$name.tar.gz" "$name"
  rm -rf "$stage"
done
if command -v helm >/dev/null 2>&1; then
  helm package deploy/helm/zevroute --destination dist >/dev/null
fi
cd dist
if command -v sha256sum >/dev/null 2>&1; then sha256sum -- * > SHA256SUMS; else shasum -a 256 -- * > SHA256SUMS; fi
cat SHA256SUMS
