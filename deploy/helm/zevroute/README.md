# ZevRoute Helm chart

Deploys the ZevRoute gateway, and optionally the Console and the durable shadow worker.

By default the chart runs the release image `ghcr.io/zevzev-ai/zevroute:<appVersion>`, published for every `vX.Y.Z` tag:

```bash
helm install zr deploy/helm/zevroute -f my-values.yaml
```

To run your own build instead:

```bash
docker build -t registry.example.com/zevroute:0.2.0 .        # from the repository root
helm install zr deploy/helm/zevroute -f my-values.yaml \
  --set image.repository=registry.example.com/zevroute --set image.tag=0.2.0
```

## Modes

| | Cluster mode | File mode |
|---|---|---|
| Set | `etcd.endpoints` | `bootstrapConfig` (no etcd) |
| Releases | published with `zrctl publish`, rolled out to every gateway | the `bootstrapConfig` in the values; change it with `helm upgrade` |
| Console, managed secrets, switches | yes | no |

etcd itself is not part of the chart. In cluster mode `bootstrapConfig` is optional; gateways serve it only until etcd has an active release.

## Secrets

The chart never takes a token as a plain value. Every token is a reference to a key of an existing Secret:

```yaml
callers:
  - name: comment-service
    tokenSecret: {name: zevroute-callers, key: comment-service}     # at least 16 characters
gateway:
  env:                                                             # provider keys, used as env://RELAY_KEY_1 in the release
    - name: RELAY_KEY_1
      valueFrom: {secretKeyRef: {name: provider-keys, key: relay-1}}
  redis:
    urlSecret: {name: zevroute-redis, key: url}
  secretsKeySecret: {name: zevroute-secrets-key, key: secrets.pem} # private key of `zrctl secrets init`, for secret:// credentials
console:
  enabled: true
  users:
    - {name: admin, role: admin, tokenSecret: {name: zevroute-console, key: admin}}
```

## Values

| Key | Default | Meaning |
|---|---|---|
| `etcd.endpoints` / `etcd.prefix` / `etcd.tlsSecret` | `[]` / `/zevroute/v1` / `""` | Release store; the TLS secret holds `ca.crt`, `tls.crt`, `tls.key` |
| `bootstrapConfig` | `""` | Release document (string or YAML) |
| `callers` | `[]` | Gateway callers, each with a `tokenSecret` |
| `gateway.replicas` / `gateway.autoscaling.*` | `2` / off | Fixed replicas, or a CPU HPA |
| `gateway.maxInflight` | `512` | Instance concurrency limit |
| `gateway.drainTimeoutSeconds` | `60` | Drain on shutdown; the termination grace period adds 15s |
| `gateway.redis.url` / `urlSecret` | — | Shared state: quotas, shared breakers, context cache registry |
| `gateway.env` / `envFrom` / `extraArgs` | — | Provider credentials and extra flags |
| `gateway.pdb.*` | on, `minAvailable: 1` | PodDisruptionBudget |
| `otel.endpoint` / `sample` / `headers` | off / `1` / `""` | OTLP/HTTP collector; header values may be `env://VAR` |
| `console.*` | off | Console Deployment, Service and optional Ingress; needs etcd |
| `shadowWorker.*` | off | Durable shadow worker; needs `sink` or `sinkSecret` |
| `serviceMonitor.enabled` | off | Prometheus Operator ServiceMonitor on the admin port |
| `networkPolicy.enabled` | off | Admin port only from the Console and the metrics namespaces |

Pods run as non-root (65532) with a read-only root filesystem; the last-known-good release, fetched plugins and the media spool (large preprocessed media waiting to stream upstream) go to an `emptyDir`. Each gateway advertises its pod IP in the instance registry so the Console can reach its admin port.

The admin port (metrics, traces, state, probes) has no authentication. Keep it inside the cluster; `networkPolicy.enabled` restricts it.
