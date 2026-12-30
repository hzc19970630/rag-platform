#!/usr/bin/env bash
# B31 Chinese GM/T (SM2/SM3/SM4 + GM/T 0024 TLCP) & Xinchuang live acceptance
# against an isolated PostgreSQL + Valkey + MinIO + Docreader + Worker + API +
# Tengine/Tongsuo GM TLS gateway stack under CRYPTO_PROFILE=sm and
# TENANT_RLS_MODE=enforce.
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
cd "$repo_root"

if python3 --version >/dev/null 2>&1; then
  py="python3"
elif python --version >/dev/null 2>&1; then
  py="python"
else
  printf 'B31 acceptance failed: python3 or python is required\n' >&2
  exit 1
fi

go_image="${GO_IMAGE:-golang:1.26-alpine@sha256:4d2cf55d41880773be5cf6ad35fbdd53d3555d44e476a7892594482eac973bbe}"
go_proxy="${GO_PROXY:-https://goproxy.cn,direct}"
gm_tengine_image="${GM_TENGINE_IMAGE:-ghcr.io/alibaba/tengine:latest}"

project="rag-acc-b31-$$"
api_port="${B31_API_PORT:-18089}"
gm_tls_port="${B31_GM_TLS_PORT:-18449}"
base="http://127.0.0.1:${api_port}/api/v1"
tmp_dir=".tmp-b31-acc-$$"
mkdir -p "$tmp_dir/gm-certs" "$tmp_dir/bin"
override_file="$tmp_dir/b31-acc.compose.yml"

pg_user="${POSTGRES_USER:-rag_platform}"
pg_pass="${POSTGRES_PASSWORD:-change-me-local-only}"
pg_db="${POSTGRES_DB:-rag_platform}"
rls_app_pass="b31-app-pass"
rls_maint_pass="b31-maint-pass"
audit_hmac_key="b31-acceptance-hmac-sm3-secret-key-32b"
legacy_enc_key="0123456789abcdeffedcba98765432100123456789abcdeffedcba9876543210"
provider_secret_plain="sk-b31-provider-secret-must-never-leak-42"
doc_marker="B31_CONFIDENTIAL_SM4_PLAINTEXT_MARKER_987654"
multipart_marker="B31_MULTIPART_SM4_PLAINTEXT_MARKER_654321"

docreader_override=""
if docker image inspect docker-compose-docreader:latest >/dev/null 2>&1; then
  docreader_override="    image: docker-compose-docreader:latest"
fi
app_image_override=""
build_flag="--build"
if [[ -n "${B31_APP_IMAGE:-}" ]]; then
  app_image_override="    image: ${B31_APP_IMAGE}"
  build_flag=""
fi

step() { printf '\n== %s\n' "$*"; }
fail() { printf 'B31 acceptance failed: %s\n' "$*" >&2; exit 1; }

compose=(docker compose -p "$project" -f deploy/docker-compose/docker-compose.yml -f "$override_file")

cleanup() {
  local ec=$?
  if [[ "$ec" -ne 0 ]]; then
    "${compose[@]}" logs --tail=60 api worker gm-proxy >&2 || true
  fi
  "${compose[@]}" down -v --remove-orphans >/dev/null 2>&1 || true
  rm -rf "$tmp_dir"
}
trap cleanup EXIT

step "1. Verify GM/T 0002 / 0003 / 0004 standard vectors & zero-dep Python GM verifier"
"$py" -m unittest discover -s scripts -p "test_gm_verify.py" -v
docker run --rm -v "${repo_root}:/src" -w /src \
  -v rag-go-modcache:/go/pkg/mod -v rag-go-buildcache:/root/.cache/go-build \
  -e GOPROXY="$go_proxy" "$go_image" \
  go test -v ./internal/platform/cryptoagile/... ./internal/platform/secrets/... ./internal/platform/storage/... ./internal/platform/persistence/...

step "2. Generate ephemeral SM2 key pair & GM/T 0024 dual certificates"
# Generate SM2 key pair + legacy AES-GCM envelope for rotation verification via a tiny inline Go helper.
cat > "$tmp_dir/gen_keys.go" <<'GOEOF'
package main

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/hzc19970630/rag-platform/internal/platform/cryptoagile"
	"github.com/hzc19970630/rag-platform/internal/platform/secrets"
)

func main() {
	priv, privHex, pubHex, err := cryptoagile.GenerateSM2KeyPair()
	if err != nil {
		panic(err)
	}
	stdCipher, err := secrets.NewCipher(os.Args[1])
	if err != nil {
		panic(err)
	}
	legacyAES, err := stdCipher.Encrypt([]byte(os.Args[2]))
	if err != nil {
		panic(err)
	}
	out := map[string]string{
		"privHex":     privHex,
		"pubHex":      pubHex,
		"fingerprint": cryptoagile.PublicKeyFingerprint(&priv.PublicKey),
		"legacyAES":   legacyAES,
	}
	b, _ := json.Marshal(out)
	fmt.Println(string(b))
}
GOEOF
sm2_json="$(
  docker run --rm -v "${repo_root}:/src" -w /src \
    -v rag-go-modcache:/go/pkg/mod -v rag-go-buildcache:/root/.cache/go-build \
    -e GOPROXY="$go_proxy" "$go_image" \
    go run "./${tmp_dir}/gen_keys.go" "$legacy_enc_key" "$provider_secret_plain"
)"
sm2_priv_hex="$("$py" -c 'import json,sys; print(json.loads(sys.argv[1])["privHex"])' "$sm2_json")"
sm2_pub_hex="$("$py" -c 'import json,sys; print(json.loads(sys.argv[1])["pubHex"])' "$sm2_json")"
sm2_fingerprint="$("$py" -c 'import json,sys; print(json.loads(sys.argv[1])["fingerprint"])' "$sm2_json")"
legacy_aes_cipher="$("$py" -c 'import json,sys; print(json.loads(sys.argv[1])["legacyAES"])' "$sm2_json")"
rm -f "$tmp_dir/gen_keys.go"

./scripts/gen_gm_certs.sh "$tmp_dir/gm-certs" localhost

cat >"$override_file" <<YAML
services:
  postgres:
    ports: !reset []
  redis:
    ports: !reset []
  minio:
    ports: !reset []
  docreader:
${docreader_override}
    ports: !reset []
  tablehouse:
    ports: !reset []
  migrate:
${app_image_override}
    env_file: !override
      - path: ../../.env.example
        required: true
    environment:
      ADMIN_DATABASE_URL: postgres://${pg_user}:${pg_pass}@postgres:5432/${pg_db}?sslmode=disable
      TENANT_RLS_MODE: enforce
  seed:
${app_image_override}
    env_file: !override
      - path: ../../.env.example
        required: true
    environment:
      ADMIN_DATABASE_URL: postgres://${pg_user}:${pg_pass}@postgres:5432/${pg_db}?sslmode=disable
      TENANT_RLS_MODE: enforce
  api:
${app_image_override}
    env_file: !override
      - path: ../../.env.example
        required: true
    depends_on: !override
      postgres:
        condition: service_healthy
      redis:
        condition: service_healthy
      minio:
        condition: service_healthy
      docreader:
        condition: service_healthy
    ports: !override
      - "127.0.0.1:${api_port}:8080"
    environment:
      APP_ENV: development
      DEV_AUTH_ENABLED: "true"
      TENANT_RLS_MODE: enforce
      DATABASE_URL: postgres://rag_app:${rls_app_pass}@postgres:5432/${pg_db}?sslmode=disable
      MAINTENANCE_DATABASE_URL: postgres://rag_maintenance:${rls_maint_pass}@postgres:5432/${pg_db}?sslmode=disable
      ADMIN_DATABASE_URL: postgres://${pg_user}:${pg_pass}@postgres:5432/${pg_db}?sslmode=disable
      CONNECTOR_ENCRYPTION_KEY: "${legacy_enc_key}"
      CRYPTO_PROFILE: sm
      CRYPTO_SM2_PRIVATE_KEY: "${sm2_priv_hex}"
      CRYPTO_SM2_KEY_ID: sm2-b31-v1
      KMS_PROVIDER: sm2
      S3_SSE_MODE: sm4
      S3_PUBLIC_ENDPOINT: "http://127.0.0.1:9000"
      AUDIT_HMAC_KEY: "${audit_hmac_key}"
      AUDIT_HMAC_KID: hmac-sm3-v1
      UPLOAD_PART_SIZE_MB: "5"
      CHAT_SOURCE: local
      LLM_CHAT_MODEL: local-extractive
      EMBEDDING_SOURCE: local
      LLM_EMBEDDING_MODEL: local-deterministic
      EMBEDDING_DIMENSION: "3"
      RERANK_SOURCE: none
      RATE_LIMIT_BACKEND: memory
      RATE_LIMIT_PER_MINUTE: "600"
      TABLEHOUSE_URL: ""
  worker:
${app_image_override}
    env_file: !override
      - path: ../../.env.example
        required: true
    depends_on: !override
      postgres:
        condition: service_healthy
      redis:
        condition: service_healthy
      minio:
        condition: service_healthy
      docreader:
        condition: service_healthy
    environment:
      APP_ENV: development
      TENANT_RLS_MODE: enforce
      DATABASE_URL: postgres://rag_app:${rls_app_pass}@postgres:5432/${pg_db}?sslmode=disable
      MAINTENANCE_DATABASE_URL: postgres://rag_maintenance:${rls_maint_pass}@postgres:5432/${pg_db}?sslmode=disable
      ADMIN_DATABASE_URL: postgres://${pg_user}:${pg_pass}@postgres:5432/${pg_db}?sslmode=disable
      CONNECTOR_ENCRYPTION_KEY: "${legacy_enc_key}"
      CRYPTO_PROFILE: sm
      CRYPTO_SM2_PRIVATE_KEY: "${sm2_priv_hex}"
      CRYPTO_SM2_KEY_ID: sm2-b31-v1
      KMS_PROVIDER: sm2
      S3_SSE_MODE: sm4
      AUDIT_HMAC_KEY: "${audit_hmac_key}"
      AUDIT_HMAC_KID: hmac-sm3-v1
      CHAT_SOURCE: local
      LLM_CHAT_MODEL: local-extractive
      EMBEDDING_SOURCE: local
      LLM_EMBEDDING_MODEL: local-deterministic
      EMBEDDING_DIMENSION: "3"
      RERANK_SOURCE: none
      TABLEHOUSE_URL: ""
  gm-proxy:
    image: ${gm_tengine_image}
    ports:
      - "127.0.0.1:${gm_tls_port}:8443"
    volumes:
      - ${repo_root}/deploy/tls/gm/tengine-gm.conf:/etc/tengine/tengine.conf:ro
      - ${repo_root}/${tmp_dir}/gm-certs:/etc/tengine/certs:ro
    command: ["/usr/sbin/tengine", "-c", "/etc/tengine/tengine.conf", "-g", "daemon off;"]
    depends_on:
      api:
        condition: service_healthy
    networks:
      - frontend
YAML

step "3. Start isolated CRYPTO_PROFILE=sm + TENANT_RLS_MODE=enforce stack"
"${compose[@]}" up -d postgres redis minio docreader
for i in $(seq 1 45); do
  if "${compose[@]}" exec -T postgres pg_isready -U "$pg_user" -d "$pg_db" >/dev/null 2>&1; then
    break
  fi
  sleep 1
done

"${compose[@]}" run --rm ${build_flag} migrate
"${compose[@]}" run --rm seed
"${compose[@]}" exec -T postgres psql -v ON_ERROR_STOP=1 -U "$pg_user" -d "$pg_db" -c "
DO \$\$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'rag_app') THEN
    CREATE ROLE rag_app LOGIN PASSWORD '${rls_app_pass}' NOSUPERUSER NOCREATEDB NOCREATEROLE NOBYPASSRLS;
  ELSE
    ALTER ROLE rag_app WITH LOGIN PASSWORD '${rls_app_pass}' NOSUPERUSER NOCREATEDB NOCREATEROLE NOBYPASSRLS;
  END IF;
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'rag_maintenance') THEN
    CREATE ROLE rag_maintenance LOGIN PASSWORD '${rls_maint_pass}' NOSUPERUSER NOCREATEDB NOCREATEROLE BYPASSRLS;
  ELSE
    ALTER ROLE rag_maintenance WITH LOGIN PASSWORD '${rls_maint_pass}' NOSUPERUSER NOCREATEDB NOCREATEROLE BYPASSRLS;
  END IF;
END
\$\$;
GRANT CONNECT ON DATABASE ${pg_db} TO rag_app, rag_maintenance;
GRANT USAGE ON SCHEMA public TO rag_app, rag_maintenance;
GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO rag_app, rag_maintenance;
GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO rag_app, rag_maintenance;
"

"${compose[@]}" up -d --no-deps api worker gm-proxy

for i in $(seq 1 60); do
  if curl -fsS "http://127.0.0.1:${api_port}/healthz" >/dev/null 2>&1; then
    break
  fi
  if [[ "$i" == "60" ]]; then
    "${compose[@]}" logs api worker gm-proxy | tail -n 80 >&2
    fail "API did not become healthy"
  fi
  sleep 1
done

owner_hdr=(-H "X-Dev-Tenant-ID: dev-tenant" -H "X-Dev-User-ID: dev-user")

step "4. Verify /compliance/status SM posture & config health"
status_json="$(curl -fsS "${owner_hdr[@]}" "${base}/compliance/status")"
"$py" - "$status_json" "$sm2_fingerprint" "$sm2_priv_hex" "$audit_hmac_key" <<'PY'
import json, sys
raw, want_fp, priv, hmac_k = sys.argv[1:5]
assert priv not in raw and hmac_k not in raw, "secret leaked in /compliance/status"
s = json.loads(raw)
assert s["cryptoProfile"] == "sm", s
assert s["credentialCipher"] == "sm4-gcm", s
assert s["objectCipher"] == "sm4-gcm-v1", s
assert s["kmsProvider"] == "sm2", s
assert s["kmsKeyId"] == "sm2-b31-v1", s
assert s["kmsHealthy"] is True, s
assert s["s3SseMode"] == "sm4", s
assert s["sm2SigningEnabled"] is True, s
assert s["sm2PublicKeyFingerprint"] == want_fp, (s["sm2PublicKeyFingerprint"], want_fp)
assert s["auditChain"]["algorithm"] == "hmac-sm3", s["auditChain"]
print("Compliance posture OK:", s["cryptoProfile"], s["credentialCipher"], s["objectCipher"], s["auditChain"]["algorithm"])
PY

health_json="$(curl -fsS "${owner_hdr[@]}" "${base}/tenant/config/health")"
"$py" - "$health_json" "$sm2_priv_hex" "$audit_hmac_key" <<'PY'
import json, sys
raw, priv, hmac_k = sys.argv[1:4]
assert priv not in raw and hmac_k not in raw, "secret leaked in /config/health"
h = json.loads(raw)
by_id = {c["id"]: c for c in h.get("checks", [])}
assert "compliance.crypto_profile" in by_id and by_id["compliance.crypto_profile"]["status"] == "ok", by_id.get("compliance.crypto_profile")
assert by_id["compliance.kms"]["status"] == "ok" and "provider=sm2" in by_id["compliance.kms"]["detail"], by_id["compliance.kms"]
assert by_id["compliance.storage_encryption"]["status"] == "ok" and "sm4" in by_id["compliance.storage_encryption"]["detail"], by_id["compliance.storage_encryption"]
assert by_id["compliance.audit_chain"]["status"] == "ok" and "hmac-sm3+sm2-sm3" in by_id["compliance.audit_chain"]["detail"], by_id["compliance.audit_chain"]
print("Config health SM checks OK")
PY

step "5. Verify SM4+SM2 credential wrapping and AES->SM4 one-click rotation"
mp_resp="$(curl -fsS "${owner_hdr[@]}" -H "Content-Type: application/json" \
  -d "{\"name\":\"b31-gm-provider\",\"kind\":\"openai_compatible\",\"base_url\":\"https://llm.internal.local/v1\",\"api_key\":\"${provider_secret_plain}\",\"models\":[{\"model\":\"mock-gm\",\"capability\":\"chat\"}]}" \
  "${base}/models/providers")"
mp_id="$("$py" -c 'import json,sys; print(json.loads(sys.argv[1])["id"])' "$mp_resp")"
mp_cipher="$("${compose[@]}" exec -T postgres psql -At -U "$pg_user" -d "$pg_db" -c "SELECT api_key_cipher FROM model_providers WHERE id='${mp_id}';")"
[[ "$mp_cipher" == v3-sm4:sm2:sm2-b31-v1:* ]] || fail "expected v3-sm4:sm2:sm2-b31-v1: ciphertext, got ${mp_cipher}"
[[ "$mp_cipher" != *"$provider_secret_plain"* ]] || fail "provider api_key_cipher contains plaintext"

# Create a second provider, rewrite its stored api_key_cipher to a simulated historical AES-256-GCM v2 envelope, and rotate it in O(n) to v3-sm4:sm2:.
mp2_resp="$(curl -fsS "${owner_hdr[@]}" -H "Content-Type: application/json" \
  -d "{\"name\":\"b31-legacy-aes-provider\",\"kind\":\"openai_compatible\",\"base_url\":\"https://legacy.internal.local/v1\",\"api_key\":\"${provider_secret_plain}\",\"models\":[{\"model\":\"mock-legacy\",\"capability\":\"chat\"}]}" \
  "${base}/models/providers")"
mp2_id="$("$py" -c 'import json,sys; print(json.loads(sys.argv[1])["id"])' "$mp2_resp")"
"${compose[@]}" exec -T postgres psql -v ON_ERROR_STOP=1 -U "$pg_user" -d "$pg_db" -c "
UPDATE model_providers SET api_key_cipher = '${legacy_aes_cipher}' WHERE id = '${mp2_id}';
"
rot_json="$(curl -fsS -X POST "${owner_hdr[@]}" "${base}/compliance/kms/rotate-credentials")"
"$py" - "$rot_json" <<'PY'
import json, sys
r = json.loads(sys.argv[1])
assert r["provider"] == "sm2" and r["keyId"] == "sm2-b31-v1", r
assert r["rotatedProviders"] >= 1, r
print("AES->SM4 rotation OK:", r)
PY
rot_cipher="$("${compose[@]}" exec -T postgres psql -At -U "$pg_user" -d "$pg_db" -c "SELECT api_key_cipher FROM model_providers WHERE id='${mp2_id}';")"
[[ "$rot_cipher" == v3-sm4:sm2:sm2-b31-v1:* ]] || fail "legacy provider was not rotated to v3-sm4:sm2:, got ${rot_cipher}"

step "6. Verify streaming SM4-GCM object storage (direct upload + multipart proxy upload + raw MinIO ciphertext check)"
kb_json="$(curl -fsS "${owner_hdr[@]}" -H "Content-Type: application/json" -d '{"name":"B31 GM KB","description":"SM4 encrypted KB"}' "${base}/knowledge-bases")"
kb_id="$("$py" -c 'import json,sys; print(json.loads(sys.argv[1])["id"])' "$kb_json")"

printf '%s\nLine 2 of GM/T 0002 SM4-GCM test document.\n' "$doc_marker" > "$tmp_dir/gm_doc.txt"
up_json="$(curl -fsS "${owner_hdr[@]}" -F "file=@${tmp_dir}/gm_doc.txt;filename=gm_doc.txt" "${base}/knowledge-bases/${kb_id}/documents")"
doc_id="$("$py" -c 'import json,sys; d=json.loads(sys.argv[1]); print(d.get("document", d)["id"])' "$up_json")"
obj_key="$("${compose[@]}" exec -T postgres psql -At -U "$pg_user" -d "$pg_db" -c "SELECT source_object_key FROM document_versions WHERE document_id='${doc_id}' LIMIT 1;")"
[[ -n "$obj_key" ]] || fail "missing source_object_key for uploaded doc ${doc_id}"

# Read raw object bytes directly from MinIO via an ephemeral S3 GET without RAG decryptor.
cat > "$tmp_dir/check_s3_raw.go" <<'GOEOF'
package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

func main() {
	endpoint, bucket, key, marker := os.Args[1], os.Args[2], os.Args[3], os.Args[4]
	cli, err := minio.New(endpoint, &minio.Options{
		Creds:  credentials.NewStaticV4("rag-local", "change-me-local-only", ""),
		Secure: false,
		Region: "us-east-1",
	})
	if err != nil {
		panic(err)
	}
	obj, err := cli.GetObject(context.Background(), bucket, key, minio.GetObjectOptions{})
	if err != nil {
		panic(err)
	}
	defer obj.Close()
	raw, err := io.ReadAll(obj)
	if err != nil {
		panic(err)
	}
	if !bytes.HasPrefix(raw, []byte("RAGSM401")) {
		fmt.Fprintf(os.Stderr, "FAIL: raw S3 object %s does not start with RAGSM401 (got %q)\n", key, raw[:min(16, len(raw))])
		os.Exit(1)
	}
	if bytes.Contains(raw, []byte(marker)) {
		fmt.Fprintf(os.Stderr, "FAIL: raw S3 object %s contains plaintext marker!\n", key)
		os.Exit(1)
	}
	fmt.Printf("OK: raw S3 object %s is SM4-GCM RAGSM401 (%d bytes) with zero plaintext leakage\n", key, len(raw))
}
GOEOF
backend_net="${project}_backend"
docker run --rm --network "$backend_net" -v "${repo_root}:/src" -w /src \
  -v rag-go-modcache:/go/pkg/mod -v rag-go-buildcache:/root/.cache/go-build \
  -e GOPROXY="$go_proxy" "$go_image" \
  go run "./${tmp_dir}/check_s3_raw.go" "minio:9000" "rag-platform-local" "$obj_key" "$doc_marker"

# Verify API preview download decrypts transparently and returns exact plaintext.
preview_body="$(curl -fsS "${owner_hdr[@]}" "${base}/documents/${doc_id}/preview")"
[[ "$preview_body" == *"$doc_marker"* ]] || fail "API decrypted preview download missing expected plaintext"

# Verify B30 multipart upload (>5 MiB -> 2 parts) auto-forces proxy transport under S3_SSE_MODE=sm4 and stores RAGSM401.
"$py" - "$tmp_dir/mp_doc.txt" "$multipart_marker" <<'PY'
import sys
path, marker = sys.argv[1], sys.argv[2]
# >5 MiB so two real multipart parts are uploaded and stream-merged under SM4-GCM.
unit = b"SM4 multipart test line 0123456789abcdef0123456789abcdef01234567\n"
payload = (marker + "\n").encode("utf-8") + (unit * 86000)
with open(path, "wb") as fh:
    fh.write(payload)
PY
mp_size="$(wc -c < "$tmp_dir/mp_doc.txt" | tr -d ' ')"
mp_sess="$(curl -fsS "${owner_hdr[@]}" -H "Content-Type: application/json" \
  -d "{\"filename\":\"mp_doc.txt\",\"mimeType\":\"text/plain\",\"sizeBytes\":${mp_size}}" \
  "${base}/knowledge-bases/${kb_id}/uploads")"
mp_sess_id="$("$py" - "$mp_sess" <<'PY'
import json, sys
s = json.loads(sys.argv[1])
assert s["transport"] == "proxy", f"expected proxy transport under S3_SSE_MODE=sm4, got {s['transport']}"
print(s["id"])
PY
)"
part_size="$("$py" -c 'import json,sys; print(json.loads(sys.argv[1])["partSize"])' "$mp_sess")"
"$py" - "$tmp_dir/mp_doc.txt" "$part_size" "$tmp_dir/part_" <<'PY'
import sys
src, ps, prefix = sys.argv[1], int(sys.argv[2]), sys.argv[3]
with open(src, "rb") as fh:
    idx = 1
    while True:
        chunk = fh.read(ps)
        if not chunk:
            break
        with open(f"{prefix}{idx}", "wb") as out:
            out.write(chunk)
        idx += 1
PY
for part_file in "$tmp_dir"/part_*; do
  part_num="${part_file##*_}"
  curl -fsS -X PUT "${owner_hdr[@]}" -H "Content-Type: application/octet-stream" \
    --data-binary "@${part_file}" "${base}/uploads/${mp_sess_id}/parts/${part_num}" >/dev/null
done
mp_done="$(curl -fsS -X POST "${owner_hdr[@]}" "${base}/uploads/${mp_sess_id}/complete")"
mp_doc_id="$("$py" -c 'import json,sys; d=json.loads(sys.argv[1]); print(d["document"]["id"])' "$mp_done")"
mp_obj_key="$("${compose[@]}" exec -T postgres psql -At -U "$pg_user" -d "$pg_db" -c "SELECT source_object_key FROM document_versions WHERE document_id='${mp_doc_id}' LIMIT 1;")"
docker run --rm --network "$backend_net" -v "${repo_root}:/src" -w /src \
  -v rag-go-modcache:/go/pkg/mod -v rag-go-buildcache:/root/.cache/go-build \
  -e GOPROXY="$go_proxy" "$go_image" \
  go run "./${tmp_dir}/check_s3_raw.go" "minio:9000" "rag-platform-local" "$mp_obj_key" "$multipart_marker"
rm -f "$tmp_dir/check_s3_raw.go"
mp_preview="$(curl -fsS "${owner_hdr[@]}" "${base}/documents/${mp_doc_id}/preview")"
[[ "$mp_preview" == *"$multipart_marker"* ]] || fail "API decrypted multipart preview missing expected plaintext"

step "7. Verify SM3/HMAC-SM3 audit chain, SM2-SM3 export signing & zero-dep Python offline verifier"
verify_json="$(curl -fsS -X POST "${owner_hdr[@]}" "${base}/audit/verify")"
"$py" - "$verify_json" <<'PY'
import json, sys
v = json.loads(sys.argv[1])
assert v["valid"] is True and v["checkedCount"] >= 3, v
assert v["algorithm"] == "hmac-sm3", v
assert v["headSignatureAlg"] == "sm2-sm3" and v["headSignature"], v
print("Audit verify OK:", v["algorithm"], v["headSignatureAlg"], "checked=", v["checkedCount"])
PY

curl -fsS -D "$tmp_dir/export.hdr" -o "$tmp_dir/audit.jsonl" "${owner_hdr[@]}" "${base}/audit/export?format=jsonl"
digest_alg="$(grep -i '^X-Audit-Export-Digest-Alg:' "$tmp_dir/export.hdr" | awk '{print $2}' | tr -d '\r')"
digest_val="$(grep -i '^X-Audit-Export-Digest:' "$tmp_dir/export.hdr" | awk '{print $2}' | tr -d '\r')"
sha256_hdr="$(grep -i '^X-Audit-Export-SHA256:' "$tmp_dir/export.hdr" | awk '{print $2}' | tr -d '\r' || true)"
sig_val="$(grep -i '^X-Audit-Export-Signature:' "$tmp_dir/export.hdr" | awk '{print $2}' | tr -d '\r')"
sig_alg="$(grep -i '^X-Audit-Export-Algorithm:' "$tmp_dir/export.hdr" | awk '{print $2}' | tr -d '\r')"
sig_kid="$(grep -i '^X-Audit-Export-Key-ID:' "$tmp_dir/export.hdr" | awk '{print $2}' | tr -d '\r')"

[[ "$digest_alg" == "sm3" ]] || fail "expected X-Audit-Export-Digest-Alg=sm3, got ${digest_alg}"
[[ -z "$sha256_hdr" ]] || fail "expected no X-Audit-Export-SHA256 header under CRYPTO_PROFILE=sm, got ${sha256_hdr}"
[[ "$sig_alg" == "sm2-sm3" ]] || fail "expected X-Audit-Export-Algorithm=sm2-sm3, got ${sig_alg}"
[[ "$sig_kid" == "sm2-b31-v1" ]] || fail "expected X-Audit-Export-Key-ID=sm2-b31-v1, got ${sig_kid}"

"$py" scripts/verify_audit_export.py "$tmp_dir/audit.jsonl" \
  --digest-alg sm3 \
  --expected-digest "$digest_val" \
  --sign-alg sm2-sm3 \
  --expected-signature "$sig_val" \
  --hmac-key "$audit_hmac_key" \
  --sm2-public-key "$sm2_pub_hex"

step "8. Verify live GM/T 0024 (TLCP 1.1) dual-cert handshake through Tengine + Tongsuo -> API /healthz"
./scripts/verify_gm_tls.sh "127.0.0.1:${gm_tls_port}" "$tmp_dir/gm-certs/ca.crt" localhost /healthz

step "9. Verify zero secret leakage across container logs and audit exports"
"${compose[@]}" logs api worker > "$tmp_dir/runtime.log" 2>&1 || true
for secret in "$sm2_priv_hex" "$audit_hmac_key" "$legacy_enc_key" "$provider_secret_plain"; do
  if grep -Fq "$secret" "$tmp_dir/runtime.log"; then
    fail "secret leaked into API/Worker container logs!"
  fi
  if grep -Fq "$secret" "$tmp_dir/audit.jsonl"; then
    fail "secret leaked into exported audit JSONL!"
  fi
done
printf 'Zero secret leakage confirmed across logs, API responses, and audit export.\n'

step "10. Verify Xinchuang cross-architecture static Go builds (linux/arm64 + linux/amd64)"
docker run --rm -v "${repo_root}:/src" -w /src \
  -v rag-go-modcache:/go/pkg/mod -v rag-go-buildcache:/root/.cache/go-build \
  -e GOPROXY="$go_proxy" "$go_image" sh -eu -c "
    CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o /src/${tmp_dir}/bin/api-arm64 ./cmd/api
    CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o /src/${tmp_dir}/bin/worker-arm64 ./cmd/worker
    CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o /src/${tmp_dir}/bin/api-amd64 ./cmd/api
    CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o /src/${tmp_dir}/bin/worker-amd64 ./cmd/worker
    ls -lh /src/${tmp_dir}/bin/
  "

printf '\nB31 acceptance PASSED.\n'
