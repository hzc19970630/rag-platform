{{/*
Expand the name of the chart.
*/}}
{{- define "rag-platform.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/*
Create a default fully qualified app name.
*/}}
{{- define "rag-platform.fullname" -}}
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
Chart label.
*/}}
{{- define "rag-platform.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/*
Common labels.
*/}}
{{- define "rag-platform.labels" -}}
helm.sh/chart: {{ include "rag-platform.chart" . }}
{{ include "rag-platform.selectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- with .Values.commonLabels }}
{{ toYaml . }}
{{- end }}
{{- end -}}

{{/*
Base selector labels.
*/}}
{{- define "rag-platform.selectorLabels" -}}
app.kubernetes.io/name: {{ include "rag-platform.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{/*
Component-specific selector labels.
*/}}
{{- define "rag-platform.componentSelectorLabels" -}}
{{ include "rag-platform.selectorLabels" .root }}
app.kubernetes.io/component: {{ .component }}
{{- end -}}

{{/*
Component-specific full labels.
*/}}
{{- define "rag-platform.componentLabels" -}}
{{ include "rag-platform.labels" .root }}
app.kubernetes.io/component: {{ .component }}
{{- end -}}

{{/*
ServiceAccount name.
*/}}
{{- define "rag-platform.serviceAccountName" -}}
{{- if .Values.serviceAccount.create -}}
{{- default (include "rag-platform.fullname" .) .Values.serviceAccount.name -}}
{{- else -}}
{{- default "default" .Values.serviceAccount.name -}}
{{- end -}}
{{- end -}}

{{/*
Resolve a container image reference supporting global.imageRegistry and @sha256 digest pinning.
*/}}
{{- define "rag-platform.image" -}}
{{- $registry := .root.Values.global.imageRegistry -}}
{{- $repo := .image.repository -}}
{{- if $registry -}}
{{- $repo = printf "%s/%s" (trimSuffix "/" $registry) (trimPrefix "/" $repo) -}}
{{- end -}}
{{- $tag := default .root.Chart.AppVersion .image.tag -}}
{{- if .image.digest -}}
{{- printf "%s@%s" $repo .image.digest -}}
{{- else -}}
{{- printf "%s:%s" $repo $tag -}}
{{- end -}}
{{- end -}}

{{/*
Name of the Kubernetes Secret holding sensitive credentials.
*/}}
{{- define "rag-platform.secretName" -}}
{{- if .Values.secrets.existingSecret -}}
{{- .Values.secrets.existingSecret -}}
{{- else -}}
{{- printf "%s-secrets" (include "rag-platform.fullname" .) -}}
{{- end -}}
{{- end -}}

{{/*
Validate safety invariants at template render time (fail-fast before cluster apply).
*/}}
{{- define "rag-platform.validate" -}}
{{- if eq .Values.app.env "production" -}}
  {{- if not .Values.secrets.existingSecret -}}
    {{- fail "app.env=production requires secrets.existingSecret; do not embed plaintext credentials in Helm values" -}}
  {{- end -}}
  {{- if ne .Values.app.tenantRlsMode "enforce" -}}
    {{- fail "app.env=production requires app.tenantRlsMode=enforce" -}}
  {{- end -}}
  {{- if .Values.bundledDependencies.enabled -}}
    {{- fail "bundledDependencies.enabled must be false when app.env=production; connect to external HA PostgreSQL/Valkey/S3" -}}
  {{- end -}}
{{- end -}}
{{- if and (not .Values.secrets.existingSecret) (not .Values.secrets.create) -}}
  {{- fail "either secrets.existingSecret or secrets.create=true must be configured" -}}
{{- end -}}
{{- if and (not .Values.bundledDependencies.enabled) (not .Values.app.redis.addr) (not .Values.app.redis.sentinelAddrs) -}}
  {{- fail "configure app.redis.addr or app.redis.sentinelAddrs (+ app.redis.sentinelMaster) when bundledDependencies.enabled=false" -}}
{{- end -}}
{{- if and (not .Values.bundledDependencies.enabled) (not .Values.app.s3.endpoint) -}}
  {{- fail "configure app.s3.endpoint when bundledDependencies.enabled=false" -}}
{{- end -}}
{{- end -}}

{{/*
Resolved internal service endpoints.
*/}}
{{- define "rag-platform.docreaderAddr" -}}
{{- printf "%s-docreader:%d" (include "rag-platform.fullname" .) (int .Values.docreader.grpcPort) -}}
{{- end -}}

{{- define "rag-platform.tablehouseUrl" -}}
{{- if .Values.app.tablehouse.enabled -}}
{{- printf "http://%s-tablehouse:%d" (include "rag-platform.fullname" .) (int .Values.tablehouse.port) -}}
{{- end -}}
{{- end -}}

{{- define "rag-platform.redisAddr" -}}
{{- if .Values.app.redis.addr -}}
{{- .Values.app.redis.addr -}}
{{- else if .Values.bundledDependencies.enabled -}}
{{- printf "%s-valkey:6379" (include "rag-platform.fullname" .) -}}
{{- end -}}
{{- end -}}

{{- define "rag-platform.s3Endpoint" -}}
{{- if .Values.app.s3.endpoint -}}
{{- .Values.app.s3.endpoint -}}
{{- else if .Values.bundledDependencies.enabled -}}
{{- printf "%s-minio:9000" (include "rag-platform.fullname" .) -}}
{{- end -}}
{{- end -}}

{{- define "rag-platform.s3Bucket" -}}
{{- if .Values.bundledDependencies.enabled -}}
{{- .Values.bundledDependencies.minio.bucket -}}
{{- else -}}
{{- .Values.app.s3.bucket -}}
{{- end -}}
{{- end -}}

{{/*
Image pull secrets stanza.
*/}}
{{- define "rag-platform.imagePullSecrets" -}}
{{- with .Values.global.imagePullSecrets }}
imagePullSecrets:
  {{- toYaml . | nindent 2 }}
{{- end -}}
{{- end -}}

{{/*
Hardened container securityContext shared by Go/Python workloads.
*/}}
{{- define "rag-platform.containerSecurityContext" -}}
allowPrivilegeEscalation: false
readOnlyRootFilesystem: true
runAsNonRoot: true
capabilities:
  drop:
    - ALL
seccompProfile:
  type: RuntimeDefault
{{- end -}}

{{/*
Pod-level securityContext for Go binaries (UID 10001).
*/}}
{{- define "rag-platform.appPodSecurityContext" -}}
runAsNonRoot: true
runAsUser: 10001
runAsGroup: 10001
fsGroup: 10001
seccompProfile:
  type: RuntimeDefault
{{- end -}}

{{/*
Secret environment variables injected into api and worker (least privilege).
docreader receives ZERO secret env vars; tablehouse receives only S3 credentials.
*/}}
{{- define "rag-platform.appSecretEnv" -}}
{{- $secretName := include "rag-platform.secretName" . -}}
{{- $keys := .Values.secrets.keys -}}
- name: DATABASE_URL
  valueFrom:
    secretKeyRef:
      name: {{ $secretName }}
      key: {{ $keys.databaseUrl }}
- name: MAINTENANCE_DATABASE_URL
  valueFrom:
    secretKeyRef:
      name: {{ $secretName }}
      key: {{ $keys.maintenanceDatabaseUrl }}
      optional: {{ ne .Values.app.tenantRlsMode "enforce" }}
- name: S3_ACCESS_KEY
  valueFrom:
    secretKeyRef:
      name: {{ $secretName }}
      key: {{ $keys.s3AccessKey }}
- name: S3_SECRET_KEY
  valueFrom:
    secretKeyRef:
      name: {{ $secretName }}
      key: {{ $keys.s3SecretKey }}
- name: CONNECTOR_ENCRYPTION_KEY
  valueFrom:
    secretKeyRef:
      name: {{ $secretName }}
      key: {{ $keys.connectorEncryptionKey }}
- name: JWT_SIGNING_KEY
  valueFrom:
    secretKeyRef:
      name: {{ $secretName }}
      key: {{ $keys.jwtSigningKey }}
      optional: {{ ne .Values.app.env "production" }}
- name: API_KEY_PEPPER
  valueFrom:
    secretKeyRef:
      name: {{ $secretName }}
      key: {{ $keys.apiKeyPepper }}
      optional: {{ ne .Values.app.env "production" }}
- name: REDIS_PASSWORD
  valueFrom:
    secretKeyRef:
      name: {{ $secretName }}
      key: {{ $keys.redisPassword }}
      optional: true
- name: REDIS_SENTINEL_PASSWORD
  valueFrom:
    secretKeyRef:
      name: {{ $secretName }}
      key: {{ $keys.redisSentinelPassword }}
      optional: true
- name: OIDC_CLIENT_SECRET
  valueFrom:
    secretKeyRef:
      name: {{ $secretName }}
      key: {{ $keys.oidcClientSecret }}
      optional: true
- name: LDAP_BIND_PASSWORD
  valueFrom:
    secretKeyRef:
      name: {{ $secretName }}
      key: {{ $keys.ldapBindPassword }}
      optional: true
- name: CHAT_API_KEY
  valueFrom:
    secretKeyRef:
      name: {{ $secretName }}
      key: {{ $keys.chatApiKey }}
      optional: true
- name: EMBEDDING_API_KEY
  valueFrom:
    secretKeyRef:
      name: {{ $secretName }}
      key: {{ $keys.embeddingApiKey }}
      optional: true
- name: RERANK_API_KEY
  valueFrom:
    secretKeyRef:
      name: {{ $secretName }}
      key: {{ $keys.rerankApiKey }}
      optional: true
- name: KMS_VAULT_TOKEN
  valueFrom:
    secretKeyRef:
      name: {{ $secretName }}
      key: {{ $keys.kmsVaultToken }}
      optional: true
- name: KMS_HTTP_TOKEN
  valueFrom:
    secretKeyRef:
      name: {{ $secretName }}
      key: {{ $keys.kmsHttpToken }}
      optional: true
- name: AUDIT_HMAC_KEY
  valueFrom:
    secretKeyRef:
      name: {{ $secretName }}
      key: {{ $keys.auditHmacKey }}
      optional: true
- name: CRYPTO_SM2_PRIVATE_KEY
  valueFrom:
    secretKeyRef:
      name: {{ $secretName }}
      key: {{ $keys.cryptoSm2PrivateKey }}
      optional: true
{{- end -}}

{{/*
Secret environment variables injected into DB admin hook Jobs (migrate, seed, backfill).
*/}}
{{- define "rag-platform.adminJobSecretEnv" -}}
{{- $secretName := include "rag-platform.secretName" . -}}
{{- $keys := .Values.secrets.keys -}}
- name: DATABASE_URL
  valueFrom:
    secretKeyRef:
      name: {{ $secretName }}
      key: {{ $keys.databaseUrl }}
- name: ADMIN_DATABASE_URL
  valueFrom:
    secretKeyRef:
      name: {{ $secretName }}
      key: {{ $keys.adminDatabaseUrl }}
      optional: {{ ne .Values.app.tenantRlsMode "enforce" }}
{{- end -}}
