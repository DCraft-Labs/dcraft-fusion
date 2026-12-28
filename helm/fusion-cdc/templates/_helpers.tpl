{{/*
Fusion CDC Engine — Helm Helper Templates
*/}}

{{/*
Expand the name of the chart.
*/}}
{{- define "fusion-cdc.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Create a default fully qualified app name.
*/}}
{{- define "fusion-cdc.fullname" -}}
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
Chart label
*/}}
{{- define "fusion-cdc.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Common labels
*/}}
{{- define "fusion-cdc.labels" -}}
helm.sh/chart: {{ include "fusion-cdc.chart" . }}
{{ include "fusion-cdc.selectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/part-of: fusion-cdc
{{- end }}

{{/*
Selector labels
*/}}
{{- define "fusion-cdc.selectorLabels" -}}
app.kubernetes.io/name: {{ include "fusion-cdc.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
Control-plane image
*/}}
{{- define "fusion-cdc.controlPlaneImage" -}}
{{- $registry := .Values.global.imageRegistry -}}
{{- $repo := .Values.controlPlane.image.repository -}}
{{- $tag := .Values.controlPlane.image.tag | default .Chart.AppVersion -}}
{{- if $registry -}}
{{- printf "%s/%s:%s" $registry $repo $tag -}}
{{- else -}}
{{- printf "%s:%s" $repo $tag -}}
{{- end }}
{{- end }}

{{/*
CDC Worker image
*/}}
{{- define "fusion-cdc.workerImage" -}}
{{- $registry := .Values.global.imageRegistry -}}
{{- $repo := .Values.cdcWorkers.image.repository -}}
{{- $tag := .Values.cdcWorkers.image.tag | default .Chart.AppVersion -}}
{{- if $registry -}}
{{- printf "%s/%s:%s" $registry $repo $tag -}}
{{- else -}}
{{- printf "%s:%s" $repo $tag -}}
{{- end }}
{{- end }}

{{/*
Transform Worker image — also used by the v1.3.4 iceberg committer
runner (iceberg_committer.py ships in the transform-worker image).
*/}}
{{- define "fusion-cdc.transformWorkerImage" -}}
{{- $registry := .Values.global.imageRegistry -}}
{{- $repo := .Values.transformWorker.image.repository -}}
{{- $tag := .Values.transformWorker.image.tag | default .Chart.AppVersion -}}
{{- if $registry -}}
{{- printf "%s/%s:%s" $registry $repo $tag -}}
{{- else -}}
{{- printf "%s:%s" $repo $tag -}}
{{- end }}
{{- end }}

{{/*
Redis service name
*/}}
{{- define "fusion-cdc.redisHost" -}}
{{- printf "%s-redis-master.%s.svc.cluster.local" .Release.Name .Release.Namespace -}}
{{- end }}

{{/*
Control-plane service URL (internal)
*/}}
{{- define "fusion-cdc.controlPlaneURL" -}}
{{- printf "http://%s-control-plane-svc.%s.svc.cluster.local:8000" .Release.Name .Release.Namespace -}}
{{- end }}

{{/*
v1.3.5 Fix 5: Nessie service DNS name (used by the committer's
startupProbe to wait for Nessie /api/v1/config before the main
process starts). Matches the Service rendered by nessie.yaml
(<fullname>-nessie.<ns>.svc.cluster.local).
*/}}
{{- define "fusion-cdc.nessieHost" -}}
{{- printf "%s-nessie.%s.svc.cluster.local" (include "fusion-cdc.fullname" .) .Release.Namespace -}}
{{- end }}

{{/*
Any image: (dict "root" $ "image" .Values.x.image)
*/}}
{{- define "fusion-cdc.image" -}}
{{- $ref := printf "%s:%s" .image.repository (.image.tag | default .root.Chart.AppVersion) -}}
{{- if .root.Values.global.imageRegistry -}}
{{- printf "%s/%s" .root.Values.global.imageRegistry $ref -}}
{{- else -}}
{{- $ref -}}
{{- end }}
{{- end }}

{{/*
Name of the secret that holds every shared key
*/}}
{{- define "fusion-cdc.secretName" -}}
{{- .Values.controlPlane.secrets.secretName | default (printf "%s-secrets" .Release.Name) -}}
{{- end }}

{{/*
Environment variables from the shared secret: (dict "root" $ "keys" (list "REDIS_URL" ...)).
A key can be given another name in the container: "WORKER_TOKEN=WORKER_SHARED_SECRET".
*/}}
{{- define "fusion-cdc.secretEnv" -}}
{{- $name := include "fusion-cdc.secretName" .root -}}
{{- range .keys }}
{{- $pair := splitList "=" . }}
- name: {{ first $pair }}
  valueFrom:
    secretKeyRef:
      name: {{ $name }}
      key: {{ last $pair }}
{{- end }}
{{- end }}

{{/*
Which addresses that customers type are open. Every service that connects to them gets the same ones.
Argument: dict "root" $, "storage" true for services that do not get lakeSink.s3SecretName as a whole, and
"lake" false for those that never open our own lake.
*/}}
{{- define "fusion-cdc.addressEnv" -}}
{{- $v := .root.Values -}}
- name: ALLOWED_INTERNAL_HOSTS
  value: {{ join "," $v.addresses.allowedInternalHosts | quote }}
- name: INTERNAL_NETWORKS
  value: {{ join "," $v.addresses.internalNetworks | quote }}
{{- if ne .lake false }}
- name: CATALOG_URI
  value: {{ $v.lakeSink.catalogUri | default (printf "http://%s:%v/iceberg/" (include "fusion-cdc.nessieHost" .root) $v.nessie.service.apiPort) | quote }}
{{- if and .storage $v.lakeSink.s3SecretName }}
- name: S3_ENDPOINT
  valueFrom:
    secretKeyRef:
      name: {{ $v.lakeSink.s3SecretName | quote }}
      key: S3_ENDPOINT
      optional: true
{{- end }}
{{- end }}
{{- end }}

{{/*
Source types the Rust worker reads, as a comma list. Format 1 supports MongoDB only.
*/}}
{{- define "fusion-cdc.captureTypes" -}}
{{- $types := list -}}
{{- if .Values.captureWorker.enabled -}}
{{- $s := .Values.captureWorker.sources -}}
{{- $v2 := eq (int .Values.captureWorker.eventFormat) 2 -}}
{{- if $s.mongodb }}{{ $types = append $types "mongodb" }}{{ end -}}
{{- if and $s.mysql $v2 }}{{ $types = append $types "mysql" }}{{ end -}}
{{- if and $s.postgres $v2 }}{{ $types = append $types "postgres" }}{{ end -}}
{{- end -}}
{{- join "," $types -}}
{{- end }}

{{/*
Two workers must never read the same source.
*/}}
{{- define "fusion-cdc.checkWorkers" -}}
{{- $types := splitList "," (include "fusion-cdc.captureTypes" .) -}}
{{- range $t := list "postgres" "mysql" "mongodb" }}
{{- if and (index $.Values.cdcWorkers $t).enabled (has $t $types) }}
{{- fail (printf "cdcWorkers.%s and captureWorker.sources.%s are both on: every change would be copied twice. Turn one off." $t $t) }}
{{- end }}
{{- end }}
{{- end }}

{{/*
Security settings of the platform's own containers
*/}}
{{- define "fusion-cdc.podSecurity" -}}
runAsNonRoot: true
runAsUser: {{ . }}
runAsGroup: {{ . }}
fsGroup: {{ . }}
seccompProfile:
  type: RuntimeDefault
{{- end }}

{{/*
A file of gateway/ with the addresses of this installation:
(dict "root" $ "file" "files/..." "swap" (dict "old text" "new text")). Fails when the old text is gone,
because the gateway would then call an address that does not exist.
*/}}
{{- define "fusion-cdc.gatewayFile" -}}
{{- $text := .root.Files.Get .file -}}
{{- if not $text }}{{ fail (printf "%s is missing from the chart" .file) }}{{ end -}}
{{- range $old, $new := .swap -}}
{{- if not (contains $old $text) }}{{ fail (printf "%s no longer contains %q" $.file $old) }}{{ end -}}
{{- $text = replace $old $new $text -}}
{{- end -}}
{{- $text -}}
{{- end }}

{{/*
The CA and the client certificate for Redis, in every pod that talks to Redis (redis.tls.secretName).
The address in the shared secret names them: rediss://...?ssl_ca_certs=/etc/redis-tls/ca.crt&...
*/}}
{{- define "fusion-cdc.redisTLSMount" -}}
{{- if .Values.redis.tls.secretName }}
- name: redis-tls
  mountPath: /etc/redis-tls
  readOnly: true
{{- end }}
{{- end }}
{{- define "fusion-cdc.redisTLSVolume" -}}
{{- with .Values.redis.tls.secretName }}
- name: redis-tls
  secret:
    secretName: {{ . | quote }}
    defaultMode: 0444
{{- end }}
{{- end }}

{{/*
Sign-in settings of both gateways
*/}}
{{- define "fusion-cdc.gatewayOIDC" -}}
{{- $o := .Values.gateways.oidc -}}
- name: OIDC_ISSUER
  value: {{ required "gateways.oidc.issuer is required: the gateways let nobody in without a checked token" $o.issuer | quote }}
- name: OIDC_JWKS_URL
  value: {{ required "gateways.oidc.jwksUrl is required" $o.jwksUrl | quote }}
- name: OIDC_AUDIENCE
  value: {{ required "gateways.oidc.audience is required" $o.audience | quote }}
{{- end }}

{{/*
Which machines the pods may use, for example the ones that hold no databases
*/}}
{{- define "fusion-cdc.placement" -}}
{{- with .Values.global.nodeSelector }}
nodeSelector:
  {{- toYaml . | nindent 2 }}
{{- end }}
{{- with .Values.global.tolerations }}
tolerations:
  {{- toYaml . | nindent 2 }}
{{- end }}
{{- end }}
