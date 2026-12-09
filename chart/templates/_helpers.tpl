{{- define "tibber-pulse-bot.fullname" -}}
{{- $name := default .Release.Name .Values.fullnameOverride | trunc 63 -}}
{{- regexReplaceAll "[-.]+$" $name "" -}}
{{- end -}}

{{- define "tibber-pulse-bot.labels" -}}
app.kubernetes.io/name: {{ .Chart.Name | quote }}
app.kubernetes.io/instance: {{ .Release.Name | quote }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service | quote }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | quote }}
{{- end -}}

{{- define "tibber-pulse-bot.selectorLabels" -}}
app.kubernetes.io/name: {{ .Chart.Name | quote }}
app.kubernetes.io/instance: {{ .Release.Name | quote }}
{{- end -}}

{{- define "tibber-pulse-bot.secretName" -}}
{{- if .Values.pulse.existingSecret -}}
{{- .Values.pulse.existingSecret -}}
{{- else -}}
{{- include "tibber-pulse-bot.fullname" . -}}
{{- end -}}
{{- end -}}

{{/* Only public ciphertext or a non-secret revision may be used for a marker. */}}
{{- define "tibber-pulse-bot.rotationMarker" -}}
{{- $revision := default .Release.Revision .Values.pulse.passwordRevision | toString -}}
{{- with (.Values.pulse.sealedSecret | default dict).encryptedPassword -}}
{{- $revision = . -}}
{{- end -}}
{{- printf "revision-%s" ($revision | sha256sum | trunc 32) -}}
{{- end -}}

{{- define "tibber-pulse-bot.clientID" -}}
{{- $release := printf "%s/%s" .Release.Namespace .Release.Name -}}
{{- default (printf "tibber%s" ($release | sha256sum | trunc 17)) .Values.mqtt.clientID -}}
{{- end -}}
