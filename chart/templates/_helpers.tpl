{{- define "kubernetes-environments.name" -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "kubernetes-environments.labels" -}}
app.kubernetes.io/name: kubernetes-environments
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version }}
{{- end -}}

{{- define "kubernetes-environments.selectorLabels" -}}
app.kubernetes.io/name: kubernetes-environments
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{/* A map as key=value pairs separated by commas, keys in order. */}}
{{- define "kubernetes-environments.pairs" -}}
{{- $out := list -}}
{{- range $key, $value := . -}}
{{- $out = append $out (printf "%s=%s" $key $value) -}}
{{- end -}}
{{- join "," $out -}}
{{- end -}}

{{/* The default is the repository's name, made into a name a Project can have. */}}
{{- define "kubernetes-environments.projectName" -}}
{{- .Values.project.name | default (regexReplaceAll "[^a-z0-9-]+" (lower .Values.project.repository.name) "-" | trunc 63 | trimAll "-") -}}
{{- end -}}

{{- define "kubernetes-environments.tokenSecretName" -}}
{{- .Values.project.existingTokenSecret.name | default (printf "%s-repository-token" (include "kubernetes-environments.projectName" .)) -}}
{{- end -}}
