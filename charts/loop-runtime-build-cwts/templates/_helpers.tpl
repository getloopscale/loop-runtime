{{/*
Fragments shared by the cache and clone ClusterWorkflowTemplates. The shell ones are
emitted inside a `sh -c` block, so each one is plain shell; the caller indents it.
*/}}

{{/*
loop-runtime-build-cwts.objectStoreCheck — fail the step at once, naming the cause,
when the pod has no way to sign: build-object would otherwise reach the store and
come back with an AccessDenied that hides why.
*/}}
{{- define "loop-runtime-build-cwts.objectStoreCheck" -}}
{{- if eq (.Values.objectStorage.credentials | default "irsa") "irsa" }}
# build-object exchanges the pod's IRSA token for credentials at STS.
: "${AWS_WEB_IDENTITY_TOKEN_FILE:?no IRSA token: the workflow ServiceAccount has no eks.amazonaws.com/role-arn}"
: "${AWS_ROLE_ARN:?no IRSA role: the workflow ServiceAccount has no eks.amazonaws.com/role-arn}"
{{- else }}
# build-object signs with the key pair of the Secret objectStorage.existingSecret.
: "${AWS_ACCESS_KEY_ID:?no access key: the Secret {{ .Values.objectStorage.existingSecret }} has no AWS_ACCESS_KEY_ID}"
: "${AWS_SECRET_ACCESS_KEY:?no secret key: the Secret {{ .Values.objectStorage.existingSecret }} has no AWS_SECRET_ACCESS_KEY}"
{{- end }}
{{- end }}

{{/*
loop-runtime-build-cwts.objectStoreEnv — the env entries of a step that reaches the
object store. An IRSA step takes its region, role and endpoint from what EKS injects;
a step with a key pair gets the endpoint and region of the external store here.
*/}}
{{- define "loop-runtime-build-cwts.objectStoreEnv" -}}
- name: HOME
  value: /tmp
{{- if eq (.Values.objectStorage.credentials | default "irsa") "secret" }}
- name: AWS_ENDPOINT_URL_S3
  value: {{ .Values.objectStorage.endpoint | quote }}
- name: AWS_REGION
  value: {{ .Values.objectStorage.region | default "us-east-1" | quote }}
{{- end }}
{{- with .Values.objectStorage.caConfigMap.name }}
- name: SSL_CERT_FILE
  value: /etc/object-store-ca/{{ $.Values.objectStorage.caConfigMap.key }}
{{- end }}
{{- end }}

{{/*
loop-runtime-build-cwts.objectStoreCAMount and objectStoreCAVolume — the CA bundle a store
with a certificate authority of its own presents (a local emulator), from
objectStorage.caConfigMap. The bundle replaces the system roots (SSL_CERT_FILE), so it
must carry them too. Nothing is mounted when no ConfigMap is named.
*/}}
{{- define "loop-runtime-build-cwts.objectStoreCAMount" -}}
{{- if .Values.objectStorage.caConfigMap.name }}
- name: object-store-ca
  mountPath: /etc/object-store-ca
  readOnly: true
{{- end }}
{{- end }}

{{- define "loop-runtime-build-cwts.objectStoreCAVolume" -}}
{{- with .Values.objectStorage.caConfigMap.name }}
volumes:
  - name: object-store-ca
    configMap:
      name: {{ . }}
{{- end }}
{{- end }}

{{/*
loop-runtime-build-cwts.secretEnv — the envFrom of a step, when the object store keys come
from a Secret. An IRSA step reads none.
*/}}
{{- define "loop-runtime-build-cwts.secretEnv" -}}
{{- if eq (.Values.objectStorage.credentials | default "irsa") "secret" }}
envFrom:
  - secretRef:
      name: {{ .Values.objectStorage.existingSecret }}
{{- end }}
{{- end }}

{{/*
loop-runtime-build-cwts.cacheKey — compute CACHE_KEY and CACHE_PATH.

cache-restore and cache-save MUST derive the same key, or every restore misses and
the cache silently does nothing. They used to carry two copies of this block (the
save copy said "mirrors cache-restore logic"); this is the one both include.

The key is tenant/project/cache-key, suffixed with the explicit cache-key-suffix
parameter or, when that is empty, with the first 12 hex digits of the sha256 of the
first lockfile found in /workspace — so the cache invalidates when dependencies
change.
*/}}
{{- define "loop-runtime-build-cwts.cacheKey" -}}
SUFFIX="{{ "{{inputs.parameters.cache-key-suffix}}" }}"
if [ -z "$SUFFIX" ]; then
  LOCKFILE=""
  for f in /workspace/package-lock.json /workspace/yarn.lock /workspace/pnpm-lock.yaml \
           /workspace/go.sum /workspace/requirements.txt /workspace/poetry.lock; do
    if [ -f "$f" ]; then
      LOCKFILE="$f"
      break
    fi
  done
  if [ -n "$LOCKFILE" ]; then
    SUFFIX=$(sha256sum "$LOCKFILE" | cut -c1-12)
    echo "Computed cache suffix from ${LOCKFILE##*/}: ${SUFFIX}"
  fi
fi

if [ -n "$SUFFIX" ]; then
  CACHE_KEY="{{ "{{inputs.parameters.tenant-id}}" }}/{{ "{{inputs.parameters.project-id}}" }}/{{ "{{inputs.parameters.cache-key}}" }}-${SUFFIX}"
else
  CACHE_KEY="{{ "{{inputs.parameters.tenant-id}}" }}/{{ "{{inputs.parameters.project-id}}" }}/{{ "{{inputs.parameters.cache-key}}" }}"
fi
CACHE_BUCKET="{{ .Values.cacheBucket | default .Values.sourceBucket }}"
CACHE_OBJECT="{{ "{{inputs.parameters.tenant-id}}" }}/cache/deps/${CACHE_KEY}.tar.gz"
{{- end }}

{{/*
loop-runtime-build-cwts.cloneRunnerImage — the image of the clone step. The release
checks this same image (runner-check-hook.yaml) before it applies the clone template.
*/}}
{{- define "loop-runtime-build-cwts.cloneRunnerImage" -}}
{{ .Values.images.cloneRunner | default "registry.digitalocean.com/loop-runtime-system/loop-runtime-clone-runner:v0.1.0" }}
{{- end }}
