{{- define "loop-runtime-mcp.labels" -}}
app.kubernetes.io/name: loop-runtime-mcp
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/part-of: loop-runtime
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end -}}

{{- define "loop-runtime-mcp.selector" -}}
app.kubernetes.io/name: loop-runtime-mcp
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "loop-runtime-mcp.image" -}}
{{- $tag := required "image.tag is not set: pin the loop-runtime-api build to run" .Values.image.tag -}}
{{- if .Values.image.registry -}}
{{- printf "%s/%s:%s" (trimSuffix "/" .Values.image.registry) .Values.image.repository $tag -}}
{{- else -}}
{{- printf "%s:%s" .Values.image.repository $tag -}}
{{- end -}}
{{- end -}}

{{- define "loop-runtime-mcp.publicUrl" -}}
{{- required "publicUrl is not set: the server's public origin, such as https://mcp.getloopscale.com" .Values.publicUrl | trimSuffix "/" -}}
{{- end -}}
