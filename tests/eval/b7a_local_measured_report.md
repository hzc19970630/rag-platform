# B7a-3 Scanned Corpus Benchmark Report

- **Schema**: `B7aCorpusBenchmarkReportV1`
- **Mode**: `local-docreader` (`synthetic_dry_run=false`)
- **Generated (UTC)**: `2026-12-31T11:21:24Z`
- **Corpus**: `b7a-multiformat-real-binary-corpus-v1` (4 docs, 6 pages, 4 table docs, domains: finance, governance)

> LOCAL DOCREADER MEASUREMENT: Metrics were measured directly against services/docreader native parsers and offline CPU OCR engines on the configured binary corpus at run time.

## Profile Comparison

| Profile | Tier | CER (lower better) | CJK/Latin Token F1 | Table Cell F1 | Table Struct F1 | TEDS | TEDS-Struct | p50 ms/page | p95 ms/page | Failure Rate | Fallback Rate |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| `local_offline_tesseract` | `offline_cpu` | 0.0000 | 1.0000 | 0.9833 | 0.8801 | 0.9524 | 0.9524 | 2.0 | 381.5 | 0.0% | 0.0% |

## Per-Document Breakdown

| Profile | Document | Domain | Pages | Status | CER | Token F1 | Table F1 | Struct F1 | TEDS | TEDS-Struct | ms/page | Fallback |
| --- | --- | --- | ---: | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| `local_offline_tesseract` | `digital_financial_report.pdf` | finance | 2 | `EVIDENCE_READY` | 0.0000 | 1.0000 | 1.0000 | 1.0000 | 1.0000 | 1.0000 | 2.0 | no |
| `local_offline_tesseract` | `scanned_invoice_ocr.pdf` | finance | 1 | `EVIDENCE_READY` | 0.0000 | 1.0000 | 1.0000 | 1.0000 | 1.0000 | 1.0000 | 508.0 | no |
| `local_offline_tesseract` | `governance_policy_table.docx` | governance | 1 | `EVIDENCE_READY` | 0.0000 | 1.0000 | 0.9333 | 0.5205 | 0.8095 | 0.8095 | 2.2 | no |
| `local_offline_tesseract` | `regional_ledger.xlsx` | finance | 2 | `EVIDENCE_READY` | 0.0000 | 1.0000 | 1.0000 | 1.0000 | 1.0000 | 1.0000 | 0.7 | no |
