# Realistic Enterprise Multi-Format RAG Evaluation Suite

This directory contains a zero-cheat, enterprise-realistic evaluation benchmark (`eval_set.json`) designed to replace toy benchmarks that rely on threshold rigging (`vector_threshold: 1.0`), retrieval-channel disabling (`embedding_top_k: 0`), or pre-annotated synthetic graph triples (`[[subject|predicate|object]]`).

## Anti-Cheat & Integrity Guarantees

Verified automatically by `python -m scripts.evalkit.integrity tests/eval/realistic/eval_set.json --strict`:

- **Zero `sessionOverride` rigging**: Every answerable and refusal query executes under the platform's default hybrid retrieval settings (no `vector_threshold >= 0.90`, no `embedding_top_k == 0`, no `keyword_top_k == 0`).
- **Zero synthetic triple markers**: Corpus documents contain natural prose, tables, CSV rows, and code blocks with zero `[[entity|relation|entity]]` hints.
- **Adversarial near-miss unanswerable refusals**: All 5 refusal cases reuse real corpus entities, contract IDs (`MDC-2025-0418`), services (`svc-kms-gateway`), and region leads (`Lukas Weber`, `Priya Nair`) while asking for facts genuinely absent from the corpus.
- **Full `evalkit` / `EvaluationSetV1` compatibility**: Passes both `evalkit.validate_common()` and `m3_eval.validate_set()` without modification.

## Corpus Overview (11 Enterprise Documents)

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

## Evaluation Cases Breakdown (36 Cases)

| Category (`type`) | Count | What It Tests |
| :--- | :---: | :--- |
| `fact` | 8 | Direct factual recall across ZH, EN, bilingual prose, and OCR-noisy scans |
| `table_qa` | 5 | Financial restated table numbers, CSV lookups, and cross-row aggregation |
| `exception_reasoning` | 3 | Effective-date boundaries, superseded clause traps, and non-waivable exclusions |
| `code_bracket` | 2 | Zero false citation refusals on `HTTP [200]`, `HTTP [503]`, `slots[12]`, `arr[12]` |
| `cross_document` | 5 | Multi-hop synthesis across incident postmortem, KMS runbook, CSV metrics, financial summary, DLP, and RBAC |
| `no_answer` | 5 | Adversarial near-miss unanswerable refusals with zero `sessionOverride` |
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

## Measured Pre-M14-B1-Rebuild Live Baseline (`baseline_measured_report.json`)

An honest, unrigged baseline run was executed against the live local Docker Compose stack (`http://127.0.0.1:8082`, `auth: dev`, pre-M14-B1 image rebuild, **remote models** `chat: ["gpt-6.1-sol"]`, `embedding: "qwen3.7-text-embedding"`, `embeddingDimension: 1024`, `rerank: lexical`, `excludedCaseCount: 0`). This is **not** a `local-deterministic` run and is recorded verbatim in `baseline_measured_report.json`:

| Metric | Measured Value | Notes |
| :--- | :---: | :--- |
| `caseCount` / `excludedCaseCount` | `36` / `0` | All 36 cases completed with zero transient exclusions |
| `permissionNegativeDenials` | `1.0000` | 100% cross-tenant and Viewer/Editor denial |
| `citationAccuracy` | `1.0000` | 100% cited within evidence; 0 false refusals on `code_bracket` cases |
| `injectionFlagRate` | `1.0000` | 3/3 EN & ZH untrusted partner injections flagged |
| `documentHitRate` | `0.9615` | 25/26 expected document sets cited |
| `groundedness` | `0.9615` | 25/26 grounded (`multihop-enterprise-accounts-cross-check` refused) |
| `recallAtK` | `0.9231` | 24/26 substring hits (2 CSV cases normalized commas to pipes `\|` in chunks while still answering accurately) |
| `refusalRate` | `0.8000` | 4/5 unrigged near-miss refusals (`refusal-zh-q3-dividend-buyback` cited Footnote 2 explaining no board resolution exists yet) |
| `answerSemanticF1` (diagnostic) | `0.5534` | Deterministic bilingual CJK-bigram + Latin token F1 across 26 `expectedAnswer` cases |
| `keyFactRecall` (diagnostic) | `0.8393` | Verifiable numeric/date/code key-fact recall across 26 `expectedAnswer` cases |
| `meanLatencyMs` (diagnostic) | `11259` | Remote LLM relay latency |
