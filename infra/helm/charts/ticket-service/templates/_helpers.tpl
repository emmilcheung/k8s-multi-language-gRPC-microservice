{{/*
Expand the full name: <release>-<chart>, truncated to 63 chars.
*/}}
{{- define "ticket-service.fullname" -}}
{{- printf "%s-%s" .Release.Name .Chart.Name | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Common labels applied to all resources.
*/}}
{{- define "ticket-service.labels" -}}
app.kubernetes.io/name: {{ .Chart.Name }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}

{{/*
Selector labels (subset of labels used in matchLabels / pod template labels).
*/}}
{{- define "ticket-service.selectorLabels" -}}
app.kubernetes.io/name: {{ .Chart.Name }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
Service account name — uses .Values.serviceAccount.name if set, otherwise fullname.
*/}}
{{- define "ticket-service.serviceAccountName" -}}
{{- .Values.serviceAccount.name | default (include "ticket-service.fullname" .) }}
{{- end }}

{{/*
Full image reference: [registry/]repository:tag
Prepends global.serviceImageRegistry when set (non-empty), otherwise uses repository directly.
*/}}
{{- define "ticket-service.image" -}}
{{- $registry := .Values.global.serviceImageRegistry | default "" }}
{{- $repo := .Values.image.repository }}
{{- $tag := .Values.image.tag | default "latest" }}
{{- if $registry }}
{{- printf "%s/%s:%s" $registry $repo $tag }}
{{- else }}
{{- printf "%s:%s" $repo $tag }}
{{- end }}
{{- end }}

{{/*
Default accounts gRPC address: the same-release user-service Service
(<release>-user-service, as user-service.fullname) on its gRPC port.
*/}}
{{- define "ticket-service.accountsGrpcAddr" -}}
{{- printf "%s:50053" (printf "%s-user-service" .Release.Name | trunc 63 | trimSuffix "-") }}
{{- end }}
