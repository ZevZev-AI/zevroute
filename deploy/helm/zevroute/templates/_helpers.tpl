{{- define "zevroute.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "zevroute.fullname" -}}
{{- if .Values.fullnameOverride -}}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- $name := default .Chart.Name .Values.nameOverride -}}
{{- if contains $name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{- define "zevroute.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" }}
app.kubernetes.io/name: {{ include "zevroute.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end -}}

{{/* selector labels; call with (dict "ctx" $ "component" "gateway") */}}
{{- define "zevroute.selector" -}}
app.kubernetes.io/name: {{ include "zevroute.name" .ctx }}
app.kubernetes.io/instance: {{ .ctx.Release.Name }}
app.kubernetes.io/component: {{ .component }}
{{- end -}}

{{- define "zevroute.image" -}}
{{ .Values.image.repository }}:{{ .Values.image.tag | default .Chart.AppVersion }}
{{- end -}}

{{- define "zevroute.serviceAccountName" -}}
{{- if .Values.serviceAccount.create -}}
{{- default (include "zevroute.fullname" .) .Values.serviceAccount.name -}}
{{- else -}}
{{- default "default" .Values.serviceAccount.name -}}
{{- end -}}
{{- end -}}

{{- define "zevroute.clusterMode" -}}
{{- if gt (len .Values.etcd.endpoints) 0 }}true{{ end -}}
{{- end -}}

{{/* Fails early on combinations the binaries would reject at start. */}}
{{- define "zevroute.validate" -}}
{{- if and (not (include "zevroute.clusterMode" .)) (not .Values.bootstrapConfig) -}}
{{- fail "set etcd.endpoints (cluster mode) or bootstrapConfig (file mode)" -}}
{{- end -}}
{{- if eq (len .Values.callers) 0 -}}
{{- fail "callers must list at least one caller with a tokenSecret" -}}
{{- end -}}
{{- if and .Values.console.enabled (not (include "zevroute.clusterMode" .)) -}}
{{- fail "console.enabled needs etcd.endpoints" -}}
{{- end -}}
{{- if and .Values.console.enabled (eq (len .Values.console.users) 0) -}}
{{- fail "console.users must list at least one user" -}}
{{- end -}}
{{- if and .Values.gateway.secretsKeySecret.name (not (include "zevroute.clusterMode" .)) -}}
{{- fail "gateway.secretsKeySecret needs etcd.endpoints" -}}
{{- end -}}
{{- if and .Values.shadowWorker.enabled (not (or .Values.shadowWorker.sink .Values.shadowWorker.sinkSecret.name)) -}}
{{- fail "shadowWorker.enabled needs shadowWorker.sink or sinkSecret" -}}
{{- end -}}
{{- end -}}

{{/* etcd flags shared by every component */}}
{{- define "zevroute.etcdArgs" -}}
{{- if include "zevroute.clusterMode" . }}
- {{ printf "--etcd=%v" (join "," .Values.etcd.endpoints) | quote }}
- {{ printf "--etcd-prefix=%v" (.Values.etcd.prefix) | quote }}
{{- if .Values.etcd.tlsSecret }}
- --etcd-cacert=/etc/zevroute-etcd/ca.crt
- --etcd-cert=/etc/zevroute-etcd/tls.crt
- --etcd-key=/etc/zevroute-etcd/tls.key
{{- end }}
{{- end }}
{{- end -}}

{{- define "zevroute.etcdVolume" -}}
{{- if .Values.etcd.tlsSecret }}
- name: etcd-tls
  secret: {secretName: {{ .Values.etcd.tlsSecret }}}
{{- end }}
{{- end -}}

{{- define "zevroute.etcdMount" -}}
{{- if .Values.etcd.tlsSecret }}
- {name: etcd-tls, mountPath: /etc/zevroute-etcd, readOnly: true}
{{- end }}
{{- end -}}

{{/* Gateway and shadow-worker share loading: releases, secrets, state. */}}
{{- define "zevroute.dataPlaneEnv" -}}
- name: POD_IP
  valueFrom: {fieldRef: {fieldPath: status.podIP}}
{{- range $i, $c := .Values.callers }}
- name: ZR_CALLER_{{ $i }}
  valueFrom: {secretKeyRef: {name: {{ required "callers[].tokenSecret.name" $c.tokenSecret.name }}, key: {{ required "callers[].tokenSecret.key" $c.tokenSecret.key }}}}
{{- end }}
{{- with .Values.gateway.redis.urlSecret }}
{{- if .name }}
- name: ZR_REDIS_URL
  valueFrom: {secretKeyRef: {name: {{ .name }}, key: {{ .key }}}}
{{- end }}
{{- end }}
{{- with .Values.gateway.env }}
{{ toYaml . }}
{{- end }}
{{- end -}}

{{- define "zevroute.redisArg" -}}
{{- if .Values.gateway.redis.urlSecret.name }}
- --redis=env://ZR_REDIS_URL
- {{ printf "--redis-prefix=%v" (.Values.gateway.redis.prefix) | quote }}
{{- else if .Values.gateway.redis.url }}
- {{ printf "--redis=%v" (.Values.gateway.redis.url) | quote }}
- {{ printf "--redis-prefix=%v" (.Values.gateway.redis.prefix) | quote }}
{{- end }}
{{- end -}}
