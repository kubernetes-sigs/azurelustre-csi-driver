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

{{/* PriorityClass is cluster-scoped, and Kubernetes reserves the "system-" name prefix. */}}
{{- define "azurelustre.genevaPriorityClassName" -}}
{{- $name := printf "%s.%s-geneva" .Release.Namespace (include "azurelustre.fullname" .) -}}
{{- if hasPrefix "system-" $name -}}
{{- $name = printf "amlfs-%s" $name -}}
{{- end -}}
{{- $name -}}
{{- end -}}

{{/*
Telemetry is requested on Azure public cloud by logging.enabled=true or by a
managed package profile. An invalid request fails rendering.
*/}}
{{- define "azurelustre.genevaRequested" -}}
{{- $logging := default (dict) .Values.logging -}}
{{- $azure := .Values.Azure -}}
{{- if not (kindIs "map" $azure) -}}{{- $azure = dict -}}{{- end -}}
{{- $cluster := index $azure "Cluster" -}}
{{- if not (kindIs "map" $cluster) -}}{{- $cluster = dict -}}{{- end -}}
{{- if eq (upper (trim (toString (default "" $cluster.Cloud)))) "AZUREPUBLICCLOUD" -}}
{{- $explicit := not (kindIs "invalid" $logging.enabled) -}}
{{- $enabled := lower (toString $logging.enabled) -}}
{{- if not $explicit -}}
{{- $enabled = toString (ne (.Files.Get "files/geneva-profile") "") -}}
{{- end -}}
{{- if eq $enabled "true" -}}
{{- /* --reuse-values from a pre-Geneva release lacks these defaults; package-enabled telemetry then stays off so CSI still upgrades. */ -}}
{{- if and (kindIs "map" $logging.geneva) (kindIs "map" $logging.collector) -}}
true
{{- else if $explicit -}}
{{- fail "logging.enabled requires this chart's logging.geneva and logging.collector defaults; upgrade with --reset-then-reuse-values or without --reuse-values" -}}
{{- end -}}
{{- else if ne $enabled "false" -}}
{{- fail "logging.enabled must be true or false on Azure public cloud" -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{- define "azurelustre.genevaClusterResourceIdPattern" -}}
^/subscriptions/[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}/resourcegroups/[^/]+/providers/microsoft\.containerservice/managedclusters/[^/]+$
{{- end -}}

{{/*
Check the adapter as spliced in geneva-mds-deployment.yaml. AKS owns the
container contents; only check the shape of the fields it injects.
*/}}
{{- define "azurelustre.genevaAdapterValid" -}}
{{- if kindIs "string" . -}}
{{- $containers := fromYamlArray (printf "%s\n  name: addon-token-adapter" .) -}}
{{- if and (eq (len $containers) 1) (kindIs "map" (first $containers)) -}}
{{- $container := first $containers -}}
{{- $image := index $container "image" -}}
{{- $valid := and (eq (toString (index $container "name")) "addon-token-adapter") (kindIs "string" $image) (regexMatch `^\S+$` $image) (not (hasKey $container "restartPolicy")) -}}
{{- $fields := dict "command" "slice" "args" "slice" "imagePullPolicy" "string"
                    "livenessProbe" "map" "resources" "map" "securityContext" "map" -}}
{{- range $key, $kind := $fields -}}
{{- if hasKey $container $key -}}
{{- $value := index $container $key -}}
{{- if not (kindIs $kind $value) -}}
{{- $valid = false -}}
{{- else if eq $kind "slice" -}}
{{- range $value -}}
{{- if not (kindIs "string" .) -}}{{- $valid = false -}}{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- if $valid -}}true{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/*
Missing or invalid platform-injected Azure.* metadata turns off only
telemetry, so CSI still installs and upgrades. Reasons name fields, never
values, in a fixed order. The helpers below still fail on explicit
logging.geneva.* values that are invalid or conflict.
*/}}
{{- define "azurelustre.genevaMetadataIssues" -}}
{{- $issues := list -}}
{{- $azure := .Values.Azure -}}
{{- if not (kindIs "map" $azure) -}}{{- $azure = dict -}}{{- end -}}
{{- $cluster := index $azure "Cluster" -}}
{{- if not (kindIs "map" $cluster) -}}{{- $cluster = dict -}}{{- end -}}
{{- $extension := index $azure "Extension" -}}
{{- if not (kindIs "map" $extension) -}}{{- $extension = dict -}}{{- end -}}
{{- $identity := index $azure "Identity" -}}
{{- if not (kindIs "map" $identity) -}}{{- $identity = dict -}}{{- end -}}
{{- $geneva := index (default (dict) .Values.logging) "geneva" -}}
{{- if not (kindIs "map" $geneva) -}}{{- $geneva = dict -}}{{- end -}}
{{- $region := toString (default "" (index $cluster "Region")) -}}
{{- if $region -}}
{{- if not (regexMatch `^[A-Za-z0-9]+$` $region) -}}
{{- $issues = append $issues "Azure.Cluster.Region is invalid" -}}
{{- end -}}
{{- else if not (index $geneva "region") -}}
{{- $issues = append $issues "Azure.Cluster.Region is missing" -}}
{{- end -}}
{{- $clusterId := toString (default "" (index $cluster "ResourceId")) | trim | trimSuffix "/" | lower -}}
{{- $clusterValid := regexMatch (include "azurelustre.genevaClusterResourceIdPattern" .) $clusterId -}}
{{- if not $clusterId -}}
{{- $issues = append $issues "Azure.Cluster.ResourceId is missing" -}}
{{- else if not $clusterValid -}}
{{- $issues = append $issues "Azure.Cluster.ResourceId is invalid" -}}
{{- end -}}
{{- $extensionId := toString (default "" (index $extension "ResourceId")) | lower | trimSuffix "/" -}}
{{- if $extensionId -}}
{{- /* An invalid cluster ID is already reported; its extensions cannot be checked. */ -}}
{{- if $clusterValid -}}
{{- $parent := printf "%s/providers/microsoft.kubernetesconfiguration/extensions/" $clusterId -}}
{{- $extensionName := trimPrefix $parent $extensionId -}}
{{- $platformName := toString (default "" (index $extension "Name")) -}}
{{- if not (and (hasPrefix $parent $extensionId) (regexMatch `^[^/[:space:]?#]+$` $extensionName)) -}}
{{- $issues = append $issues "Azure.Extension.ResourceId is invalid" -}}
{{- else if and $platformName (ne (lower $platformName) $extensionName) -}}
{{- $issues = append $issues "Azure.Extension.Name does not match Azure.Extension.ResourceId" -}}
{{- end -}}
{{- end -}}
{{- else if not (index $geneva "extensionResourceId") -}}
{{- $issues = append $issues "Azure.Extension.ResourceId is missing" -}}
{{- end -}}
{{- if ne (lower (toString (default "" (index $identity "isEnabled")))) "true" -}}
{{- $issues = append $issues "Azure.Identity.isEnabled is not true" -}}
{{- end -}}
{{- $identityType := toString (default "" (index $identity "Type")) -}}
{{- if and $identityType (ne (lower $identityType) "akscreated") -}}
{{- $issues = append $issues "Azure.Identity.Type is unsupported" -}}
{{- end -}}
{{- $adapter := index $identity "MSIAdapterYaml" -}}
{{- if or (kindIs "invalid" $adapter) (eq (trim (toString $adapter)) "") -}}
{{- $issues = append $issues "Azure.Identity.MSIAdapterYaml is missing" -}}
{{- else if not (include "azurelustre.genevaAdapterValid" $adapter) -}}
{{- $issues = append $issues "Azure.Identity.MSIAdapterYaml is invalid" -}}
{{- end -}}
{{- join "; " $issues -}}
{{- end -}}

{{- define "azurelustre.genevaEnabled" -}}
{{- if include "azurelustre.genevaRequested" . -}}
{{- if not (include "azurelustre.genevaMetadataIssues" .) -}}
true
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

{{- define "azurelustre.genevaRegion" -}}
{{- $platform := toString (default "" .Values.Azure.Cluster.Region) -}}
{{- $override := toString (default "" .Values.logging.geneva.region) -}}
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
{{- $id := required "logging.enabled requires Azure.Cluster.ResourceId for agent identity" .Values.Azure.Cluster.ResourceId | toString | trim | trimSuffix "/" | lower -}}
{{- if not (regexMatch (include "azurelustre.genevaClusterResourceIdPattern" .) $id) -}}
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
{{- $extension := .Values.Azure.Extension -}}
{{- if not (kindIs "map" $extension) -}}{{- $extension = dict -}}{{- end -}}
{{- $platform := toString (default "" $extension.ResourceId) -}}
{{- $override := toString (default "" .Values.logging.geneva.extensionResourceId) -}}
{{- if and $platform $override (ne (lower (trimSuffix "/" $platform)) (lower (trimSuffix "/" $override))) -}}
{{- fail "logging.geneva.extensionResourceId must match Azure.Extension.ResourceId" -}}
{{- end -}}
{{- $id := required "logging.enabled requires Azure.Extension.ResourceId or logging.geneva.extensionResourceId" (default $override $platform) -}}
{{- $parent := printf "%s/providers/microsoft.kubernetesconfiguration/extensions/" (include "azurelustre.genevaClusterResourceId" .) -}}
{{- $normalized := trimSuffix "/" (lower (toString $id)) -}}
{{- if not (and (hasPrefix $parent $normalized) (regexMatch `^[^/[:space:]?#]+$` (trimPrefix $parent $normalized))) -}}
{{- fail "Azure.Extension.ResourceId or logging.geneva.extensionResourceId must be a complete extension ARM ID under Azure.Cluster.ResourceId" -}}
{{- end -}}
{{- $name := toString (default "" $extension.Name) -}}
{{- if and $name (ne (lower $name) (trimPrefix $parent $normalized)) -}}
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
