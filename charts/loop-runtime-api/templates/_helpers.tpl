{{/*
Explicit container variables of the API, in the order they take effect. An
explicit variable outranks every envFrom source, so each one here decides its
value regardless of the ConfigMap or an envFrom Secret.

  1. Kubeconfig paths. Either one Secret holding all three clusters
     (kubeconfig.clusterSecret, mounted at /etc/loop-runtime/kubeconfigs) or per-cluster
     ConfigMaps (kubeconfig.build/cell0.existingConfigMap) — never both: the two
     would each claim BUILD_KUBECONFIG, and which path wins would be an accident
     of the list order.
  2. secrets.keyRefs — single keys of Secrets the chart does not create.
*/}}
{{- define "loop-runtime-api.env" -}}
{{- $kc := .Values.kubeconfig -}}
{{- if and $kc.clusterSecret.name (or $kc.build.existingConfigMap $kc.cell0.existingConfigMap) }}
{{- fail "loop-runtime-api: kubeconfig.clusterSecret and kubeconfig.build/cell0.existingConfigMap are exclusive — set one source for the cluster kubeconfigs" }}
{{- end }}
{{- if $kc.clusterSecret.name }}
- name: CORE_KUBECONFIG
  value: /etc/loop-runtime/kubeconfigs/core.kubeconfig
- name: BUILD_KUBECONFIG
  value: /etc/loop-runtime/kubeconfigs/build.kubeconfig
- name: CELL_0_KUBECONFIG
  value: /etc/loop-runtime/kubeconfigs/cell-0.kubeconfig
{{- end }}
{{- if $kc.build.existingConfigMap }}
- name: BUILD_KUBECONFIG
  value: /etc/loop-runtime/build-kubeconfig
{{- end }}
{{- if $kc.cell0.existingConfigMap }}
- name: CELL_0_KUBECONFIG
  value: /etc/loop-runtime/cell-0-kubeconfig
{{- end }}
{{- include "loop-runtime-common.secretKeyRefs" . }}
{{- with .Values.rateLimitStore }}
{{- if .host }}
- name: LOOP_RUNTIME_RATE_LIMIT_STORE_ADDR
  value: {{ printf "%s:%v" .host .port | quote }}
- name: LOOP_RUNTIME_RATE_LIMIT_STORE_TLS
  value: {{ .tls | toString | quote }}
{{- if .passwordSecret.name }}
- name: LOOP_RUNTIME_RATE_LIMIT_STORE_PASSWORD
  valueFrom:
    secretKeyRef:
      name: {{ .passwordSecret.name }}
      key: {{ .passwordSecret.key }}
{{- end }}
{{- if .caConfigMap.name }}
- name: LOOP_RUNTIME_RATE_LIMIT_STORE_CA_FILE
  value: /etc/loop-runtime/rate-limit-store-ca/{{ .caConfigMap.key }}
{{- end }}
{{- end }}
{{- end }}
{{- with .Values.cellGateway }}
{{- if .enabled }}
{{- $dir := "/etc/loop-runtime/cell-gateway" }}
- name: LOOP_RUNTIME_CELL_GATEWAY_ADDR
  value: {{ printf ":%v" .port | quote }}
- name: LOOP_RUNTIME_CELL_GATEWAY_CERT_FILE
  value: {{ $dir }}/tls.crt
- name: LOOP_RUNTIME_CELL_GATEWAY_KEY_FILE
  value: {{ $dir }}/tls.key
- name: LOOP_RUNTIME_CELL_GATEWAY_CLIENT_CA_FILE
  value: {{ $dir }}/ca.crt
- name: LOOP_RUNTIME_CELL_GATEWAY_TRUST_DOMAIN
  value: {{ required "cellGateway.trustDomain is required when cellGateway.enabled" .trustDomain | quote }}
{{- with .lease }}
- name: LOOP_RUNTIME_CELL_GATEWAY_LEASE
  value: {{ . | quote }}
{{- end }}
{{- with .maxBatch }}
- name: LOOP_RUNTIME_CELL_GATEWAY_MAX_BATCH
  value: {{ . | quote }}
{{- end }}
{{- with .maxConnectionAge }}
- name: LOOP_RUNTIME_CELL_GATEWAY_MAX_CONNECTION_AGE
  value: {{ . | quote }}
{{- end }}
- name: LOOP_RUNTIME_RUN_OUTPUTS_BUCKET
  value: {{ required "cellGateway.runOutputs.bucket is required when cellGateway.enabled" .runOutputs.bucket | quote }}
{{- with .runOutputs.maxBytes }}
- name: LOOP_RUNTIME_RUN_OUTPUT_MAX_BYTES
  value: {{ . | quote }}
{{- end }}
{{- end }}
{{- end }}
{{- with .Values.serviceAuthNonceStore }}
{{- if .host }}
- name: LOOP_RUNTIME_SERVICE_AUTH_NONCE_REDIS_ADDR
  value: {{ printf "%s:%v" .host .port | quote }}
{{- if .passwordSecret.name }}
- name: LOOP_RUNTIME_SERVICE_AUTH_NONCE_REDIS_PASSWORD
  valueFrom:
    secretKeyRef:
      name: {{ .passwordSecret.name }}
      key: {{ .passwordSecret.key }}
{{- end }}
{{- if .caConfigMap.name }}
- name: LOOP_RUNTIME_SERVICE_AUTH_NONCE_REDIS_CA_FILE
  value: /etc/loop-runtime/service-auth-nonce-store-ca/{{ .caConfigMap.key }}
{{- end }}
{{- end }}
{{- end }}
{{- end -}}
