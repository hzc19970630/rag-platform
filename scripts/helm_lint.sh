#!/usr/bin/env bash
# Validates the B2 Kubernetes Helm chart:
#   1. helm lint --strict across prod, air-gapped, and bundled-deps profiles
#   2. kubeconform -strict schema validation across all rendered manifests
#   3. Security & fail-fast invariant checks (zero docreader egress & secrets,
#      least-privilege tablehouse secrets, production existingSecret/enforce gates,
#      Downward API METRICS_ADDR/WORKER_HEALTH_ADDR, SSE Ingress annotations)
set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$root_dir"

CHART_DIR="deploy/helm/rag-platform"
HELM_IMAGE="${HELM_IMAGE:-alpine/helm:3.17.3@sha256:d899e6316789fec04ee95300a18e454b7942539cbb3d89bde3e0655d6ca2e895}"
KUBECONFORM_IMAGE="${KUBECONFORM_IMAGE:-ghcr.io/yannh/kubeconform:v0.6.7-alpine@sha256:824e0c248809e4b2da2a768b16b107cf17ada88a89ec6aa6050e566ba93ebbc6}"

run_helm() {
  if command -v helm >/dev/null 2>&1; then
    helm "$@"
  else
    docker run --rm -v "${root_dir}:/work" -w /work "${HELM_IMAGE}" "$@"
  fi
}

run_kubeconform() {
  if command -v kubeconform >/dev/null 2>&1; then
    kubeconform -strict -ignore-missing-schemas -summary
  else
    docker run --rm -i "${KUBECONFORM_IMAGE}" -strict -ignore-missing-schemas -summary
  fi
}

tmp_dir="$(mktemp -d)"
trap 'rm -rf "$tmp_dir"' EXIT

echo "== 1. helm lint --strict (prod, airgap, bundled profiles)"
run_helm lint --strict "${CHART_DIR}" -f "${CHART_DIR}/values-prod.yaml"
run_helm lint --strict "${CHART_DIR}" -f "${CHART_DIR}/values-airgap.yaml"
run_helm lint --strict "${CHART_DIR}" \
  --set app.env=development \
  --set app.tenantRlsMode=shadow \
  --set bundledDependencies.enabled=true \
  --set secrets.create=true \
  --set web.enabled=true

echo "== 2. helm template + kubeconform -strict schema validation"
run_helm template rag-prod "${CHART_DIR}" -f "${CHART_DIR}/values-prod.yaml" --include-crds > "${tmp_dir}/prod.yaml"
run_kubeconform < "${tmp_dir}/prod.yaml"

run_helm template rag-airgap "${CHART_DIR}" -f "${CHART_DIR}/values-airgap.yaml" > "${tmp_dir}/airgap.yaml"
run_kubeconform < "${tmp_dir}/airgap.yaml"

run_helm template rag-bundled "${CHART_DIR}" \
  --set app.env=development \
  --set app.tenantRlsMode=enforce \
  --set bundledDependencies.enabled=true \
  --set secrets.create=true \
  --set web.enabled=true > "${tmp_dir}/bundled.yaml"
run_kubeconform < "${tmp_dir}/bundled.yaml"

run_helm template rag-inline-secret "${CHART_DIR}" \
  --set app.env=development \
  --set app.tenantRlsMode=enforce \
  --set bundledDependencies.enabled=false \
  --set app.redis.addr=valkey:6379 \
  --set app.s3.endpoint=minio:9000 \
  --set secrets.create=true \
  --set hooks.seed.enabled=true > "${tmp_dir}/inline-secret.yaml"
run_kubeconform < "${tmp_dir}/inline-secret.yaml"

run_helm template rag-bundled-noseed "${CHART_DIR}" \
  --set app.env=development \
  --set app.tenantRlsMode=enforce \
  --set bundledDependencies.enabled=true \
  --set secrets.create=true \
  --set hooks.seed.enabled=false > "${tmp_dir}/bundled-noseed.yaml"
run_kubeconform < "${tmp_dir}/bundled-noseed.yaml"

echo "== 3. negative fail-fast guards (production must fail without existingSecret or enforce RLS)"
if run_helm template rag-bad-secret "${CHART_DIR}" >/dev/null 2>&1; then
  echo "ERROR: production render without secrets.existingSecret must fail" >&2
  exit 1
fi
if run_helm template rag-bad-rls "${CHART_DIR}" -f "${CHART_DIR}/values-prod.yaml" --set app.tenantRlsMode=shadow >/dev/null 2>&1; then
  echo "ERROR: production render with tenantRlsMode=shadow must fail" >&2
  exit 1
fi
if run_helm template rag-bad-bundled "${CHART_DIR}" -f "${CHART_DIR}/values-prod.yaml" --set bundledDependencies.enabled=true >/dev/null 2>&1; then
  echo "ERROR: production render with bundledDependencies.enabled=true must fail" >&2
  exit 1
fi
echo "Fail-fast negative checks passed"

echo "== 4. security & contract invariants on rendered manifests"
PYTHON_BIN="${PYTHON_BIN:-python3}"
if ! command -v "${PYTHON_BIN}" >/dev/null 2>&1 || ! "${PYTHON_BIN}" -c 'import sys' >/dev/null 2>&1; then
  PYTHON_BIN="python"
fi
py_tmp_dir="${tmp_dir}"
if command -v cygpath >/dev/null 2>&1; then
  py_tmp_dir="$(cygpath -m "${tmp_dir}")"
fi
"${PYTHON_BIN}" - "${py_tmp_dir}/prod.yaml" "${py_tmp_dir}/airgap.yaml" "${py_tmp_dir}/bundled.yaml" "${py_tmp_dir}/inline-secret.yaml" "${py_tmp_dir}/bundled-noseed.yaml" <<'PY'
import re, sys

prod_raw = open(sys.argv[1], encoding="utf-8").read()
airgap_raw = open(sys.argv[2], encoding="utf-8").read()
bundled_raw = open(sys.argv[3], encoding="utf-8").read()
inline_secret_raw = open(sys.argv[4], encoding="utf-8").read()
bundled_noseed_raw = open(sys.argv[5], encoding="utf-8").read()

docs = [d.strip() for d in re.split(r"(?m)^---\s*$", prod_raw) if d.strip()]

def find_doc(kind, name_suffix):
    for d in docs:
        if re.search(rf"(?m)^kind:\s*{re.escape(kind)}\s*$", d) and re.search(rf"(?m)^\s*name:\s*\S*{re.escape(name_suffix)}\s*$", d):
            return d
    raise AssertionError(f"missing {kind} ending with {name_suffix}")

# 1) docreader Deployment: zero secretKeyRef, readOnlyRootFilesystem, non-root, drop ALL, preStop, headless Service
docreader_dep = find_doc("Deployment", "-docreader")
assert "secretKeyRef" not in docreader_dep, "docreader must NOT mount any Secret env vars"
assert "readOnlyRootFilesystem: true" in docreader_dep
assert "runAsNonRoot: true" in docreader_dep
assert "- ALL" in docreader_dep
assert "mountPath: /spool" in docreader_dep
assert "preStop:" in docreader_dep, "docreader must configure lifecycle.preStop"
assert "podAntiAffinity:" in docreader_dep, "prod docreader must configure podAntiAffinity"

docreader_headless = find_doc("Service", "-docreader-headless")
assert "clusterIP: None" in docreader_headless, f"docreader-headless must be a headless Service\n{docreader_headless}"

# 2) docreader NetworkPolicy: strict zero egress; api/worker/tablehouse block IPv4/IPv6 IMDS + ECS; worker allows health port
docreader_np = find_doc("NetworkPolicy", "-docreader")
assert re.search(r"(?m)^\s*egress:\s*\[\]\s*$", docreader_np), f"docreader NetworkPolicy must enforce egress: []\n{docreader_np}"
for comp in ("-api", "-worker", "-tablehouse"):
    np_doc = find_doc("NetworkPolicy", comp)
    for blocked_cidr in ("169.254.169.254/32", "169.254.170.2/32", "100.100.100.200/32", "fd00:ec2::254/128"):
        assert blocked_cidr in np_doc, f"{comp} NetworkPolicy must exclude metadata CIDR {blocked_cidr}\n{np_doc}"
worker_np = find_doc("NetworkPolicy", "-worker")
assert re.search(r"(?m)^\s*port:\s*8081\s*$", worker_np), f"worker NetworkPolicy must allow worker health port 8081\n{worker_np}"

# 2b) ConfigMap wires Pillar B search backend, Pillar C external parser, headless docreader gRPC, and tuning settings
cm = find_doc("ConfigMap", "-config")
for key in (
    "SEARCH_BACKEND:",
    "EXTERNAL_PARSER_PROVIDER:",
    "AUDIT_CHAIN_ALLOW_UNKEYED_LEGACY:",
    "KMS_VAULT_ALLOWED_KEYS:",
    "CHUNK_SIZE:",
    "UPLOAD_PART_SIZE_MB:",
    "LDAP_USER_FILTER:",
    "EMBEDDING_BATCH_SIZE:",
    "CHAT_TIMEOUT_SECONDS:",
    "CHAT_MAX_TOKENS:",
    "MIGRATE_LOCK_TIMEOUT_SECONDS:",
):
    assert key in cm, f"ConfigMap missing {key}"
assert "dns:///rag-prod-rag-platform-docreader-headless:50051" in cm, f"ConfigMap must use headless dns:/// docreader target\n{cm}"
assert 'MCP_REMOTE_STATELESS: "true"' in cm, "ConfigMap must default MCP_REMOTE_STATELESS=true for multi-replica HA"

# 3) tablehouse Deployment: least-privilege S3 secrets only, preStop, /readyz readinessProbe, podAntiAffinity
tablehouse_dep = find_doc("Deployment", "-tablehouse")
assert "S3_ACCESS_KEY" in tablehouse_dep and "S3_SECRET_KEY" in tablehouse_dep
assert "DATABASE_URL" not in tablehouse_dep and "JWT_SIGNING_KEY" not in tablehouse_dep
assert "preStop:" in tablehouse_dep, "tablehouse must configure lifecycle.preStop"
assert "path: /readyz" in tablehouse_dep, "tablehouse readinessProbe must check /readyz"
assert "podAntiAffinity:" in tablehouse_dep, "prod tablehouse must configure podAntiAffinity"

# 4) api & worker Downward API POD_IP + METRICS_ADDR + WORKER_HEALTH_ADDR + preStop + podAntiAffinity
api_dep = find_doc("Deployment", "-api")
assert "fieldPath: status.podIP" in api_dep
assert '$(POD_IP):9091' in api_dep
assert "path: /readyz" in api_dep and "path: /healthz" in api_dep
assert "preStop:" in api_dep
assert "podAntiAffinity:" in api_dep, "prod api must configure podAntiAffinity"

worker_dep = find_doc("Deployment", "-worker")
assert "fieldPath: status.podIP" in worker_dep
assert '$(POD_IP):8081' in worker_dep
assert '$(POD_IP):9091' in worker_dep
assert "path: /readyz" in worker_dep and "path: /healthz" in worker_dep
assert "podAntiAffinity:" in worker_dep, "prod worker must configure podAntiAffinity"

# 5) migrate hook binds dedicated pre-install hook ServiceAccount (avoiding missing-SA install deadlock),
#    passes SEARCH_BACKEND & MIGRATE_LOCK_TIMEOUT_SECONDS, PDBs, HPAs, Ingress SSE annotations, monitoring CRDs
hook_sa = find_doc("ServiceAccount", "-hook")
assert '"pre-install,pre-upgrade"' in hook_sa and '"-20"' in hook_sa, f"hook ServiceAccount missing pre-install hook weight -20\n{hook_sa}"
assert "automountServiceAccountToken: false" in hook_sa
migrate_job = find_doc("Job", "-migrate")
assert '"pre-install,pre-upgrade"' in migrate_job
assert '"-10"' in migrate_job
assert "serviceAccountName: rag-prod-rag-platform-hook" in migrate_job, f"prod migrate Job must bind hook ServiceAccount\n{migrate_job}"
assert "name: SEARCH_BACKEND" in migrate_job, "migrate Job must pass SEARCH_BACKEND"
assert "name: MIGRATE_LOCK_TIMEOUT_SECONDS" in migrate_job, "migrate Job must pass MIGRATE_LOCK_TIMEOUT_SECONDS"
assert "wait-db-migrate" not in api_dep and "wait-db-migrate" not in worker_dep, "prod profile should use pre-install migrate Job, not initContainer"

for comp in ("-api", "-worker", "-docreader", "-tablehouse"):
    find_doc("PodDisruptionBudget", comp)
    find_doc("HorizontalPodAutoscaler", comp)

ingress = find_doc("Ingress", "rag-prod-rag-platform")
assert re.search(r'''proxy-buffering:\s*["']off["']''', ingress), ingress
assert re.search(r'''proxy-body-size:\s*["']?256m["']?''', ingress), ingress

find_doc("ServiceMonitor", "rag-prod-rag-platform")
find_doc("PrometheusRule", "rag-prod-rag-platform")

# 6) Airgap profile enforces private registry & offline-only OCR
assert "registry.intranet.local/rag-platform/api:" in airgap_raw
assert 'OCR_OFFLINE_MODE: "only"' in airgap_raw

# 7) Bundled profile uses digest-pinned valkey (never redis), init-migrate-seed, and default MCP_REMOTE_STATELESS=true
assert "valkey/valkey:8.1-alpine@sha256:" in bundled_raw
assert "wait-db-migrate" in bundled_raw
assert 'MCP_REMOTE_STATELESS: "true"' in bundled_raw, "default values.yaml must set app.mcp.remoteStateless=true"

# 8) Non-bundled secrets.create=true uses post-install,pre-upgrade on BOTH migrate and seed Jobs
#    and attaches wait-db-migrate initContainers so api/worker never race ahead of schema creation.
inline_docs = [d.strip() for d in re.split(r"(?m)^---\s*$", inline_secret_raw) if d.strip()]
inline_migrate = [d for d in inline_docs if re.search(r"(?m)^kind:\s*Job\s*$", d) and "-migrate" in d]
assert inline_migrate and '"post-install,pre-upgrade"' in inline_migrate[0], (
    f"non-bundled secrets.create=true migrate Job must use post-install,pre-upgrade\n{inline_migrate}"
)
inline_seed = [d for d in inline_docs if re.search(r"(?m)^kind:\s*Job\s*$", d) and "-seed" in d]
assert inline_seed and '"post-install,pre-upgrade"' in inline_seed[0], (
    f"non-bundled secrets.create=true seed Job must use post-install,pre-upgrade\n{inline_seed}"
)
inline_api = [d for d in inline_docs if re.search(r"(?m)^kind:\s*Deployment\s*$", d) and "-api" in d]
inline_worker = [d for d in inline_docs if re.search(r"(?m)^kind:\s*Deployment\s*$", d) and "-worker" in d]
assert inline_api and "wait-db-migrate" in inline_api[0], "inline-secret api Deployment must run wait-db-migrate initContainer"
assert inline_worker and "wait-db-migrate" in inline_worker[0], "inline-secret worker Deployment must run wait-db-migrate initContainer"

# 9) Bundled profile respects hooks.seed.enabled=false in wait-db-migrate initContainer
assert "wait-db-migrate" in bundled_noseed_raw and "/usr/local/bin/migrate" in bundled_noseed_raw
assert "/usr/local/bin/seed" not in bundled_noseed_raw, "hooks.seed.enabled=false must NOT invoke /usr/local/bin/seed in initContainer"
print("All Helm security & contract invariants verified")
PY

echo "Helm chart lint and schema validation passed."
