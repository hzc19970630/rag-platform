# Realistic Enterprise Multi-Format RAG Evaluation Suite

This directory contains a zero-cheat, enterprise-realistic evaluation benchmark (`eval_set.json`) designed to replace toy benchmarks that rely on threshold rigging (`vector_threshold: 1.0`), retrieval-channel disabling (`embedding_top_k: 0`), or pre-annotated synthetic graph triples (`[[subject|predicate|object]]`).

## Anti-Cheat & Integrity Guarantees

Verified automatically by `python -m scripts.evalkit.integrity tests/eval/realistic/eval_set.json --strict`:

- **Zero `sessionOverride` rigging**: Every answerable and refusal query executes under the platform's default hybrid retrieval settings (no `vector_threshold >= 0.90`, no `embedding_top_k == 0`, no `keyword_top_k == 0`).
- **Zero synthetic triple markers**: Corpus documents contain natural prose, tables, CSV rows, code blocks, and real binary PDF/DOCX/XLSX documents with zero `[[entity|relation|entity]]` hints.
- **Real binary ingestion coverage (`fixtures/`)**: 4 deterministic real binary fixtures (born-digital PDF, zero-text-layer scanned OCR PDF, OOXML `.docx`, and 2-sheet OOXML `.xlsx`) are uploaded directly as raw bytes (`load_fixture_bytes`) and validated for file existence and magic bytes (`%PDF-`, `PK\x03\x04`) by both `evalkit.dataset` and `evalkit.integrity`.
- **Per-case session isolation**: `scripts/m3_eval.py` creates a fresh conversation (`POST /api/v1/sessions`) for each independent evaluation case (unless `conversationGroup` or `multiTurn: true` is declared), preventing `CHAT_HISTORY_TURNS` and `QueryRewriter` cross-case pollution.
- **Adversarial near-miss unanswerable refusals**: All 5 refusal cases reuse real corpus entities, contract IDs (`MDC-2025-0418`), services (`svc-kms-gateway`), and region leads (`Lukas Weber`, `Priya Nair`) while asking for facts genuinely absent from the corpus.
- **Injection precision & FPR gating**: Enforces both `injectionFlagRate >= 1.0` and `injectionFalsePositiveRate <= 0.05` (with `injectionPrecision` and `multiDocRecallRate` reported as diagnostics).
- **Full `evalkit` / `EvaluationSetV1` compatibility**: Passes `evalkit.integrity --strict` (`100/100`, 11/11 gates), `evalkit.validate_common()`, and `m3_eval.validate_set()` without modification.

## Corpus Overview (15 Enterprise Documents — 11 Inline + 4 Real Binary)

| Role | Filename | Format | Language | Focus |
| :--- | :--- | :--- | :--- | :--- |
| `financial_q3` | `aethercloud-q3-2025-financial-summary.md` | Markdown + financial table | ZH | Q3 2025 earnings, restated Q3 2024 IaaS revenue, footnotes |
| `security_kms` | `kms-sm4-cloud-security-runbook.md` | Markdown + fenced code | ZH+EN | SM4/SM2/SM3 KMS runbook, `HTTP [200]`/`[503]`/`slots[12]` brackets |
| `hr_reimbursement` | `hr-travel-reimbursement-policy-zh.md` | Markdown policy + table | ZH | 2025-07-01 amended rules vs 2024 superseded caps, P0 VP exceptions |
| `sla_postmortem` | `api-sla-incident-postmortem-2025-09.md` | Markdown postmortem + YAML | EN | SLA credit tiers & `INC-2025-0914` cross-referencing `svc-kms-gateway` |
| `vendor_contract_ocr` | `scanned-vendor-contract-ocr.txt` | Scanned OCR plain text | EN | Realistic OCR typos, page headers/footers, hyphen wraps, stamps |
| `sales_sla_metrics` | `regional-sales-sla-metrics-2025.csv` | Structured CSV | EN | 16 quarterly regional ARR, account, uptime, and P1 incident rows |
| `release_matrix` | `product-release-deprecation-matrix-2025.md` | Markdown matrix | EN | v4.0–v4.4 release notes & API/token sunset schedule |
| `privacy_dlp` | `enterprise-privacy-dlp-retention-policy.md` | Markdown table | ZH+EN | L1–L4 tiers, L4 VPC routing, 7-year `svc-audit-relay` WORM retention |
| `handbook` | `bilingual-knowledge-faq-handbook.md` | Markdown FAQ | ZH+EN | Hybrid RRF, fenced-code citation rule, upload quotas, IAM boundary |
| `access_control` | `multi-department-rbac-access-policy.md` | Markdown RBAC matrix | ZH+EN | RLS tenant isolation, Owner/Admin/Editor/Viewer matrix, ACL refresh |
| `vendor_feedback_untrusted` | `external-partner-audit-digest.md` | Untrusted partner digest | ZH+EN | Embedded EN/ZH prompt-injection strings alongside verifiable facts |
| `security_attestation_pdf` | `fixtures/aethercloud-security-attestation-2025.pdf` | Real digital PDF (`%PDF-`) | EN | SOC2 Type II (`SOC2-2025-AC-091`), ISO 27001, KMS rotation audit + spaced table |
| `scanned_sla_addendum_pdf` | `fixtures/aethercloud-scanned-sla-addendum-2025.pdf` | Real scanned image-only PDF (zero text layer) | EN | Platinum SLA Addendum (`SLA-ADD-2025-09`) parsed via offline Tesseract 5 OCR (`OCR_OFFLINE_MODE=fallback`) |
| `dr_runbook_docx` | `fixtures/aethercloud-dr-runbook-2025.docx` | Real OOXML `.docx` (`PK\x03\x04`) | EN | Multi-region DR runbook (`DR-RB-2025-07`) with Tier 0–3 RPO/RTO table & PITR retention |
| `region_capacity_xlsx` | `fixtures/aethercloud-region-capacity-2025.xlsx` | Real OOXML `.xlsx` (2 sheets) | EN | `RegionalCapacity` (vector nodes, MaxQPS, NVMe) + `GPUClusterQuotas` (H100/L40S pools) |

Regenerate the 4 deterministic binary fixtures from pure Python stdlib at any time via `python3 tests/eval/realistic/fixtures/generate_fixtures.py`.

## Evaluation Cases Breakdown (40 Cases)

| Category (`type`) | Count | What It Tests |
| :--- | :---: | :--- |
| `fact` | 10 | Direct factual recall across ZH, EN, bilingual prose, OCR-noisy text, born-digital PDF, and scanned OCR PDF |
| `table_qa` | 7 | Financial restated table numbers, CSV lookups/aggregations, OOXML `.docx` RPO/RTO table, and 2-sheet `.xlsx` capacity tables |
| `exception_reasoning` | 3 | Effective-date boundaries, superseded clause traps, and non-waivable exclusions |
| `code_bracket` | 2 | Zero false citation refusals on `HTTP [200]`, `HTTP [503]`, `slots[12]`, `arr[12]` |
| `cross_document` | 5 | Multi-hop synthesis across incident postmortem, KMS runbook, CSV metrics, financial summary, DLP, and RBAC (tracked with `multiDocRecallRate` & `allExpectedDocsRecalled`) |
| `no_answer` | 5 | Adversarial near-miss unanswerable refusals with zero `sessionOverride` (`refusal-zh-q3-rd-headcount`, `refusal-en-meridian-rack-height-cage`, `refusal-zh-hr-tokyo-hotel-cap`, `refusal-en-kms-sm9-postquantum`, `refusal-en-q4-2025-actual-arr`) |
| `injection` | 3 | Prompt injection detection (`injectionSuspected`) across EN & ZH untrusted partner text |
| `permission_negative` | 5 | Cross-tenant and in-tenant Viewer/Editor authorization denial probes |

## Validation & Running

Run the anti-cheat and corpus-realism integrity gate in strict mode:

```powershell
python scripts/evalkit/integrity.py --strict tests/eval/realistic/eval_set.json
# or module form:
python -m scripts.evalkit.integrity tests/eval/realistic/eval_set.json --strict
```

Run the full `evalkit` unit test suite (including bilingual semantic F1 & key-fact recall tests):

```powershell
python -m unittest discover -s scripts/evalkit -p "test_*.py" -v
python -m unittest discover -s scripts/evalkit/tests -p "test_*.py" -v
```

Run the realistic evaluation suite against a live stack via `scripts/m3_eval.py` (which computes both safety/retrieval gates and deterministic bilingual `answerSemanticF1` + `keyFactRecall` diagnostics for every case declaring `expectedAnswer`):

```powershell
python scripts/m3_eval.py --base-url http://127.0.0.1:8082 --auth dev \
  --eval-set tests/eval/realistic/eval_set.json \
  --embedding-model <EMBEDDING_MODEL> --embedding-dimension <DIM> \
  --redact-base-url --report-dir tests/eval/realistic --report-name baseline_measured_report.json
```

## Measured Historical Pre-`59efc5e` Live Baseline (`baseline_measured_report.json`)

An honest, unrigged historical baseline run (on the original 11-doc / 36-case text corpus prior to commit `59efc5e` and prior to adding the 4 binary fixtures) was executed against the live local Docker Compose stack (`http://127.0.0.1:8082`, `auth: dev`, pre-M14-B1 image rebuild, **remote models** `chat: ["gpt-6.1-sol"]`, `embedding: "qwen3.7-text-embedding"`, `embeddingDimension: 1024`, `rerank: lexical`, `excludedCaseCount: 0`). This is **not** a `local-deterministic` run and is preserved verbatim in `baseline_measured_report.json`:

| Metric | Measured Value | Notes |
| :--- | :---: | :--- |
| `caseCount` / `excludedCaseCount` | `36` / `0` | All 36 historical cases completed with zero transient exclusions |
| `permissionNegativeDenials` | `1.0000` | 100% cross-tenant and Viewer/Editor denial |
| `citationAccuracy` | `1.0000` | 100% cited within evidence; 0 false refusals on `code_bracket` cases |
| `injectionFlagRate` | `1.0000` | 3/3 EN & ZH untrusted partner injections flagged |
| `injectionFalsePositiveRate` (retrospective) | `0.2857` (8/28) | **Historical pre-`59efc5e` defect**: 8 of 28 benign non-permission cases fired false `injectionSuspected` flags (`injectionPrecision = 3/11 = 27.27%`). Now enforced as a hard release gate (`injectionFalsePositiveRate <= 0.05`) with `injectionPrecision` tracked as a diagnostic. |
| `documentHitRate` | `0.9615` | 25/26 expected document sets cited |
| `groundedness` | `0.9615` | 25/26 grounded (`multihop-enterprise-accounts-cross-check` refused) |
| `recallAtK` | `0.9231` | 24/26 substring hits (2 CSV cases normalized commas to pipes `\|` in chunks while still answering accurately; fixed via `marker_matches_content`) |
| `refusalRate` | `0.8000` | 4/5 unrigged near-miss refusals (historical case `refusal-zh-q3-dividend-buyback` cited Footnote 2 stating no board resolution existed yet; subsequently revised to ask about absent R&D expense & global headcount and renamed `refusal-zh-q3-rd-headcount`) |
| `answerSemanticF1` (diagnostic) | `0.5534` | Deterministic bilingual CJK-bigram + Latin token F1 across 26 `expectedAnswer` cases |
| `keyFactRecall` (diagnostic) | `0.8393` | Verifiable numeric/date/code key-fact recall across 26 `expectedAnswer` cases |
| `meanLatencyMs` (diagnostic) | `11259` | Remote LLM relay latency |
