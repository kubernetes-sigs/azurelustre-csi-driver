{{/* vim: set filetype=mustache: */}}

{{/* Expand the name of the chart.*/}}
{{- define "azurelustre.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/*
Create chart name and version as used by the chart label.
*/}}
{{- define "azurelustre.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/* The chart major, not appVersion or an overridden image tag, controls extension upgrades. */}}
{{- define "azurelustre.checkReleaseMajor" -}}
{{- $oldChart := dig "metadata" "labels" "helm.sh/chart" "" .installed -}}
{{- $version := trimPrefix (printf "%s-" .chart.Name) $oldChart -}}
{{- if or (eq $oldChart $version) (not (regexMatch "^(0|[1-9][0-9]*)\\.[0-9]+\\.[0-9]+([-_+][0-9A-Za-z._+-]+)?$" $version)) -}}
{{- fail (printf "Cannot identify the installed chart release from helm.sh/chart (%s) for target %s. Verify the existing release before upgrading; see docs/upgrade-csi-driver.md." ($oldChart | default "missing") .chart.Version) -}}
{{- end -}}
{{- $from := ternary "development" (first (splitList "." $version)) (eq $version "0.0.0") -}}
{{- $to := ternary "development" (printf "%d" (semver .chart.Version).Major) (eq .chart.Version "0.0.0") -}}
{{- if ne $from $to -}}
{{- $reason := "Follow the migration instructions for that release pair." -}}
{{- if and (eq $from "0") (eq $to "1") -}}
{{- $reason = "0.x to 1.x requires a clean driver migration. Let the old driver finish unmounting first." -}}
{{- end -}}
{{- fail (printf "Cannot change Azure Lustre CSI from chart %s to %s in place. %s See docs/upgrade-csi-driver.md." $version .chart.Version $reason) -}}
{{- end -}}
{{- end -}}

{{/* A missing CSIDriver is not evidence of a fresh install or permission to rename the driver. */}}
{{- define "azurelustre.checkCSIDriverRepair" -}}
{{- $controller := .controller -}}
{{- $annotations := $controller.metadata.annotations | default dict -}}
{{- $release := .root.Release -}}
{{- $driverName := .root.Values.csidriver.name -}}
{{- if or (ne (index $annotations "meta.helm.sh/release-name") $release.Name) (ne (index $annotations "meta.helm.sh/release-namespace") $release.Namespace) (ne (dig "metadata" "labels" "app.kubernetes.io/managed-by" "" $controller) $release.Service) -}}
{{- fail (printf "Cannot restore CSIDriver %s: controller Deployment %s/%s is not owned by Helm release %s." $driverName $release.Namespace $controller.metadata.name $release.Name) -}}
{{- end -}}
{{- include "azurelustre.checkReleaseMajor" (dict "chart" .root.Chart "installed" $controller) -}}
{{- $args := list -}}
{{- range $controller.spec.template.spec.containers -}}
{{- if eq .name "azurelustre" -}}{{- $args = .args | default list -}}{{- end -}}
{{- end -}}
{{- if not (has (printf "--drivername=%s" $driverName) $args) -}}
{{- fail (printf "Cannot restore CSIDriver %s: the installed controller does not identify this driver. Keep csidriver.name unchanged." $driverName) -}}
{{- end -}}
{{- end -}}

{{/*
Common selectors.
*/}}
{{- define "azurelustre.selectorLabels" -}}
app.kubernetes.io/name: {{ template "azurelustre.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{/*
Common labels.
*/}}
{{- define "azurelustre.labels" -}}
{{- include "azurelustre.selectorLabels" . }}
app.kubernetes.io/part-of: {{ template "azurelustre.name" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
helm.sh/chart: {{ template "azurelustre.chart" . }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end -}}

{{/*
Full entity names.
*/}}
{{- define "azurelustre.fullname" -}}
{{- if .Values.fullnameOverride -}}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- $name := default .Chart.Name .Values.nameOverride -}}
{{- if contains $name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{- define "azurelustre.clientUpgradeLeaseName" -}}
{{- printf "%s-client-upgrade" (include "azurelustre.fullname" .) -}}
{{- end -}}

{{/*
Create the pre-delete guard resource name after adding its suffix.
*/}}
{{- define "azurelustre.preDeleteGuardName" -}}
{{- printf "%s-predelete-guard" (include "azurelustre.fullname" . | trunc 47 | trimSuffix "-") -}}
{{- end -}}

{{- define "azurelustre.serviceAccountNameController" -}}
csi-azurelustre-controller-sa
{{- end -}}

{{- define "azurelustre.serviceAccountNameNode" -}}
csi-azurelustre-node-sa
{{- end -}}

{{/*
Keep the configured identity authoritative while accepting matching legacy flags.
*/}}
{{- define "azurelustre.driverArgs" -}}
{{- $name := required "csidriver.name must be set" .name -}}
{{- $message := printf "drivername in %s must match csidriver.name; configure identity through csidriver.name" .source -}}
{{- $needsValue := false -}}
{{- range .args -}}
  {{- $arg := toString . -}}
  {{- if $needsValue -}}
    {{- if ne $arg $name -}}{{ fail $message }}{{- end -}}
    {{- $needsValue = false -}}
  {{- else if or (eq $arg "--drivername") (eq $arg "-drivername") -}}
    {{- $needsValue = true -}}
  {{- else if or (hasPrefix "--drivername=" $arg) (hasPrefix "-drivername=" $arg) -}}
    {{- if ne (regexReplaceAll "^--?drivername=" $arg "") $name -}}{{ fail $message }}{{- end -}}
  {{- end -}}
{{- end -}}
{{- if $needsValue -}}{{ fail $message }}{{- end }}
- {{ printf "--drivername=%s" $name | quote }}
{{- range .args }}
- {{ . | quote }}
{{- end }}
{{- end -}}

{{/*
Image pull secrets.
*/}}
{{- define "azurelustre.imagePullSecrets" -}}
{{- with .Values.imagePullSecrets }}
imagePullSecrets:
  {{- range . }}
  - name: {{ . }}
  {{- end }}
{{- end }}
{{- end -}}
