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
Whether migrate/seed Jobs run during pre-install (external DB + pre-existing Secret).
When secrets.create=true (without existingSecret) or bundledDependencies.enabled=true,
chart resources must exist before migrate/seed Jobs run, so pre-install hooks are skipped.
*/}}
{{- define "rag-platform.hooksUsePreInstall" -}}
{{- if and (not .Values.bundledDependencies.enabled) (not (and .Values.secrets.create (not .Values.secrets.existingSecret))) -}}
true
{{- end -}}
{{- end -}}

{{/*
ServiceAccount name used by migrate/seed Helm hook Jobs.
When serviceAccount.create=true and hooks run during pre-install, the main release
ServiceAccount does not exist yet; bind to a dedicated pre-install hook ServiceAccount
so fresh `helm install` never deadlocks waiting on a missing ServiceAccount.
*/}}
{{- define "rag-platform.hookServiceAccountName" -}}
{{- if and .Values.serviceAccount.create (eq (include "rag-platform.hooksUsePreInstall" .) "true") -}}
{{- printf "%s-hook" (include "rag-platform.fullname" . | trunc 58 | trimSuffix "-") -}}
{{- else -}}
{{- include "rag-platform.serviceAccountName" . -}}
{{- end -}}
{{- end -}}

{{/*
Whether api/worker Deployments should run the idempotent wait-db-migrate initContainer
so Pods never start against an unmigrated schema when migrate cannot run in pre-install
(bundledDependencies.enabled=true or chart-managed secrets.create=true).
*/}}
{{- define "rag-platform.needsInitMigrate" -}}
{{- if and (or .Values.hooks.migrate.enabled .Values.hooks.seed.enabled) (or .Values.bundledDependencies.enabled (and .Values.secrets.create (not .Values.secrets.existingSecret))) -}}
true
{{- end -}}
{{- end -}}

{{/*
Shell command executed by wait-db-migrate initContainer, respecting hooks.migrate/seed toggles.
*/}}
{{- define "rag-platform.initMigrateCommand" -}}
{{- if and .Values.hooks.migrate.enabled .Values.hooks.seed.enabled -}}
/usr/local/bin/migrate && /usr/local/bin/seed
{{- else if .Values.hooks.migrate.enabled -}}
/usr/local/bin/migrate
{{- else if .Values.hooks.seed.enabled -}}
/usr/local/bin/seed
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
  {{- if .Values.secrets.create -}}
    {{- fail "secrets.create must be false when app.env=production; provide credentials via secrets.existingSecret" -}}
  {{- end -}}
  {{- if ne .Values.app.tenantRlsMode "enforce" -}}
    {{- fail "app.env=production requires app.tenantRlsMode=enforce" -}}
  {{- end -}}
  {{- if .Values.bundledDependencies.enabled -}}
    {{- fail "bundledDependencies.enabled must be false when app.env=production; connect to external HA PostgreSQL/Valkey/S3" -}}
  {{- end -}}
  {{- if .Values.hooks.seed.enabled -}}
    {{- fail "hooks.seed.enabled must be false when app.env=production; do not seed development fixtures into a production database" -}}
  {{- end -}}
  {{- if not .Values.secrets.keys.jwtSigningKeys -}}
    {{- fail "app.env=production requires secrets.keys.jwtSigningKeys (JWT_SIGNING_KEYS must be present in secrets.existingSecret)" -}}
  {{- end -}}
  {{- if and .Values.app.tablehouse.enabled (not .Values.secrets.keys.tablehouseAuthToken) -}}
    {{- fail "app.env=production with app.tablehouse.enabled=true requires secrets.keys.tablehouseAuthToken (TABLEHOUSE_AUTH_TOKEN must be present in secrets.existingSecret)" -}}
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
{{- if and .Values.bundledDependencies.enabled .Values.app.s3.useWorkloadIdentity -}}
  {{- fail "app.s3.useWorkloadIdentity cannot be true when bundledDependencies.enabled=true (bundled MinIO requires static credentials)" -}}
{{- end -}}
{{- if .Values.app.s3.publicEndpoint -}}
  {{- if regexMatch "[\";'\\s]" (trim .Values.app.s3.publicEndpoint) -}}
    {{- fail "app.s3.publicEndpoint must not contain whitespace, quotes, or semicolons (used in Nginx CSP connect-src)" -}}
  {{- end -}}
{{- end -}}
{{- if and .Values.ingress.enabled (not .Values.web.enabled) -}}
  {{- range .Values.ingress.hosts -}}
    {{- range .paths -}}
      {{- if eq (default "api" .service) "web" -}}
        {{- fail "ingress.hosts references service=web while web.enabled=false; remove the web path or enable web with a custom-built image" -}}
      {{- end -}}
    {{- end -}}
  {{- end -}}
{{- end -}}
{{- end -}}

{{/*
Resolved internal service endpoints.
*/}}
{{- define "rag-platform.docreaderAddr" -}}
{{- printf "dns:///%s-docreader-headless:%d" (include "rag-platform.fullname" .) (int .Values.docreader.grpcPort) -}}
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
docreader receives ZERO secret env vars; tablehouse receives only S3 credentials
(unless workload identity is enabled) and TABLEHOUSE_AUTH_TOKEN.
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
{{- if not .Values.app.s3.useWorkloadIdentity }}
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
{{- end }}
- name: CONNECTOR_ENCRYPTION_KEY
  valueFrom:
    secretKeyRef:
      name: {{ $secretName }}
      key: {{ $keys.connectorEncryptionKey }}
      optional: true
- name: CONNECTOR_ENCRYPTION_KEYS
  valueFrom:
    secretKeyRef:
      name: {{ $secretName }}
      key: {{ $keys.connectorEncryptionKeys }}
      optional: true
- name: CONNECTOR_ENCRYPTION_ACTIVE_KID
  valueFrom:
    secretKeyRef:
      name: {{ $secretName }}
      key: {{ $keys.connectorEncryptionActiveKid }}
      optional: true
- name: JWT_SIGNING_KEYS
  valueFrom:
    secretKeyRef:
      name: {{ $secretName }}
      key: {{ $keys.jwtSigningKeys }}
      optional: {{ ne .Values.app.env "production" }}
- name: JWT_ACTIVE_KID
  valueFrom:
    secretKeyRef:
      name: {{ $secretName }}
      key: {{ $keys.jwtActiveKid }}
      optional: true
- name: JWT_SIGNING_KEY
  valueFrom:
    secretKeyRef:
      name: {{ $secretName }}
      key: {{ $keys.jwtSigningKey }}
      optional: true
- name: API_KEY_PEPPER
  valueFrom:
    secretKeyRef:
      name: {{ $secretName }}
      key: {{ $keys.apiKeyPepper }}
      optional: {{ ne .Values.app.env "production" }}
{{- if .Values.app.tablehouse.enabled }}
- name: TABLEHOUSE_AUTH_TOKEN
  valueFrom:
    secretKeyRef:
      name: {{ $secretName }}
      key: {{ $keys.tablehouseAuthToken }}
      optional: {{ ne .Values.app.env "production" }}
{{- end }}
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
- name: AUDIT_HMAC_VERIFY_KEYS
  valueFrom:
    secretKeyRef:
      name: {{ $secretName }}
      key: {{ $keys.auditHmacVerifyKeys }}
      optional: true
- name: CRYPTO_SM2_PRIVATE_KEY
  valueFrom:
    secretKeyRef:
      name: {{ $secretName }}
      key: {{ $keys.cryptoSm2PrivateKey }}
      optional: true
- name: CRYPTO_SM2_PREVIOUS_KEYS
  valueFrom:
    secretKeyRef:
      name: {{ $secretName }}
      key: {{ $keys.cryptoSm2PreviousKeys }}
      optional: true
- name: OPENSEARCH_PASSWORD
  valueFrom:
    secretKeyRef:
      name: {{ $secretName }}
      key: {{ $keys.opensearchPassword }}
      optional: true
- name: OPENSEARCH_API_KEY
  valueFrom:
    secretKeyRef:
      name: {{ $secretName }}
      key: {{ $keys.opensearchApiKey }}
      optional: true
- name: EXTERNAL_PARSER_API_KEY
  valueFrom:
    secretKeyRef:
      name: {{ $secretName }}
      key: {{ $keys.externalParserApiKey }}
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
