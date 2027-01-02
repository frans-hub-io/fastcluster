{{- define "fastcluster.image" -}}
{{- $image := index . 1 -}}
{{ $image.repository }}:{{ $image.tag | default (index . 0).Chart.AppVersion }}{{ with $image.digest }}@{{ . }}{{ end }}
{{- end -}}

{{- define "fastcluster.name" -}}
{{- printf "%s-operator" .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "fastcluster.selectorLabels" -}}
app.kubernetes.io/name: fastcluster-operator
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "fastcluster.labels" -}}
{{ include "fastcluster.selectorLabels" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end -}}

{{- define "fastcluster.console.name" -}}
{{- printf "%s-console" .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "fastcluster.console.selectorLabels" -}}
app.kubernetes.io/name: fastcluster-console
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "fastcluster.console.labels" -}}
{{ include "fastcluster.console.selectorLabels" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end -}}

{{- define "fastcluster.console.signsIn" -}}
{{- if has (index . 1) ((index . 0).Values.console.signIn | default (list "oidc")) }}true{{ end -}}
{{- end -}}

{{- define "fastcluster.console.firstAdministratorSecret" -}}
{{- .Values.console.firstAdministrator.existingSecret | default (printf "%s-first-administrator" (include "fastcluster.console.name" .)) -}}
{{- end -}}

{{- define "fastcluster.console.config" -}}
server:
  publicUrl: {{ .Values.console.publicUrl | quote }}
  trustedProxies: {{ toJson .Values.console.trustedProxies }}
database:
  urlFile: /etc/fastcluster-console/database/{{ .Values.console.database.key }}
access:
  file: /etc/fastcluster-console/config/access.yaml
{{- if include "fastcluster.console.signsIn" (list . "local") }}
signIn:
  local:
    firstAdministrator:
      name: {{ .Values.console.firstAdministrator.name | quote }}
      passwordFile: /etc/fastcluster-console/first-administrator/{{ .Values.console.firstAdministrator.key }}
{{- end }}
credentials:
  keyFile: /etc/fastcluster-console/credential-key/key.pem
tokens:
  maxDays: {{ .Values.console.tokens.maxDays }}
audit:
  retentionDays: {{ .Values.console.audit.retentionDays }}
{{- with .Values.console.notifications.webhook }}
{{- if .url }}
notifications:
  webhook:
    url: {{ .url | quote }}
    secretFile: /etc/fastcluster-console/webhook/{{ .key }}
    {{- with .caKey }}
    caFile: /etc/fastcluster-console/webhook/{{ . }}
    {{- end }}
{{- end }}
{{- end }}
{{- if .Values.appGateway.listener }}
applications:
  domain: {{ .Values.appGateway.domain | quote }}
{{- end }}
lifetimeHourMinutes: {{ .Values.testing.lifetimeHourMinutes }}
profiles:
  {{- toYaml .Values.console.profiles | nindent 2 }}
limits:
  {{- toYaml .Values.console.limits | nindent 2 }}
hostCapacity: {{ .Values.console.hostCapacity }}
{{- with .Values.console.support }}
{{- if or .text .url }}
support:
  text: {{ .text | default "" | quote }}
  url: {{ .url | default "" | quote }}
{{- end }}
{{- end }}
{{- end -}}
