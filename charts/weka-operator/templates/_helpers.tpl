{{/*
Expand the name of the chart.
*/}}
{{- define "weka-operator.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Create a default fully qualified app name.
We truncate at 63 chars because some Kubernetes name fields are limited to this (by the DNS naming spec).
If release name contains chart name it will be used as a full name.
*/}}
{{- define "weka-operator.fullname" -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- $name := default .Chart.Name .Values.nameOverride }}
{{- if contains $name .Release.Name }}
{{- .Release.Name | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}
{{- end }}

{{/*
Create chart name and version as used by the chart label.
*/}}
{{- define "weka-operator.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Common labels
*/}}
{{- define "weka-operator.labels" -}}
helm.sh/chart: {{ include "weka-operator.chart" . }}
{{ include "weka-operator.selectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{/*
Selector labels
*/}}
{{- define "weka-operator.selectorLabels" -}}
app.kubernetes.io/name: {{ include "weka-operator.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
Create the name of the service account to use
*/}}
{{- define "weka-operator.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (include "weka-operator.fullname" .) .Values.serviceAccount.name }}
{{- else }}
{{- default "default" .Values.serviceAccount.name }}
{{- end }}
{{- end }}

{{/*
Port of a bind address (":8081" -> 8081).
*/}}
{{- define "weka-operator.addressPort" -}}
{{- . | toString | splitList ":" | last }}
{{- end }}

{{- /* The operator metrics bind address as rendered. A loopback host is widened to all interfaces with the same
       port: the metrics Service cannot reach a loopback listener, and the endpoint authenticates every request. */}}
{{- define "weka-operator.metricsBindAddress" -}}
{{- $addr := .Values.operatorMetricsBindAddress | default "" | toString }}
{{- if has (regexReplaceAll ":[0-9]+$" $addr "") (list "127.0.0.1" "localhost" "[::1]") }}
{{- printf ":%s" (include "weka-operator.addressPort" $addr) }}
{{- else }}
{{- $addr }}
{{- end }}
{{- end }}
