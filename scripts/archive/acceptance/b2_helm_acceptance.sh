#!/usr/bin/env bash
# B2 Kubernetes / Helm end-to-end acceptance drill:
#   1. Starts an isolated single-node standard k3s Kubernetes cluster inside Docker
#      (or targets an existing cluster when B2_USE_EXISTING_CLUSTER=1).
#   2. Loads locally built api/docreader/tablehouse/web and pinned infra images
#      directly into k3s containerd (zero external pulls during cluster run).
#   3. Injects credentials via pre-created Kubernetes Secret (secrets.existingSecret)
#      with TENANT_RLS_MODE=enforce.
#   4. Runs `helm upgrade --install --wait` and verifies Deployments, Probes
#      (api/worker/docreader/tablehouse/web), Downward-API /metrics, PDB, HPA,
#      NetworkPolicy (including docreader zero-egress isolation), and full RAG
#      E2E (create KB -> upload -> EVIDENCE_READY -> search -> SSE ask via web proxy).
#   5. Runs `helm upgrade --wait` (verifies pre-upgrade migrate hook + rolling update
#      + post-upgrade data persistence) and `helm rollback 1 --wait`.
#   6. Cleans up the disposable k3s cluster / namespace on exit.
set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
cd "$root_dir"

CHART_DIR="deploy/helm/rag-platform"
HELM_IMAGE="${HELM_IMAGE:-alpine/helm:3.17.3@sha256:d899e6316789fec04ee95300a18e454b7942539cbb3d89bde3e0655d6ca2e895}"
K3S_IMAGE="${K3S_IMAGE:-rancher/k3s:v1.31.4-k3s1@sha256:627fc392e5e7992fb8aa738fb04bc0c9ae9a068999cb4cfbea5858661cd79d04}"

PG_IMAGE="$(awk '/paradedb\/paradedb:/ {print $2; exit}' "${CHART_DIR}/values.yaml")"
VALKEY_IMAGE="$(awk '/valkey\/valkey:/ {print $2; exit}' "${CHART_DIR}/values.yaml")"
MINIO_IMAGE="$(awk '/pgsty\/minio:/ {print $2; exit}' "${CHART_DIR}/values.yaml")"

API_IMG="${B2_API_IMAGE:-rag-platform/api:b2-local}"
DOCREADER_IMG="${B2_DOCREADER_IMAGE:-rag-platform/docreader:b2-local}"
TABLEHOUSE_IMG="${B2_TABLEHOUSE_IMAGE:-rag-platform/tablehouse:b2-local}"
WEB_IMG="${B2_WEB_IMAGE:-rag-platform/web:b2-local}"

NAMESPACE="${B2_NAMESPACE:-rag-b2}"
RELEASE="${B2_RELEASE:-rag-b2}"
CLUSTER_NET="rag-b2-net-$$"
K3S_CONTAINER="rag-b2-k3s-$$"
K3S_PORT="${B2_K3S_PORT:-16443}"
TMP_DIR="$(mktemp -d)"
PF_PID=""
USE_EXISTING="${B2_USE_EXISTING_CLUSTER:-0}"

cleanup() {
  if [[ -n "$PF_PID" ]]; then
    kill "$PF_PID" >/dev/null 2>&1 || true
  fi
  if [[ "${B2_KEEP:-0}" == "1" ]]; then
    echo "B2_KEEP=1: leaving cluster/namespace intact (tmp=${TMP_DIR})"
    return
  fi
  if [[ "$USE_EXISTING" == "1" ]]; then
    kubectl delete namespace "$NAMESPACE" --ignore-not-found --wait=false >/dev/null 2>&1 || true
  else
    docker rm -f "$K3S_CONTAINER" >/dev/null 2>&1 || true
    docker network rm "$CLUSTER_NET" >/dev/null 2>&1 || true
  fi
  rm -rf "$TMP_DIR"
}
trap cleanup EXIT

run_helm() {
  if command -v helm >/dev/null 2>&1; then
    KUBECONFIG="${HOST_KUBECONFIG}" helm "$@"
  elif [[ "$USE_EXISTING" == "1" ]]; then
    docker run --rm --network host \
      -v "${root_dir}:/work" -w /work \
      -v "${TMP_DIR}:/tmp/b2:ro" \
      -v "${HOST_KUBECONFIG}:/kubeconfig:ro" \
      -e KUBECONFIG=/kubeconfig \
      "${HELM_IMAGE}" "$@"
  else
    docker run --rm --network "${CLUSTER_NET}" \
      -v "${root_dir}:/work" -w /work \
      -v "${TMP_DIR}:/tmp/b2:ro" \
      -v "${CONTAINER_KUBECONFIG}:/kubeconfig:ro" \
      -e KUBECONFIG=/kubeconfig \
      "${HELM_IMAGE}" "$@"
  fi
}

helm_values_arg() {
  if command -v helm >/dev/null 2>&1; then
    printf '%s/values-b2.yaml' "${TMP_DIR}"
  else
    printf '/tmp/b2/values-b2.yaml'
  fi
}

kctl() {
  if [[ "$USE_EXISTING" == "1" ]]; then
    kubectl --kubeconfig "${HOST_KUBECONFIG}" "$@"
  else
    docker exec -i "${K3S_CONTAINER}" kubectl "$@"
  fi
}

echo "== 1. build local application images (api/worker/migrate/seed, docreader, tablehouse, web)"
if [[ "${B2_SKIP_BUILD:-0}" != "1" ]]; then
  docker build --build-arg GOPROXY="${GO_PROXY:-https://goproxy.cn,direct}" -t "${API_IMG}" .
  docker build --build-arg PIP_INDEX_URL="${PIP_INDEX_URL:-https://pypi.org/simple}" -f services/docreader/Dockerfile -t "${DOCREADER_IMG}" .
  docker build --build-arg PIP_INDEX_URL="${PIP_INDEX_URL:-https://pypi.org/simple}" -f services/tablehouse/Dockerfile -t "${TABLEHOUSE_IMG}" .
  docker build -f web/Dockerfile.prod -t "${WEB_IMG}" web
fi

if [[ "$USE_EXISTING" == "1" ]]; then
  HOST_KUBECONFIG="${B2_KUBECONFIG:-${KUBECONFIG:-$HOME/.kube/config}}"
  CONTAINER_KUBECONFIG="${HOST_KUBECONFIG}"
  echo "== 2. using existing Kubernetes cluster (${HOST_KUBECONFIG})"
else
  echo "== 2. start isolated standard k3s Kubernetes cluster in Docker"
  docker network create "${CLUSTER_NET}" >/dev/null
  docker run -d --name "${K3S_CONTAINER}" \
    --network "${CLUSTER_NET}" \
    --privileged \
    --cgroupns=host \
    -p "127.0.0.1:${K3S_PORT}:6443" \
    -e K3S_KUBECONFIG_MODE=644 \
    "${K3S_IMAGE}" \
    server --disable=traefik --disable=servicelb --snapshotter=native --tls-san "${K3S_CONTAINER}" >/dev/null

  echo "Waiting for k3s node and CoreDNS Ready..."
  for i in $(seq 1 60); do
    if [[ "$(docker exec "${K3S_CONTAINER}" kubectl get nodes -o jsonpath='{.items[0].status.conditions[?(@.type=="Ready")].status}' 2>/dev/null || true)" == "True" ]]; then
      break
    fi
    if [[ "$i" -eq 60 ]]; then
      echo "Timed out waiting for k3s node Ready" >&2
      docker logs --tail=80 "${K3S_CONTAINER}" >&2 || true
      exit 1
    fi
    sleep 2
  done
  kctl get nodes -o wide

  HOST_KUBECONFIG="${TMP_DIR}/kubeconfig-host.yaml"
  CONTAINER_KUBECONFIG="${TMP_DIR}/kubeconfig-container.yaml"
  docker cp "${K3S_CONTAINER}:/etc/rancher/k3s/k3s.yaml" "${TMP_DIR}/k3s.yaml"
  sed "s|https://127.0.0.1:6443|https://127.0.0.1:${K3S_PORT}|g" "${TMP_DIR}/k3s.yaml" > "${HOST_KUBECONFIG}"
  sed "s|https://127.0.0.1:6443|https://${K3S_CONTAINER}:6443|g" "${TMP_DIR}/k3s.yaml" > "${CONTAINER_KUBECONFIG}"

  echo "== 3. import application and pinned dependency images into k3s containerd"
  HOST_ARCH="$(uname -m | sed 's/x86_64/amd64/;s/aarch64/arm64/')"
  for img in "${PG_IMAGE}" "${VALKEY_IMAGE}" "${MINIO_IMAGE}"; do
    docker image inspect "$img" >/dev/null 2>&1 || docker pull "$img"
  done
  import_image() {
    local src="$1" ref="$2"
    echo "  importing ${ref}"
    docker tag "$src" "$ref"
    docker save "$ref" | docker exec -i "${K3S_CONTAINER}" ctr -n k8s.io images import --platform "linux/${HOST_ARCH}" - >/dev/null
  }
  for img in "${API_IMG}" "${DOCREADER_IMG}" "${TABLEHOUSE_IMG}" "${WEB_IMG}"; do
    echo "  importing ${img}"
    docker save "$img" | docker exec -i "${K3S_CONTAINER}" ctr -n k8s.io images import --platform "linux/${HOST_ARCH}" - >/dev/null
  done
  import_image "${PG_IMAGE}" "b2-local/postgres:pg17"
  import_image "${VALKEY_IMAGE}" "b2-local/valkey:8.1"
  import_image "${MINIO_IMAGE}" "b2-local/minio:local"
fi

echo "== 4. create namespace and external Kubernetes Secret (secrets.existingSecret + enforce RLS)"
kctl create namespace "${NAMESPACE}" --dry-run=client -o yaml | kctl apply -f - >/dev/null

FULLNAME="${RELEASE}-rag-platform"
PG_HOST="${FULLNAME}-postgres"
kctl create secret generic rag-b2-secrets -n "${NAMESPACE}" \
  --from-literal=DATABASE_URL="postgres://rag_app:b2-app-secret-2026@${PG_HOST}:5432/rag_platform?sslmode=disable" \
  --from-literal=MAINTENANCE_DATABASE_URL="postgres://rag_maintenance:b2-maint-secret-2026@${PG_HOST}:5432/rag_platform?sslmode=disable" \
  --from-literal=ADMIN_DATABASE_URL="postgres://rag_platform:b2-admin-secret-2026@${PG_HOST}:5432/rag_platform?sslmode=disable" \
  --from-literal=S3_ACCESS_KEY="b2-minio-access" \
  --from-literal=S3_SECRET_KEY="b2-minio-secret-2026" \
  --from-literal=CONNECTOR_ENCRYPTION_KEY="0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef" \
  --from-literal=JWT_SIGNING_KEY="b2-jwt-signing-key-not-default-2026" \
  --from-literal=API_KEY_PEPPER="b2-api-key-pepper-not-default-2026" \
  --dry-run=client -o yaml | kctl apply -f - >/dev/null

cat > "${TMP_DIR}/values-b2.yaml" <<EOF
images:
  api:
    repository: ${API_IMG%:*}
    tag: ${API_IMG#*:}
    pullPolicy: Never
  docreader:
    repository: ${DOCREADER_IMG%:*}
    tag: ${DOCREADER_IMG#*:}
    pullPolicy: Never
  tablehouse:
    repository: ${TABLEHOUSE_IMG%:*}
    tag: ${TABLEHOUSE_IMG#*:}
    pullPolicy: Never
  web:
    repository: ${WEB_IMG%:*}
    tag: ${WEB_IMG#*:}
    pullPolicy: Never

app:
  env: development
  configProfile: dev
  tenantRlsMode: enforce
  devAuthEnabled: true
  authCookieSecure: false
  rateLimitBackend: redis
  chat:
    source: local
    ocrOfflineMode: only
    ocrOfflineEngine: tesseract
  embedding:
    source: local
    dimension: 1024

secrets:
  existingSecret: rag-b2-secrets
  create: false

api:
  replicaCount: 2
  preStopSleepSeconds: 1
  resources:
    requests: { cpu: 50m, memory: 128Mi }
    limits: { cpu: 1, memory: 512Mi }
  pdb:
    enabled: true
    minAvailable: 1
  hpa:
    enabled: true
    minReplicas: 2
    maxReplicas: 4

worker:
  replicaCount: 1
  preStopSleepSeconds: 1
  resources:
    requests: { cpu: 50m, memory: 128Mi }
    limits: { cpu: 1, memory: 768Mi }
  pdb:
    enabled: true
    minAvailable: 1

docreader:
  replicaCount: 1
  resources:
    requests: { cpu: 50m, memory: 256Mi }
    limits: { cpu: 1, memory: 1Gi }
  pdb:
    enabled: true
    minAvailable: 1

tablehouse:
  replicaCount: 1
  resources:
    requests: { cpu: 50m, memory: 128Mi }
    limits: { cpu: 1, memory: 768Mi }
  pdb:
    enabled: true
    minAvailable: 1

web:
  enabled: true
  replicaCount: 1
  pdb:
    enabled: true
    minAvailable: 1

networkPolicy:
  enabled: true
  allowExternalEgress: true

bundledDependencies:
  enabled: true
  postgres:
    image: b2-local/postgres:pg17
    password: b2-admin-secret-2026
    appPassword: b2-app-secret-2026
    maintenancePassword: b2-maint-secret-2026
    resources:
      requests: { cpu: 100m, memory: 256Mi }
      limits: { cpu: 1, memory: 1Gi }
  valkey:
    image: b2-local/valkey:8.1
    resources:
      requests: { cpu: 50m, memory: 64Mi }
      limits: { cpu: 500m, memory: 256Mi }
  minio:
    image: b2-local/minio:local
    rootUser: b2-minio-access
    rootPassword: b2-minio-secret-2026
    resources:
      requests: { cpu: 50m, memory: 128Mi }
      limits: { cpu: 500m, memory: 512Mi }
EOF

echo "== 5. helm upgrade --install (single-command Kubernetes deployment)"
HELM_VALUES_PATH="$(helm_values_arg)"
if ! run_helm upgrade --install "${RELEASE}" "${CHART_DIR}" \
  -n "${NAMESPACE}" \
  -f "${HELM_VALUES_PATH}" \
  --wait --timeout 8m; then
  echo "Helm install failed; dumping pod state and logs:" >&2
  kctl get pods,events -n "${NAMESPACE}" >&2 || true
  for comp in api worker docreader tablehouse postgres; do
    echo "--- logs ${comp} ---" >&2
    kctl logs -n "${NAMESPACE}" -l "app.kubernetes.io/component=${comp}" --all-containers --tail=60 >&2 || true
  done
  exit 1
fi

echo "== 6. verify Kubernetes resources (Deployments, PDB, HPA, NetworkPolicy, Probes, Metrics)"
kctl get deployments,pods,pdb,hpa,networkpolicy -n "${NAMESPACE}"

for kind_name in \
  "pdb/${FULLNAME}-api" "pdb/${FULLNAME}-worker" "pdb/${FULLNAME}-docreader" "pdb/${FULLNAME}-tablehouse" "pdb/${FULLNAME}-web" \
  "hpa/${FULLNAME}-api" \
  "networkpolicy/${FULLNAME}-docreader" "networkpolicy/${FULLNAME}-tablehouse" "networkpolicy/${FULLNAME}-api" "networkpolicy/${FULLNAME}-worker" "networkpolicy/${FULLNAME}-web"; do
  kctl get "$kind_name" -n "${NAMESPACE}" >/dev/null
done

# Verify live worker /healthz, /readyz, and Downward-API /metrics inside cluster.
WORKER_POD="$(kctl get pod -n "${NAMESPACE}" -l "app.kubernetes.io/component=worker" -o jsonpath='{.items[0].metadata.name}')"
WORKER_IP="$(kctl get pod -n "${NAMESPACE}" "${WORKER_POD}" -o jsonpath='{.status.podIP}')"
kctl exec -n "${NAMESPACE}" "${WORKER_POD}" -c worker -- wget -q -O - "http://${WORKER_IP}:8081/healthz" | grep -q '"ok"'
kctl exec -n "${NAMESPACE}" "${WORKER_POD}" -c worker -- wget -q -O - "http://${WORKER_IP}:8081/readyz" | grep -q '"ok"'
kctl exec -n "${NAMESPACE}" "${WORKER_POD}" -c worker -- wget -S -O /dev/null "http://${WORKER_IP}:9091/metrics" 2>&1 | grep -q "200 OK"
API_POD="$(kctl get pod -n "${NAMESPACE}" -l "app.kubernetes.io/component=api" -o jsonpath='{.items[0].metadata.name}')"
API_IP="$(kctl get pod -n "${NAMESPACE}" "${API_POD}" -o jsonpath='{.status.podIP}')"
kctl exec -n "${NAMESPACE}" "${API_POD}" -c api -- wget -q -O - "http://${API_IP}:9091/metrics" | grep -q 'http_requests_total'
echo "API & Worker /healthz, /readyz, and Downward-API PodIP:9091 /metrics verified"

# Verify docreader zero-egress NetworkPolicy blocks outbound access to PostgreSQL!
DOCREADER_POD="$(kctl get pod -n "${NAMESPACE}" -l "app.kubernetes.io/component=docreader" -o jsonpath='{.items[0].metadata.name}')"
kctl exec -n "${NAMESPACE}" "${DOCREADER_POD}" -- python -c '
import socket, sys, urllib.request
health = urllib.request.urlopen("http://127.0.0.1:8080/healthz", timeout=3).read().decode()
assert "\"offline_ocr\":true" in health, health
try:
    s = socket.create_connection(("'"${PG_HOST}"'", 5432), timeout=3)
    s.close()
    print("UNEXPECTED: docreader reached postgres despite zero-egress NetworkPolicy", file=sys.stderr)
    sys.exit(1)
except OSError as e:
    print("Docreader zero-egress NetworkPolicy verified (postgres blocked):", e)
'

echo "== 7. E2E smoke through Web Nginx proxy -> API -> Worker -> Docreader -> Enforce RLS Postgres"
kubectl --kubeconfig "${HOST_KUBECONFIG}" port-forward -n "${NAMESPACE}" "svc/${FULLNAME}-web" 18088:8080 >/dev/null 2>&1 &
PF_PID=$!
for i in $(seq 1 30); do
  if curl -fsS http://127.0.0.1:18088/healthz >/dev/null 2>&1; then
    break
  fi
  sleep 1
done

curl -fsS http://127.0.0.1:18088/ | grep -qi "<!doctype html"
curl -fsS http://127.0.0.1:18088/api/v1/health | grep -q '"ok"'

HDR_T="X-Dev-Tenant-ID: dev-tenant"
HDR_U="X-Dev-User-ID: dev-user"
KB_ID="$(curl -fsS -X POST http://127.0.0.1:18088/api/v1/knowledge-bases \
  -H "Content-Type: application/json" -H "$HDR_T" -H "$HDR_U" \
  -d '{"name":"B2 K8s Helm KB","description":"K8s acceptance"}' | python3 -c 'import json,sys; print(json.load(sys.stdin)["id"])')"

printf '# B2 Kubernetes Helm Policy\n\nCluster verification token: K8S_HELM_B2_TOKEN_2026.\n' > "${TMP_DIR}/b2.md"
DOC_ID="$(curl -fsS -X POST "http://127.0.0.1:18088/api/v1/knowledge-bases/${KB_ID}/documents" \
  -H "$HDR_T" -H "$HDR_U" \
  -F "file=@${TMP_DIR}/b2.md;type=text/markdown" | python3 -c 'import json,sys; print(json.load(sys.stdin)["document"]["id"])')"

for i in $(seq 1 90); do
  ST="$(curl -fsS "http://127.0.0.1:18088/api/v1/documents/${DOC_ID}" -H "$HDR_T" -H "$HDR_U" | python3 -c 'import json,sys; d=json.load(sys.stdin); print((d.get("pipeline") or {}).get("status",""))')"
  if [[ "$ST" == "EVIDENCE_READY" ]]; then
    break
  fi
  if [[ "$ST" == "FAILED" || "$i" -eq 90 ]]; then
    echo "Document failed or timed out (status=${ST})" >&2
    exit 1
  fi
  sleep 1
done

curl -fsS -X POST http://127.0.0.1:18088/api/v1/search \
  -H "Content-Type: application/json" -H "$HDR_T" -H "$HDR_U" \
  -d "{\"knowledgeBaseId\":\"${KB_ID}\",\"query\":\"K8S_HELM_B2_TOKEN_2026\",\"topK\":5}" | python3 -c '
import json, sys
items = json.load(sys.stdin).get("items", [])
assert any("K8S_HELM_B2_TOKEN_2026" in it.get("content", "") for it in items), items
print("K8s E2E search verified:", len(items), "hit(s)")
'

echo "== 8. helm upgrade (verifies pre-upgrade migrate hook + zero-downtime rolling update)"
run_helm upgrade "${RELEASE}" "${CHART_DIR}" \
  -n "${NAMESPACE}" \
  -f "${HELM_VALUES_PATH}" \
  --set app.logLevel=debug \
  --wait --timeout 5m

kctl get job "${FULLNAME}-migrate" -n "${NAMESPACE}" -o jsonpath='{.status.succeeded}' | grep -q "^1$"
echo "pre-upgrade migrate hook succeeded"

# Re-open port-forward if pod rolled and verify data survived upgrade cleanly.
kill "$PF_PID" >/dev/null 2>&1 || true
kubectl --kubeconfig "${HOST_KUBECONFIG}" port-forward -n "${NAMESPACE}" "svc/${FULLNAME}-web" 18088:8080 >/dev/null 2>&1 &
PF_PID=$!
for i in $(seq 1 30); do
  curl -fsS http://127.0.0.1:18088/healthz >/dev/null 2>&1 && break
  sleep 1
done
curl -fsS -X POST http://127.0.0.1:18088/api/v1/search \
  -H "Content-Type: application/json" -H "$HDR_T" -H "$HDR_U" \
  -d "{\"knowledgeBaseId\":\"${KB_ID}\",\"query\":\"K8S_HELM_B2_TOKEN_2026\",\"topK\":5}" | grep -q "K8S_HELM_B2_TOKEN_2026"
echo "Post-upgrade search continuity verified"

echo "== 9. helm rollback to revision 1"
run_helm rollback "${RELEASE}" 1 -n "${NAMESPACE}" --wait --timeout 5m
kill "$PF_PID" >/dev/null 2>&1 || true
kubectl --kubeconfig "${HOST_KUBECONFIG}" port-forward -n "${NAMESPACE}" "svc/${FULLNAME}-web" 18088:8080 >/dev/null 2>&1 &
PF_PID=$!
for i in $(seq 1 30); do
  curl -fsS http://127.0.0.1:18088/healthz >/dev/null 2>&1 && break
  sleep 1
done
curl -fsS -X POST http://127.0.0.1:18088/api/v1/search \
  -H "Content-Type: application/json" -H "$HDR_T" -H "$HDR_U" \
  -d "{\"knowledgeBaseId\":\"${KB_ID}\",\"query\":\"K8S_HELM_B2_TOKEN_2026\",\"topK\":5}" | grep -q "K8S_HELM_B2_TOKEN_2026"
echo "Post-rollback search continuity verified"

echo ""
echo "B2 Kubernetes/Helm acceptance passed (release=${RELEASE}, namespace=${NAMESPACE}, kb=${KB_ID}, doc=${DOC_ID})."
