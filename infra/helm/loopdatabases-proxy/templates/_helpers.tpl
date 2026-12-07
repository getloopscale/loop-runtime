{{- define "ldp.labels" -}}
app.kubernetes.io/name: loopdatabases-proxy
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/part-of: loop-runtime-data-plane
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{- define "ldp.selectorLabels" -}}
app.kubernetes.io/name: loopdatabases-proxy
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}
