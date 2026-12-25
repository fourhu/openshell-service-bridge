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

{{- define "openshell-service-bridge.peakPods" -}}
{{- add (default .Values.replicaCount .Values.replicas) .Values.rollingUpdate.maxSurge -}}
{{- end -}}

{{- define "openshell-service-bridge.validate" -}}
{{- $replicas := int (default .Values.replicaCount .Values.replicas) -}}
{{- if and (eq (int .Values.rollingUpdate.maxSurge) 0) (eq (int .Values.rollingUpdate.maxUnavailable) 0) -}}
  {{- fail "rollingUpdate requires a positive maxSurge or maxUnavailable" -}}
{{- end -}}
{{- if and .Values.podDisruptionBudget.enabled (gt $replicas 1) (ge (int .Values.podDisruptionBudget.minAvailable) $replicas) -}}
  {{- fail "podDisruptionBudget.minAvailable must leave at least one replica available for eviction" -}}
{{- end -}}
{{- if and (eq .Values.routing.addressing "subdomain") (gt (len .Values.publicHost) 189) -}}
  {{- fail "subdomain addressing requires a publicHost of at most 189 characters" -}}
{{- end -}}
{{- if eq .Values.routing.mode "supervisor" -}}
  {{- if not (and .Values.supervisor.caSecret .Values.supervisor.serviceDomain) -}}
    {{- fail "supervisor.caSecret and supervisor.serviceDomain required in supervisor mode" -}}
  {{- end -}}
  {{- $peak := int (include "openshell-service-bridge.peakPods" .) -}}
  {{- $watches := mul $peak (len .Values.workspaces) -}}
  {{- if and (eq .Values.supervisor.discovery.mode "watch") (gt $watches 4) -}}
    {{- fail (printf "rollout needs %d watches (%d Pods including surge x %d workspaces), exceeding the OpenShell v0.1.11 limit of 4 per principal. Use supervisor.discovery.mode=snapshot or reduce replicas, maxSurge or workspaces" $watches $peak (len .Values.workspaces)) -}}
  {{- end -}}
{{- end -}}
{{- if not (or .Values.discovery.clientSecret .Values.discovery.tokenSecret) -}}
  {{- fail "discovery.clientSecret or discovery.tokenSecret required" -}}
{{- end -}}
{{- end -}}
