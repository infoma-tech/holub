{{- define "holub.name" -}}
{{- if contains "holub" .Release.Name }}{{ .Release.Name | trunc 50 | trimSuffix "-" }}{{ else }}{{ printf "%s-holub" .Release.Name | trunc 50 | trimSuffix "-" }}{{ end }}
{{- end }}

{{- define "holub.selector" -}}
app.kubernetes.io/name: holub
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{- define "holub.labels" -}}
{{ include "holub.selector" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ .Chart.Name }}-{{ .Chart.Version | replace "+" "_" }}
{{- end }}

{{- define "holub.host" -}}
{{ .Values.ingress.host | default .Values.hostname }}
{{- end }}

{{- define "holub.tlsSecret" -}}
{{- if .Values.tls.secretName }}{{ .Values.tls.secretName }}{{ else if .Values.tls.issuerRef }}{{ include "holub.name" . }}-mail-tls{{ end }}
{{- end }}
