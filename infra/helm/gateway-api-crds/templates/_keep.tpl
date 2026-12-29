{{- /*
crds.keep: a document of files/ with helm.sh/resource-policy keep added to its metadata
annotations when it is a CustomResourceDefinition, otherwise unchanged. Helm deletes a CRD an
upgrade no longer renders, or that an uninstall removes, and every object of its kind with it,
unless the live CRD says keep. The text is edited in place: a fromYaml and toYaml round trip
would turn the large integers of the schemas into floats.
*/}}
{{- define "crds.keep" -}}
{{- if not (regexMatch "(?m)^kind: CustomResourceDefinition[ \t]*$" .) -}}
{{- . -}}
{{- else if regexMatch "(?m)^  annotations:[ \t]*$" . -}}
{{- regexReplaceAll "(?m)^  annotations:[ \t]*$" . "  annotations:\n    helm.sh/resource-policy: keep" -}}
{{- else -}}
{{- regexReplaceAll "(?m)^metadata:[ \t]*$" . "metadata:\n  annotations:\n    helm.sh/resource-policy: keep" -}}
{{- end -}}
{{- end -}}
