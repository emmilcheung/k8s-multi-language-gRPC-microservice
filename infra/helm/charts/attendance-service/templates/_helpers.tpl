{{/*
Expand the full name: <release>-<chart>, truncated to 63 chars.
*/}}
{{- define "attendance-service.fullname" -}}
{{- printf "%s-%s" .Release.Name .Chart.Name | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Common labels applied to all resources.
*/}}
{{- define "attendance-service.labels" -}}
app.kubernetes.io/name: {{ .Chart.Name }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}

{{/*
Selector labels (subset of labels used in matchLabels / pod template labels).
*/}}
{{- define "attendance-service.selectorLabels" -}}
app.kubernetes.io/name: {{ .Chart.Name }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
Service account name — uses .Values.serviceAccount.name if set, otherwise fullname.
*/}}
{{- define "attendance-service.serviceAccountName" -}}
{{- .Values.serviceAccount.name | default (include "attendance-service.fullname" .) }}
{{- end }}

{{/*
Full image reference: [registry/]repository:tag
Prepends global.serviceImageRegistry when set (non-empty), otherwise uses repository directly.
*/}}
{{- define "attendance-service.image" -}}
{{- $global := .Values.global | default dict }}
{{- $registry := $global.serviceImageRegistry | default "" }}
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
{{- define "attendance-service.accountsGrpcAddr" -}}
{{- printf "%s:50053" (printf "%s-user-service" .Release.Name | trunc 63 | trimSuffix "-") }}
{{- end }}

{{/*
Default ticket-service gRPC address: the same-release ticket-service Service
(<release>-ticket-service, as ticket-service.fullname) on its gRPC port.
*/}}
{{- define "attendance-service.ticketGrpcAddr" -}}
{{- printf "%s:50051" (printf "%s-ticket-service" .Release.Name | trunc 63 | trimSuffix "-") }}
{{- end }}

{{/*
Default auth-service base URL: the same-release auth-service Service
(<release>-auth-service, as auth-service.fullname) on its HTTP port.
*/}}
{{- define "attendance-service.authBaseUrl" -}}
{{- printf "http://%s:3000" (printf "%s-auth-service" .Release.Name | trunc 63 | trimSuffix "-") }}
{{- end }}
