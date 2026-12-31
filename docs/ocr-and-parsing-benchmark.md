# OCR & Document Parsing Selection Guide (B7a-3)

This guide is a candid architecture reference for choosing, configuring, and benchmarking document parsing and OCR pipelines in **RAG Platform**—specifically for regulated **finance** and **healthcare** deployments with mixed digital, scanned, stamped, and table-heavy corpora.

> **Honesty note**: This document summarizes architectural trade-offs and expected operational characteristics across parsing tiers. It does **not** publish fabricated or third-party benchmark scores. Use `scripts/b7a_corpus_benchmark.py` in `--mode live` against your own representative scanned corpus to establish procurement and release gates.

---

## 1. Architecture Tiers at a Glance

RAG Platform separates **safe local parsing** (`services/docreader`), **vision/offline OCR execution**, **columnar table analytics** (`services/tablehouse`), and **optional heavy layout routing** (`ParserRouter` -> `EXTERNAL_PARSER_PROVIDER`):

| Tier / Profile | Engine Stack | Best Corpus Fit | Scan / Table / Stamp Accuracy | Compute & Cost | Air-Gap & PHI/Compliance | Tablehouse Synergy |
| --- | --- | --- | --- | --- | --- | --- |
| **1. Native DocReader** | `pypdf` (streaming disk-path), `pypdfium2` (isolated), OOXML/WPS/CSV/HTML/MD | Born-digital PDFs, DOCX, XLSX, CSV, PPTX, domestic WPS (`.wps`/`.et`/`.dps`) | Digital text & spreadsheets: exact; pure scans: requires OCR tier | CPU-only; lowest RAM via disk-path streaming & zero heap duplication | 100% air-gapped, read-only container sandbox | **Highest**: streams XLSX/CSV/WPS `.et` and clean PDF tables directly into S3 Parquet + DuckDB SQL (`tablehouse`) |
| **2. Air-Gapped Offline CPU OCR** (`local_offline_tesseract` / `local_offline_rapidocr`) | Baked Apache-2.0 **Tesseract 5** (`chi_sim+eng`) and optional **RapidOCR ONNX** (`INSTALL_RAPIDOCR=1`), subprocess-isolated | Pure-intranet scanned memos, contracts, policies, clean printed clinical notes | Clean CJK/Latin prose: solid (RapidOCR stronger on CJK than Tesseract); dense borderless tables & heavy red stamps: moderate-to-weak | CPU-only; zero per-token API cost; predictable latency per page | **Strictest air-gap**: zero network egress, zero external model endpoints, zero runtime weight downloads | **Low–Moderate**: produces flat reading-order text; complex scanned tables rarely recover exact row/column schemas |
| **3. VLM OCR** (`vlm`) | `OCR_VISION_MODEL` (`ocr` / `describe` / `layout` prompts) via OpenAI-compatible API or self-hosted vLLM/SGLang | Mixed prose + diagrams, stamped invoices, complex charts, handwritten annotations, irregular forms | Strong semantic understanding, seal/watermark tolerance, diagram description; occasional numeric hallucination on tiny low-DPI tables | GPU (self-hosted) or per-image API tokens; highest p50/p95 latency per page | External SaaS API requires egress/DLP review; **private VPC vLLM/SGLang** satisfies air-gap & PHI rules | **Moderate**: `layout` mode emits Markdown tables; verify exact decimal cells on financial statements before SQL analytics |
| **4. External Heavy Layout Parsers** (`external_mineru` / `external_docling` / PaddleOCR-VL) | `ParserRouter` (`EXTERNAL_PARSER_PROVIDER=mineru\|docling\|generic_layout`) with automatic fallback to local `docreader` | Multi-column regulatory PDFs, merged-header financial statements, dense pathology/lab tables, academic & clinical PDFs | **Highest layout & table-structure fidelity** (multi-level merged cells, reading order, formulas, rotated scans); PaddleOCR-VL / MinerU excel on CJK + stamps | Dedicated GPU node(s) (16–24 GB VRAM typical for high throughput) + extra sidecar ops footprint | Self-hostable inside air-gapped VPC; enforced via `MODEL_EGRESS_MODE` + egress allowlist | **High**: structured Markdown/HTML table outputs preserve headers and cell alignment for chunking and downstream table workflows |

---

## 2. Domain Playbooks: Finance vs. Healthcare

### Finance Scanned Corpora
Typical artifacts: audited annual reports, bond prospectuses, bank statements, stamped VAT invoices, loan agreements, regulatory filings.

- **Hard failure modes**:
  1. **Decimal & comma corruption** (`128,450.60` misread as `12845060` or `128,45O.60`) breaks downstream numeric Q&A and citations.
  2. **Merged multi-row headers & multi-column footnotes** collapse into misaligned rows under plain text OCR.
  3. **Red official seals & diagonal watermarks** degrade pure CPU Tesseract accuracy significantly.
- **Recommended production stack**:
  - **High-accuracy private GPU / hybrid**: `EXTERNAL_PARSER_PROVIDER=mineru` (or `generic_layout` fronting **PaddleOCR-VL**) for `.pdf`, paired with `EXTERNAL_PARSER_FALLBACK_TO_LOCAL=true` and `OCR_OFFLINE_MODE=fallback` (`OCR_OFFLINE_ENGINE=auto`, RapidOCR + Tesseract).
  - **No dedicated parser cluster, VLM available**: Native DocReader + `OCR_VISION_MODEL` (self-hosted Qwen-VL / InternVL or approved private endpoint) + `OCR_OFFLINE_MODE=fallback` so transient VLM outages degrade gracefully instead of stalling ingestion.
  - **Pure CPU air-gapped bank intranet**: Build DocReader with `INSTALL_RAPIDOCR=1`, set `OCR_OFFLINE_MODE=only` and `OCR_OFFLINE_ENGINE=auto` (RapidOCR primary, automatic in-call fallback to Tesseract), and keep the UI **OCR Review & Single-Page Retry Drawer** enabled for high-value stamped pages.
  - **Tablehouse rule**: Keep born-digital Excel/CSV/WPS `.et` ledgers routed through **Native DocReader** (do **not** route `.xlsx`/`.csv`/`.et` to external PDF layout parsers!) so full million-row tables stream untouched into `tablehouse` Parquet/DuckDB with exact row-level citations.

### Healthcare Scanned Corpora
Typical artifacts: scanned discharge summaries, lab panels, pathology/IHC reports, clinical trial protocols, medical device IFUs, historical paper charts.

- **Hard failure modes**:
  1. **Mixed CJK diagnoses + Latin/numeric clinical tokens** (`HbA1c`, `eGFR`, `ICD-10: E11.4`, `mL/min/1.73m2`, `500mg BID`) suffer high substitution rates if language packs or tokenizers drop Latin subscripts/units.
  2. **Strict PHI / zero-egress governance**: sending patient records to public SaaS VLM APIs is normally prohibited.
  3. **Lab reference-range tables**: shifting one cell left/right pairs a patient value with the wrong analyte or reference range—a clinical safety hazard.
- **Recommended production stack**:
  - **Zero-egress hospital intranet (CPU-only)**: `OCR_OFFLINE_MODE=only`, `OCR_OFFLINE_ENGINE=auto` (`INSTALL_RAPIDOCR=1` + baked `chi_sim+eng` Tesseract), `MODEL_EGRESS_MODE=enforce` with empty external allowlist.
  - **Zero-egress hospital intranet (VPC GPU available)**: Self-hosted **Docling** or **MinerU** (`EXTERNAL_PARSER_PROVIDER=docling|mineru`, `EXTERNAL_PARSER_EXTENSIONS=.pdf`) or private VPC VLM (`OCR_VISION_MODEL`) on internal GPU nodes, with `OCR_OFFLINE_MODE=fallback` and `EXTERNAL_PARSER_FALLBACK_TO_LOCAL=true`.
  - **Clinical QA safeguard**: Always enforce RAG Platform's citation validation & refusal gates alongside page-level `ocr_cache` review rather than trusting unverified free-form OCR prose on critical clinical tables.

---

## 3. Native C++ Isolation & Streaming Memory Hardening (M14-B5)

Native PDFium (`pypdfium2`) and ONNX Runtime (`rapidocr-onnxruntime`) execute untrusted C++ code against adversarial or malformed enterprise PDFs. DocReader hardens both CPU and memory blast radius by default:

1. **Subprocess Isolation (`DOCREADER_ISOLATE_NATIVE_WORKERS=true`, default)**:
   - PDFium page inspection/rendering (`inspect_pdf_page_count_from_path`, `render_pdf_page_from_path`) and RapidOCR inference (`rapidocr_recognize_bytes`) execute inside clean `multiprocessing` `spawn` child processes with bounded IPC reads and a per-call timeout (`DOCREADER_NATIVE_WORKER_TIMEOUT_SECONDS=30`).
   - **Crash containment**: A C++ `SIGSEGV`, abort, or OOM kill in PDFium or ONNX Runtime terminates only the ephemeral child process, returning a structured `RuntimeError("isolated native worker crashed (exitcode=...)")` while keeping the gRPC server and concurrent parses completely healthy.
   - **Hang containment**: On timeout, DocReader executes `terminate()` -> `0.5s` grace -> `kill()` -> `join()`, reaping stuck C++ threads with zero lock or semaphore leaks.
   - **Automatic OCR resilience**: Under `OCR_OFFLINE_ENGINE=auto`, if an isolated RapidOCR worker crashes or times out, DocReader automatically falls back in-call to baked **Tesseract 5** within the remaining deadline.
2. **Streaming Disk-Path PDF Reading**:
   - When handling spooled uploads (`ParseDocumentStream`, `ParseDocumentBlocks`, `RenderPage`), `parse_pdf` and `render_pdf_page` pass the spool file path directly to both `pypdf.PdfReader` (via binary file handle) and PDFium (`FPDF_LoadDocument` inside the isolated child), eliminating duplicate 150 MiB in-heap `bytes` copies in Python.
3. **Health & Readiness Visibility**:
   - `GET /healthz` and `GET /readyz` expose `"isolate_native_workers": true|false`, `"offline_ocr_engines"`, and `"stalled_producers"`.

---

## 4. Reference Deployment Configurations

### Profile A — Pure Air-Gapped CPU Intranet (Zero GPU, Zero Egress)
```bash
# Build docreader with optional RapidOCR ONNX baked in (or omit for slim Tesseract-only):
# docker build --build-arg INSTALL_RAPIDOCR=1 -f services/docreader/Dockerfile .
DOCREADER_ISOLATE_NATIVE_WORKERS=true
DOCREADER_NATIVE_WORKER_TIMEOUT_SECONDS=30
OCR_OFFLINE_MODE=only
OCR_OFFLINE_ENGINE=auto          # RapidOCR primary -> automatic Tesseract fallback
OCR_OFFLINE_LANGUAGES=chi_sim+eng
EXTERNAL_PARSER_PROVIDER=none
```

### Profile B — VLM OCR + Offline CPU Fallback
```bash
DOCREADER_ISOLATE_NATIVE_WORKERS=true
CHAT_SOURCE=remote
OCR_VISION_MODEL=qwen-vl-max     # or private VPC vLLM/SGLang vision model ID
OCR_OFFLINE_MODE=fallback        # falls back to isolated RapidOCR/Tesseract on VLM error/timeout
OCR_OFFLINE_ENGINE=auto
OCR_OFFLINE_LANGUAGES=chi_sim+eng
EXTERNAL_PARSER_PROVIDER=none
```

### Profile C — Heavy Layout Parser (MinerU / Docling / PaddleOCR-VL) + Local Sandbox Fallback
```bash
DOCREADER_ISOLATE_NATIVE_WORKERS=true
EXTERNAL_PARSER_PROVIDER=mineru  # mineru | docling | generic_layout (e.g. PaddleOCR-VL gateway)
EXTERNAL_PARSER_ENDPOINT=http://mineru-svc.internal:8000/parse
EXTERNAL_PARSER_EXTENSIONS=.pdf  # keep .xlsx/.csv/.et/.docx on native DocReader + Tablehouse!
EXTERNAL_PARSER_TIMEOUT_SECONDS=120
EXTERNAL_PARSER_FALLBACK_TO_LOCAL=true
OCR_OFFLINE_MODE=fallback
```

---

## 5. B7a-3 Scanned Corpus Benchmark Runbook

Use `scripts/b7a_corpus_benchmark.py` (zero external dependencies; Python 3 stdlib only) to measure real accuracy, table fidelity, latency, and fallback rates on your own corpus before selecting a production tier.

### 5.1 Verify Harness Offline (Zero API Keys / Zero Stack)
```bash
# 1. Run built-in unit tests (CER, CJK/Latin token F1, table cell/structure F1,
#    pure-Python Zhang-Shasha TEDS/TEDS-Struct, real binary corpus manifest checks,
#    p50/p95, local-docreader stub, and live mock-HTTP)
python3 scripts/b7a_corpus_benchmark.py --self-test

# 2. Run deterministic offline dry-run across all 5 profiles and emit JSON + Markdown reports
python3 scripts/b7a_corpus_benchmark.py \
  --mode dry-run \
  --out /tmp/b7a3-dry-run
```

### 5.2 Deterministic Real Binary Corpus & Direct `--mode local-docreader`
The repository includes a compact, deterministic, pure-stdlib real binary corpus under `tests/eval/b7a_corpus/` (`corpus_manifest.json`, reproducible via `python3 tests/eval/b7a_corpus/generate_corpus.py`):

| File | Format | What It Exercises |
| --- | --- | --- |
| `digital_financial_report.pdf` | 2-page born-digital PDF (Base-14 Helvetica/Courier) | Multi-page digital text + aligned spaced-column financial & covenant tables (`pdf_parser._try_parse_spaced_table`) |
| `scanned_invoice_ocr.pdf` | 1-page image-only scanned PDF (zero `/Type1` font / `Tj` text layer) | Full-page PDFium rendering + offline Tesseract 5 OCR on crisp 200 DPI Latin/numeric invoice prose and table |
| `governance_policy_table.docx` | Real OOXML `.docx` | Headings, body paragraphs, and merged-cell table (`w:gridSpan` + `w:vMerge`) evaluated against spanned HTML ground truth |
| `regional_ledger.xlsx` | Real OOXML `.xlsx` (2 sheets) | Multi-sheet table extraction (`FinancialSummary` + `SLAMetrics`) exercising multi-table TEDS matching without flattening |

Run real local parsing and offline CPU OCR directly against `services/docreader` (no API server or external API keys required; sets `mode: "local-docreader"` and `is_synthetic_dry_run: false`):

```bash
# Inside the built docreader container (includes pypdf, pypdfium2, Pillow, Tesseract 5):
docker run --rm -v "$(pwd)":/src -v /tmp:/out -w /src --entrypoint python docker-compose-docreader:latest \
  scripts/b7a_corpus_benchmark.py \
  --mode local-docreader \
  --corpus-dir tests/eval/b7a_corpus \
  --out /out/b7a3-local-docreader
```

### 5.3 Prepare a Custom Corpus Manifest (`corpus_manifest.json`)
Store de-identified scanned PDFs/images/Office files and their human-verified ground truth locally (never commit customer PHI/financial documents to git). Both snake_case (`ground_truth_text`, `ground_truth_tables`) and camelCase (`expectedText`, `expectedTables` with HTML `<table>` / pipe reference tables for TEDS) are supported:

```json
{
  "name": "acme-finance-healthcare-b7a3-v1",
  "documents": [
    {
      "id": "audit-2026-p1-3",
      "file": "pdfs/audit_2026_scan.pdf",
      "mime_type": "application/pdf",
      "domain": "finance",
      "category": "scanned_table_cjk_latin",
      "page_count": 3,
      "ground_truth_text_file": "gt/audit_2026_scan.txt",
      "expectedTables": [
        "<table><thead><tr><th>会计科目</th><th>2026年期末余额(万元)</th></tr></thead><tbody><tr><td>货币资金</td><td>128,450.60</td></tr></tbody></table>"
      ]
    }
  ]
}
```

### 5.4 Benchmark One or Multiple Live Stacks (`--mode live`)
```bash
# Single live endpoint (e.g. dev quickstart or staging stack configured for one profile)
python3 scripts/b7a_corpus_benchmark.py \
  --mode live \
  --profiles local_offline_tesseract \
  --base-url http://localhost:8082/api/v1 \
  --corpus-manifest /data/b7a3/corpus_manifest.json \
  --auth dev \
  --out /tmp/b7a3-tesseract

# Side-by-side comparison across multiple live deployments (API-key auth)
python3 scripts/b7a_corpus_benchmark.py \
  --mode live \
  --profile-url local_offline_tesseract=https://ocr-tess.internal/api/v1 \
  --profile-url local_offline_rapidocr=https://ocr-rapid.internal/api/v1 \
  --profile-url vlm=https://ocr-vlm.internal/api/v1 \
  --profile-url external_mineru=https://ocr-mineru.internal/api/v1 \
  --profile-url external_docling=https://ocr-docling.internal/api/v1 \
  --corpus-manifest /data/b7a3/corpus_manifest.json \
  --auth api-key \
  --api-key "$RAG_API_KEY" \
  --out /tmp/b7a3-live-comparison
```

### 5.5 Metric Definitions & Suggested Enterprise Go-Live Gates

| Metric | Definition | Suggested Baseline Gate (Adjust per Domain) |
| --- | --- | --- |
| `mean_cer` | Whitespace-normalized Levenshtein Character Error Rate across corpus | Finance/Healthcare prose: `<= 0.05` (VLM/Heavy) / `<= 0.12` (CPU-only) |
| `mean_cjk_latin_token_f1` | Multiset F1 over individual CJK characters + Latin/numeric/decimal tokens | `>= 0.92` (VLM/Heavy) / `>= 0.85` (CPU-only) |
| `mean_table_cell_f1` | Multiset F1 over normalized cells extracted from pipe/HTML tables (table docs only) | Finance statements / lab panels: `>= 0.85`; route to MinerU/Docling/VLM if `< 0.75` |
| `mean_table_structure_f1` | Positional `(row, col, cell)` and row/column adjacency F1 (penalizes swapped columns/rows even when cell bag matches) | `>= 0.80` for clean digital/unmerged tables |
| `mean_table_teds` | True PubTabNet structural **TEDS** (`1 - ZhangShashaTED(T_a, T_b) / max(|T_a|, |T_b|)`) over HTML (`colspan`/`rowspan`) & Markdown/pipe table trees with per-table bipartite matching (never flattens multi-table docs) | `>= 0.85` overall; `>= 0.90` on heavy layout parsers (MinerU/Docling/VLM) for merged-header statements |
| `mean_table_teds_struct` | Structure-only **TEDS-Struct** (zero cell-text substitution cost; isolates HTML/grid topology and `colspan`/`rowspan` fidelity from OCR character typos) | `>= 0.90` (separates layout collapse from character-level OCR noise) |
| `latency_p50_ms_per_page` / `latency_p95_ms_per_page` | End-to-end ingestion (or local DocReader) wall-clock latency divided by document `page_count` | Size worker pool so `p95` meets SLA under peak batch upload |
| `failure_rate` | Fraction of documents failing (`FAILED`/`TIMEOUT`) or returning empty text | `<= 0.01` (target `0.00` with `OCR_OFFLINE_MODE=fallback`) |
| `fallback_rate` | Fraction of documents triggering engine downgrade (e.g. MinerU -> local, VLM -> offline, RapidOCR -> Tesseract) | Monitor trend; sustained `> 0.05` indicates upstream GPU/VLM capacity or timeout issue |
