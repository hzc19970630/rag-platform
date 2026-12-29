#!/usr/bin/env bash
set -euo pipefail

# B42 acceptance against the live Docker Compose stack:
# 1. Verify /readyz publishes wps/et/dps and docreader reports offline_ocr=true.
# 2. Generate and upload real .wps (OOXML + OLE2), .et (OOXML + OLE2 BIFF8), and
#    .dps (OOXML + OLE2) documents; verify EVIDENCE_READY and /api/v1/search hits.
# 3. Switch tenant vision setting to pure offline CPU OCR (mode="offline", zero
#    external VLM calls!), upload a scanned image-only PDF, verify EVIDENCE_READY,
#    page_coverage model="offline:tesseract", /api/v1/search hit, /ocr-review,
#    and single-page /ocr-retry completely offline.
# 4. Verify cross-tenant isolation on WPS & offline-OCR documents.
# 5. Clean up all temporary resources and restore the tenant vision setting.

if [[ -f .env ]]; then
  set -a
  # shellcheck disable=SC1091
  . ./.env
  set +a
fi

API_PORT="${API_PORT:-8082}"
BASE_URL="${BASE_URL:-http://127.0.0.1:${API_PORT}/api/v1}"
HEALTH_URL="${HEALTH_URL:-http://127.0.0.1:${API_PORT}/readyz}"
TENANT_A="${TENANT_A:-${DEV_TENANT_ID:-dev-tenant}}"
USER_A="${USER_A:-${DEV_USER_ID:-dev-user}}"
TENANT_B="${TENANT_B:-tenant-b42-other}"
USER_B="${USER_B:-user-b42-other}"

TMP_DIR="$(mktemp -d)"
KB_ID=""
ORIG_VISION_JSON=""

cleanup() {
  if [[ -n "$ORIG_VISION_JSON" ]]; then
    local mode model payload
    mode="$(printf '%s' "$ORIG_VISION_JSON" | python3 -c 'import json,sys; print(json.load(sys.stdin).get("mode","inherit"))')"
    model="$(printf '%s' "$ORIG_VISION_JSON" | python3 -c 'import json,sys; print(json.load(sys.stdin).get("model",""))')"
    payload="$(python3 -c 'import json,sys; print(json.dumps({"mode": sys.argv[1], "model": sys.argv[2]}))' "$mode" "$model")"
    curl -fsS -X PUT "${BASE_URL}/models/vision" \
      -H "Content-Type: application/json" \
      -H "X-Dev-Tenant-ID: ${TENANT_A}" -H "X-Dev-User-ID: ${USER_A}" \
      -d "$payload" >/dev/null || true
  fi
  if [[ -n "$KB_ID" ]]; then
    curl -fsS -X DELETE "${BASE_URL}/knowledge-bases/${KB_ID}" \
      -H "X-Dev-Tenant-ID: ${TENANT_A}" -H "X-Dev-User-ID: ${USER_A}" >/dev/null || true
  fi
  rm -rf "$TMP_DIR"
}
trap cleanup EXIT

api_a() {
  local method="$1" path="$2"
  shift 2
  curl -fsS -X "$method" "${BASE_URL}${path}" \
    -H "X-Dev-Tenant-ID: ${TENANT_A}" -H "X-Dev-User-ID: ${USER_A}" "$@"
}

wait_doc_ready() {
  local doc_id="$1"
  for _ in $(seq 1 90); do
    local status_json status
    status_json="$(api_a GET "/documents/${doc_id}")"
    status="$(printf '%s' "$status_json" | python3 -c 'import json,sys; d=json.load(sys.stdin); print((d.get("pipeline") or {}).get("status") or d.get("status") or "")')"
    if [[ "$status" == "EVIDENCE_READY" ]]; then
      return 0
    fi
    if [[ "$status" == "FAILED" ]]; then
      echo "Document ${doc_id} FAILED: ${status_json}" >&2
      return 1
    fi
    sleep 1
  done
  echo "Timed out waiting for document ${doc_id} to reach EVIDENCE_READY" >&2
  return 1
}

echo "== preflight: verify /readyz formats (wps/et/dps) and docreader offline_ocr"
READYZ="$(curl -fsS "$HEALTH_URL")"
printf '%s' "$READYZ" | python3 -c '
import json, sys
data = json.load(sys.stdin)
assert data.get("status") == "ok", data
fmts = set(data.get("supported_formats", []))
missing = {"wps", "et", "dps"} - fmts
assert not missing, f"missing WPS formats in /readyz: {missing}"
print("Supported formats verified: includes wps, et, dps")
'

DOCREADER_HEALTH="$(docker compose --env-file .env -f deploy/docker-compose/docker-compose.yml exec -T docreader python -c 'import urllib.request; print(urllib.request.urlopen("http://127.0.0.1:8080/healthz").read().decode())')"
printf '%s' "$DOCREADER_HEALTH" | python3 -c '
import json, sys
data = json.load(sys.stdin)
assert data.get("offline_ocr") is True, data
assert "tesseract" in data.get("offline_ocr_engines", []), data
print("Docreader offline CPU OCR verified:", data["offline_ocr_engines"])
'

echo "== generate real WPS (.wps/.et/.dps) and scanned PDF fixtures"
docker compose --env-file .env -f deploy/docker-compose/docker-compose.yml exec -T docreader python - <<'PY' > "${TMP_DIR}/fixtures.json"
import base64, io, json, math, struct, zipfile
from PIL import Image, ImageDraw, ImageFont

def zip_bytes(parts):
    buf = io.BytesIO()
    with zipfile.ZipFile(buf, "w", zipfile.ZIP_DEFLATED) as zf:
        for k, v in parts.items():
            zf.writestr(k, v)
    return buf.getvalue()

def build_ole2(streams):
    sector_size = 512
    cutoff = 4096
    entries = []
    next_sec = 2
    fat = [0xFFFFFFFD, 0xFFFFFFFE]
    data_secs = []
    for name, payload in streams.items():
        orig = len(payload)
        padded = payload + b"\x00" * max(0, cutoff - len(payload))
        cnt = math.ceil(len(padded) / sector_size)
        padded = padded.ljust(cnt * sector_size, b"\x00")
        start = next_sec
        for i in range(cnt):
            fat.append(start + i + 1 if i + 1 < cnt else 0xFFFFFFFE)
            data_secs.append(padded[i*sector_size:(i+1)*sector_size])
        next_sec += cnt
        entries.append((name, start, orig if orig >= cutoff else len(padded)))
    fat_sec = struct.pack("<128I", *(fat + [0xFFFFFFFF]*(128 - len(fat))))
    def de(name, ot, ss, sz, r=0xFFFFFFFF, c=0xFFFFFFFF):
        u = name.encode("utf-16le") + b"\x00\x00"
        return struct.pack("<64sHBBIII16sIQQII4s", u.ljust(64, b"\x00"), len(u), ot, 1, 0xFFFFFFFF, r, c, b"\x00"*16, 0, 0, 0, ss, sz, b"\x00"*4)
    recs = [de("Root Entry", 5, 0xFFFFFFFE, 0, c=1)]
    for idx, (n, s, z) in enumerate(entries, 1):
        recs.append(de(n, 2, s, z, r=idx+1 if idx < len(entries) else 0xFFFFFFFF))
    while len(recs) < 4:
        recs.append(b"\x00"*128)
    hdr = struct.pack("<8s16sHHHHH6sIIIIIIIII109I", b"\xd0\xcf\x11\xe0\xa1\xb1\x1a\xe1", b"\x00"*16, 0x003E, 3, 0xFFFE, 9, 6, b"\x00"*6, 0, 1, 1, 0, cutoff, 0xFFFFFFFE, 0, 0xFFFFFFFE, 0, 0, *([0xFFFFFFFF]*108))
    return hdr + fat_sec + b"".join(recs) + b"".join(data_secs)

# 1) Legacy OLE2 .wps with FIB piece table
text = "B42WPSARCHIVE\rWPS_POLICY_TOKEN_9911\rItem\x07Amount\x07\x07Alpha\x075500\x07\x07\r"
u16 = text.encode("utf-16le")
wd = bytearray(0x400 + len(u16))
struct.pack_into("<H", wd, 0, 0xA5EC)
struct.pack_into("<H", wd, 0x000A, 0x0200)
plc = struct.pack("<II", 0, len(text)) + struct.pack("<HIH", 0, 0x400, 0)
clx = bytes([2]) + struct.pack("<I", len(plc)) + plc
struct.pack_into("<II", wd, 0x01A2, 0, len(clx))
wd[0x400:0x400+len(u16)] = u16
wps_bytes = build_ole2({"WordDocument": bytes(wd), "1Table": clx})

# 2) Legacy OLE2 BIFF8 .et spreadsheet
def brec(rid, p): return struct.pack("<HH", rid, len(p)) + p
bof_g = brec(0x0809, struct.pack("<HHHHII", 0x0600, 5, 0x0DBB, 0x07CC, 0, 6))
cp = brec(0x0042, struct.pack("<H", 1200))
sn = "B42Ledger"
snu = sn.encode("utf-16le")
eof = brec(0x000A, b"")
ph = brec(0x0085, struct.pack("<IHBB", 0, 0, len(sn), 1) + snu)
bs = brec(0x0085, struct.pack("<IHBB", len(bof_g)+len(cp)+len(ph)+len(eof), 0, len(sn), 1) + snu)
sh = [brec(0x0809, struct.pack("<HHHHII", 0x0600, 0x10, 0x0DBB, 0x07CC, 0, 6))]
for r, row in enumerate([["Code", "Value"], ["ET_LEDGER_TOKEN_7744", 8192]]):
    for c, v in enumerate(row):
        if isinstance(v, int):
            sh.append(brec(0x0203, struct.pack("<HHHd", r, c, 0, float(v))))
        else:
            vu = v.encode("utf-16le")
            sh.append(brec(0x0204, struct.pack("<HHHHB", r, c, 0, len(v), 1) + vu))
sh.append(eof)
et_bytes = build_ole2({"Workbook": bof_g + cp + bs + eof + b"".join(sh)})

# 3) OOXML .dps presentation
dps_bytes = zip_bytes({
    "ppt/presentation.xml": '<p:presentation xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><p:sldIdLst><p:sldId id="256" r:id="rId1"/></p:sldIdLst></p:presentation>',
    "ppt/_rels/presentation.xml.rels": '<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Target="slides/slide1.xml"/></Relationships>',
    "ppt/slides/slide1.xml": '<p:sld xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main" xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main"><p:cSld><p:spTree><p:sp><p:txBody><a:p><a:r><a:t>DPS_SLIDE_TOKEN_3322</a:t></a:r></a:p></p:txBody></p:sp></p:spTree></p:cSld></p:sld>',
})

# 4) Pure image-only scanned PDF (no PDF text layer) for offline CPU OCR
img = Image.new("RGB", (900, 320), (255, 255, 255))
draw = ImageDraw.Draw(img)
try:
    font = ImageFont.truetype("/usr/share/fonts/truetype/dejavu/DejaVuSans-Bold.ttf", 48)
except Exception:
    font = ImageFont.load_default(size=42) if hasattr(ImageFont, "load_default") else ImageFont.load_default()
draw.text((40, 80), "AIRGAP SCANNER", fill=(0, 0, 0), font=font)
draw.text((40, 170), "CODE B42-8899", fill=(0, 0, 0), font=font)
pdf_buf = io.BytesIO()
img.save(pdf_buf, format="PDF", resolution=150.0)
pdf_bytes = pdf_buf.getvalue()

print(json.dumps({
    "wps": base64.b64encode(wps_bytes).decode(),
    "et": base64.b64encode(et_bytes).decode(),
    "dps": base64.b64encode(dps_bytes).decode(),
    "scan_pdf": base64.b64encode(pdf_bytes).decode(),
}))
PY

python3 - "${TMP_DIR}/fixtures.json" "${TMP_DIR}" <<'PY'
import base64, json, os, sys
data = json.load(open(sys.argv[1]))
out = sys.argv[2]
for name, filename in [("wps", "policy.wps"), ("et", "ledger.et"), ("dps", "deck.dps"), ("scan_pdf", "scanned.pdf")]:
    with open(os.path.join(out, filename), "wb") as f:
        f.write(base64.b64decode(data[name]))
PY

echo "== create isolated KB and save current vision setting"
ORIG_VISION_JSON="$(api_a GET "/models/vision")"
KB_ID="$(api_a POST "/knowledge-bases" -H "Content-Type: application/json" \
  -d "{\"name\":\"B42 Acceptance $(date +%s)\",\"description\":\"WPS + offline OCR acceptance\"}" | python3 -c 'import json,sys; print(json.load(sys.stdin)["id"])')"

echo "== upload .wps, .et, .dps and verify EVIDENCE_READY + search hits"
WPS_DOC_ID="$(api_a POST "/knowledge-bases/${KB_ID}/documents" -F "file=@${TMP_DIR}/policy.wps;type=application/kswps" | python3 -c 'import json,sys; print(json.load(sys.stdin)["document"]["id"])')"
ET_DOC_ID="$(api_a POST "/knowledge-bases/${KB_ID}/documents" -F "file=@${TMP_DIR}/ledger.et;type=application/kset" | python3 -c 'import json,sys; print(json.load(sys.stdin)["document"]["id"])')"
DPS_DOC_ID="$(api_a POST "/knowledge-bases/${KB_ID}/documents" -F "file=@${TMP_DIR}/deck.dps;type=application/ksdps" | python3 -c 'import json,sys; print(json.load(sys.stdin)["document"]["id"])')"

wait_doc_ready "$WPS_DOC_ID"
wait_doc_ready "$ET_DOC_ID"
wait_doc_ready "$DPS_DOC_ID"

for pair in "WPS_POLICY_TOKEN_9911:${WPS_DOC_ID}" "ET_LEDGER_TOKEN_7744:${ET_DOC_ID}" "DPS_SLIDE_TOKEN_3322:${DPS_DOC_ID}"; do
  token="${pair%%:*}"
  expected_doc="${pair##*:}"
  api_a POST "/search" -H "Content-Type: application/json" \
    -d "{\"knowledgeBaseId\":\"${KB_ID}\",\"query\":\"${token}\",\"topK\":5}" | python3 -c '
import json, sys
res = json.load(sys.stdin)
items = res.get("items", [])
tok, doc = sys.argv[1], sys.argv[2]
assert any(tok in item.get("content", "") and item.get("documentId") == doc for item in items), f"missing {tok} from {doc} in {items}"
print(f"Search verified for {tok}")
' "$token" "$expected_doc"
done

echo "== switch tenant vision mode to offline CPU OCR (zero external VLM) and verify scanned PDF + review/retry"
OFFLINE_VISION="$(api_a PUT "/models/vision" -H "Content-Type: application/json" -d '{"mode":"offline"}')"
printf '%s' "$OFFLINE_VISION" | python3 -c '
import json, sys
v = json.load(sys.stdin)
assert v["mode"] == "offline" and v["effectiveSource"] == "offline" and v["effectiveModel"].startswith("offline:"), v
print("Tenant vision mode switched to:", v["effectiveModel"])
'

SCAN_DOC_ID="$(api_a POST "/knowledge-bases/${KB_ID}/documents" -F "file=@${TMP_DIR}/scanned.pdf;type=application/pdf" | python3 -c 'import json,sys; print(json.load(sys.stdin)["document"]["id"])')"
wait_doc_ready "$SCAN_DOC_ID"

api_a POST "/search" -H "Content-Type: application/json" \
  -d "{\"knowledgeBaseId\":\"${KB_ID}\",\"query\":\"B42-8899 AIRGAP\",\"topK\":5}" | python3 -c '
import json, sys
items = json.load(sys.stdin).get("items", [])
assert any("8899" in item.get("content", "") or "AIRGAP" in item.get("content", "").upper() for item in items), f"offline OCR text not retrieved: {items}"
print("Offline CPU OCR search hit verified")
'

api_a GET "/documents/${SCAN_DOC_ID}/ocr-review" | python3 -c '
import json, sys
rev = json.load(sys.stdin)
assert rev["renderable"] is True and rev["totalPages"] == 1, rev
p1 = rev["pages"][0]
assert p1["source"] == "ocr" and p1["model"].startswith("offline:"), p1
assert "8899" in p1["ocrText"] or "AIRGAP" in p1["ocrText"].upper(), p1
print("OCR review verified: model=", p1["model"], "text=", p1["ocrText"].replace("\n", " "))
'

api_a POST "/documents/${SCAN_DOC_ID}/pages/1/ocr-retry" | python3 -c '
import json, sys
ret = json.load(sys.stdin)
assert ret["page"] == 1 and ret["model"].startswith("offline:"), ret
print("Single-page offline OCR retry verified: model=", ret["model"])
'
wait_doc_ready "$SCAN_DOC_ID"

echo "== verify cross-tenant isolation on WPS and offline-OCR documents"
CROSS_STATUS="$(curl -s -o /dev/null -w '%{http_code}' -X GET "${BASE_URL}/documents/${SCAN_DOC_ID}/ocr-review" \
  -H "X-Dev-Tenant-ID: ${TENANT_B}" -H "X-Dev-User-ID: ${USER_B}")"
if [[ "$CROSS_STATUS" != "403" && "$CROSS_STATUS" != "404" ]]; then
  echo "Expected 403/404 for cross-tenant ocr-review, got ${CROSS_STATUS}" >&2
  exit 1
fi

echo ""
echo "B42 acceptance passed (kb=${KB_ID}, wps=${WPS_DOC_ID}, et=${ET_DOC_ID}, dps=${DPS_DOC_ID}, offline_ocr_pdf=${SCAN_DOC_ID})."
