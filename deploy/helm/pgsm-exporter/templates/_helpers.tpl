{{- define "pgsm-exporter.name" -}}
{{- .Chart.Name | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "pgsm-exporter.fullname" -}}
{{- if contains .Chart.Name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name .Chart.Name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}

{{- define "pgsm-exporter.selectorLabels" -}}
app.kubernetes.io/name: {{ include "pgsm-exporter.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "pgsm-exporter.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version }}
{{ include "pgsm-exporter.selectorLabels" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end -}}

{{- define "pgsm-exporter.secretName" -}}
{{- default (include "pgsm-exporter.fullname" .) .Values.database.existingSecret -}}
{{- end -}}

{{- define "pgsm-exporter.scheme" -}}
{{- if .Values.webConfigSecret }}HTTPS{{ else }}HTTP{{ end -}}
{{- end -}}
