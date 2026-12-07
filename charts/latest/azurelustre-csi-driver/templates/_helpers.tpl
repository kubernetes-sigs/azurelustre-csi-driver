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

{{- define "azurelustre.serviceAccountNameGenevaMds" -}}
{{ include "azurelustre.fullname" . }}-geneva-mds
{{- end -}}

{{- define "azurelustre.serviceAccountNameGenevaCollector" -}}
{{ include "azurelustre.fullname" . }}-geneva-collector
{{- end -}}

{{/* Keep the namespace/fullname boundary unambiguous for cluster-scoped RBAC. */}}
{{- define "azurelustre.genevaTokenRbacName" -}}
{{- printf "%s.%s-geneva-token" .Release.Namespace (include "azurelustre.fullname" .) -}}
{{- end -}}

{{- define "azurelustre.genevaEnabled" -}}
{{- $logging := default (dict) .Values.logging -}}
{{- $azure := default (dict) .Values.Azure -}}
{{- $cluster := default (dict) $azure.Cluster -}}
{{- if eq (upper (trim (toString (default "" $cluster.Cloud)))) "AZUREPUBLICCLOUD" -}}
{{- $enabled := lower (toString $logging.enabled) -}}
{{- if kindIs "invalid" $logging.enabled -}}
{{- $enabled = toString (ne (.Files.Get "files/geneva-profile") "") -}}
{{- end -}}
{{- if eq $enabled "true" -}}
true
{{- else if ne $enabled "false" -}}
{{- fail "logging.enabled must be true or false on Azure public cloud" -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/* Use the chart pin unless a standalone install explicitly overrides it. */}}
{{- define "azurelustre.genevaImage" -}}
{{- $root := index . 0 -}}
{{- $component := index . 1 -}}
{{- $pin := index (fromYaml ($root.Files.Get "files/geneva.yaml")).images $component -}}
{{- $image := (index $root.Values.logging $component).image -}}
{{- if and ($root.Files.Get "files/geneva-profile") (or $image.repository $image.tag) -}}
{{- fail "Geneva telemetry images are fixed by the extension package" -}}
{{- end -}}
{{- printf "%s:%s" (default $pin.repository $image.repository) (default $pin.tag $image.tag) -}}
{{- end -}}

{{- define "azurelustre.genevaIdentityEnabled" -}}
{{- $identity := default dict .Values.Azure.Identity -}}
{{- if and
      (eq (lower (toString $identity.isEnabled)) "true")
      (kindIs "string" $identity.MSIAdapterYaml)
      (ne (trim $identity.MSIAdapterYaml) "") -}}
true
{{- end -}}
{{- end -}}

{{- define "azurelustre.genevaRegion" -}}
{{- $platform := default "" .Values.Azure.Cluster.Region -}}
{{- $override := default "" .Values.logging.geneva.region -}}
{{- if and $platform $override (ne (lower $platform) (lower $override)) -}}
{{- fail "logging.geneva.region must match Azure.Cluster.Region" -}}
{{- end -}}
{{- $region := default $override $platform -}}
{{- if not (regexMatch `^[A-Za-z0-9]+$` $region) -}}
{{- fail "logging.enabled requires a valid Azure.Cluster.Region or logging.geneva.region" -}}
{{- end -}}
{{- $region -}}
{{- end -}}

{{- define "azurelustre.genevaClusterResourceId" -}}
{{- $id := required "logging.enabled requires Azure.Cluster.ResourceId for agent identity" .Values.Azure.Cluster.ResourceId | trim | trimSuffix "/" | lower -}}
{{- if not (regexMatch "^/subscriptions/[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}/resourcegroups/[^/]+/providers/microsoft\\.containerservice/managedclusters/[^/]+$" $id) -}}
{{- fail "Azure.Cluster.ResourceId must be a complete native-AKS managed cluster ARM ID with a subscription UUID" -}}
{{- end -}}
{{- $id -}}
{{- end -}}

{{- define "azurelustre.genevaTenant" -}}
{{- $clusterId := include "azurelustre.genevaClusterResourceId" . -}}
{{- $tenant := index (splitList "/" $clusterId) 2 -}}
{{- if and .Values.logging.geneva.tenant (ne (lower (trim (toString .Values.logging.geneva.tenant))) $tenant) -}}
{{- fail "logging.geneva.tenant must match the cluster subscription ID" -}}
{{- end -}}
{{- $tenant -}}
{{- end -}}

{{/*
Role is the canonical cluster ARM ID with "/" replaced by "_". Resource group
names may contain Unicode characters that Geneva dimensions do not accept, so
such roles replace each unsupported character with "-" and append "." plus the
first 12 hex digits of the unmodified role's SHA-256. AKS cluster names cannot
contain ".", so this suffix cannot collide with an unmodified role.
*/}}
{{- define "azurelustre.genevaRole" -}}
{{- $role := regexReplaceAll "/" (include "azurelustre.genevaClusterResourceId" .) "_" -}}
{{- if not (regexMatch `^[a-z0-9_.()-]+$` $role) -}}
{{- $role = printf "%s.%s" (regexReplaceAll `[^a-z0-9_.()-]` $role "-") (sha256sum $role | trunc 12) -}}
{{- end -}}
{{- if and .Values.logging.geneva.role (ne (lower (trim (toString .Values.logging.geneva.role))) $role) -}}
{{- fail "logging.geneva.role must match the role derived from Azure.Cluster.ResourceId; leave it empty to derive it" -}}
{{- end -}}
{{- $role -}}
{{- end -}}

{{- define "azurelustre.genevaExtensionResourceId" -}}
{{- $extension := default (dict) .Values.Azure.Extension -}}
{{- $platform := default "" $extension.ResourceId -}}
{{- $override := default "" .Values.logging.geneva.extensionResourceId -}}
{{- if and $platform $override (ne (lower (trimSuffix "/" $platform)) (lower (trimSuffix "/" $override))) -}}
{{- fail "logging.geneva.extensionResourceId must match Azure.Extension.ResourceId" -}}
{{- end -}}
{{- $id := required "logging.enabled requires Azure.Extension.ResourceId or logging.geneva.extensionResourceId" (default $override $platform) -}}
{{- $parent := printf "%s/providers/microsoft.kubernetesconfiguration/extensions/" (include "azurelustre.genevaClusterResourceId" .) -}}
{{- $normalized := trimSuffix "/" (lower (toString $id)) -}}
{{- if not (and (hasPrefix $parent $normalized) (regexMatch `^[^/[:space:]?#]+$` (trimPrefix $parent $normalized))) -}}
{{- fail "Azure.Extension.ResourceId or logging.geneva.extensionResourceId must be a complete extension ARM ID under Azure.Cluster.ResourceId" -}}
{{- end -}}
{{- if and $extension.Name (ne (lower $extension.Name) (trimPrefix $parent $normalized)) -}}
{{- fail "Azure.Extension.ResourceId or logging.geneva.extensionResourceId must identify Azure.Extension.Name" -}}
{{- end -}}
{{- $id -}}
{{- end -}}

{{- define "azurelustre.genevaMdsServiceName" -}}
{{- $full := include "azurelustre.fullname" . -}}
{{- $base := $full | trunc 52 | trimSuffix "-" -}}
{{- if not (regexMatch `^[a-z][a-z0-9-]*$` $base) -}}
{{/* A Helm release may contain dots or start with a digit; a portable Service name cannot. */}}
{{- $base = printf "g-%s" (sha256sum $full | trunc 16) -}}
{{- end -}}
{{- printf "%s-geneva-mds" $base -}}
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
