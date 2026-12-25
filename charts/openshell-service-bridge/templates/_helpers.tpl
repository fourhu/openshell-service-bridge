{{/* Keep release-based names and the original immutable Deployment selector. */}}
{{- define "openshell-service-bridge.fullname" -}}
{{- default .Release.Name .Values.fullnameOverride -}}
{{- end -}}

{{- define "openshell-service-bridge.selectorLabels" -}}
app.kubernetes.io/name: openshell-service-bridge
app.kubernetes.io/instance: {{ .Release.Name | quote }}
{{- end -}}

{{- define "openshell-service-bridge.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" | quote }}
{{ include "openshell-service-bridge.selectorLabels" . }}
app.kubernetes.io/version: {{ include "openshell-service-bridge.version" . | trimAll "-_." | trunc 63 | trimAll "-_." | default "unknown" | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service | quote }}
{{- end -}}

{{- define "openshell-service-bridge.version" -}}
{{- if kindIs "string" .Values.image -}}
{{- .Chart.AppVersion -}}
{{- else -}}
{{- default .Chart.AppVersion .Values.image.tag -}}
{{- end -}}
{{- end -}}

{{/* Accept a full image reference from 0.2 values files. */}}
{{- define "openshell-service-bridge.image" -}}
{{- if kindIs "string" .Values.image -}}
{{- .Values.image -}}
{{- else -}}
{{- printf "%s:%s" .Values.image.repository (include "openshell-service-bridge.version" .) -}}
{{- end -}}
{{- end -}}

{{- define "openshell-service-bridge.validate" -}}
{{- if eq .Values.routing.mode "supervisor" -}}
  {{- if not (and .Values.supervisor.caSecret .Values.supervisor.serviceDomain) -}}
    {{- fail "supervisor.caSecret and supervisor.serviceDomain required in supervisor mode" -}}
  {{- end -}}
  {{- if and (eq .Values.supervisor.discovery.mode "watch") (gt (len .Values.workspaces) 4) -}}
    {{- fail "select supervisor.discovery.mode=snapshot for more than four workspaces" -}}
  {{- end -}}
{{- end -}}
{{- if not (or .Values.discovery.clientSecret .Values.discovery.tokenSecret) -}}
  {{- fail "discovery.clientSecret or discovery.tokenSecret required" -}}
{{- end -}}
{{- end -}}
