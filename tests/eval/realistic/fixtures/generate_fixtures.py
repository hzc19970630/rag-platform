#!/usr/bin/env python3
"""Deterministic pure-stdlib generator for tests/eval/realistic/fixtures/.

Generates 4 compact, real binary enterprise fixtures for the realistic RAG
evaluation suite:
  1. aethercloud-security-attestation-2025.pdf  (born-digital PDF)
  2. aethercloud-scanned-sla-addendum-2025.pdf  (image-only scanned PDF, zero text layer)
  3. aethercloud-dr-runbook-2025.docx           (OOXML Word document with RPO/RTO table)
  4. aethercloud-region-capacity-2025.xlsx      (OOXML Excel workbook, 2 sheets)

Usage:
    python3 tests/eval/realistic/fixtures/generate_fixtures.py
"""

from __future__ import annotations

import importlib.util
from pathlib import Path
import sys

FIXTURES_DIR = Path(__file__).resolve().parent
REPO_ROOT = FIXTURES_DIR.parents[3]


def _load_b7a_builders():
    builder_path = REPO_ROOT / "tests" / "eval" / "b7a_corpus" / "generate_corpus.py"
    spec = importlib.util.spec_from_file_location("b7a_corpus_builders", str(builder_path))
    assert spec is not None and spec.loader is not None
    mod = importlib.util.module_from_spec(spec)
    sys.modules["b7a_corpus_builders"] = mod
    spec.loader.exec_module(mod)
    return mod


def build_dr_runbook_docx(deterministic_zip) -> bytes:
    content_types = (
        '<?xml version="1.0" encoding="UTF-8"?>\n'
        '<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">\n'
        '  <Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/>\n'
        '  <Default Extension="xml" ContentType="application/xml"/>\n'
        '  <Override PartName="/word/document.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.document.main+xml"/>\n'
        '  <Override PartName="/word/styles.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.styles+xml"/>\n'
        "</Types>\n"
    )
    root_rels = (
        '<?xml version="1.0" encoding="UTF-8"?>\n'
        '<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">\n'
        '  <Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="word/document.xml"/>\n'
        "</Relationships>\n"
    )
    word_rels = (
        '<?xml version="1.0" encoding="UTF-8"?>\n'
        '<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">\n'
        '  <Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/styles" Target="styles.xml"/>\n'
        "</Relationships>\n"
    )
    styles_xml = (
        '<?xml version="1.0" encoding="UTF-8"?>\n'
        '<w:styles xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">\n'
        '  <w:style w:type="paragraph" w:styleId="Heading1"><w:name w:val="heading 1"/><w:pPr><w:outlineLvl w:val="0"/></w:pPr></w:style>\n'
        '  <w:style w:type="paragraph" w:styleId="Heading2"><w:name w:val="heading 2"/><w:pPr><w:outlineLvl w:val="1"/></w:pPr></w:style>\n'
        "</w:styles>\n"
    )
    document_xml = (
        '<?xml version="1.0" encoding="UTF-8" standalone="yes"?>\n'
        '<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">\n'
        "  <w:body>\n"
        '    <w:p><w:pPr><w:pStyle w:val="Heading1"/></w:pPr><w:r><w:t>AetherCloud Multi-Region Disaster Recovery Runbook 2025</w:t></w:r></w:p>\n'
        "    <w:p><w:r><w:t>Document Reference DR-RB-2025-07 governs regional failover procedures, backup verification, and Recovery Point Objective (RPO) and Recovery Time Objective (RTO) commitments across all production clusters.</w:t></w:r></w:p>\n"
        '    <w:p><w:pPr><w:pStyle w:val="Heading2"/></w:pPr><w:r><w:t>1. Service Tier RPO and RTO Targets</w:t></w:r></w:p>\n'
        "    <w:p><w:r><w:t>Every regional cluster enforces synchronous WAL replication inside availability zones and continuous encrypted object backup to a secondary in-jurisdiction disaster recovery site.</w:t></w:r></w:p>\n"
        "    <w:tbl>\n"
        "      <w:tr>\n"
        "        <w:tc><w:p><w:r><w:t>Service Tier</w:t></w:r></w:p></w:tc>\n"
        "        <w:tc><w:p><w:r><w:t>RPO Target</w:t></w:r></w:p></w:tc>\n"
        "        <w:tc><w:p><w:r><w:t>RTO Target</w:t></w:r></w:p></w:tc>\n"
        "        <w:tc><w:p><w:r><w:t>Failover Mode</w:t></w:r></w:p></w:tc>\n"
        "        <w:tc><w:p><w:r><w:t>Drill Cadence</w:t></w:r></w:p></w:tc>\n"
        "      </w:tr>\n"
        "      <w:tr>\n"
        "        <w:tc><w:p><w:r><w:t>Tier-0 Identity and KMS Control Plane</w:t></w:r></w:p></w:tc>\n"
        "        <w:tc><w:p><w:r><w:t>0 seconds</w:t></w:r></w:p></w:tc>\n"
        "        <w:tc><w:p><w:r><w:t>5 minutes</w:t></w:r></w:p></w:tc>\n"
        "        <w:tc><w:p><w:r><w:t>Active-Active Quorum</w:t></w:r></w:p></w:tc>\n"
        "        <w:tc><w:p><w:r><w:t>Monthly</w:t></w:r></w:p></w:tc>\n"
        "      </w:tr>\n"
        "      <w:tr>\n"
        "        <w:tc><w:p><w:r><w:t>Tier-1 PostgreSQL and Vector Index</w:t></w:r></w:p></w:tc>\n"
        "        <w:tc><w:p><w:r><w:t>60 seconds</w:t></w:r></w:p></w:tc>\n"
        "        <w:tc><w:p><w:r><w:t>15 minutes</w:t></w:r></w:p></w:tc>\n"
        "        <w:tc><w:p><w:r><w:t>Warm Standby Promotion</w:t></w:r></w:p></w:tc>\n"
        "        <w:tc><w:p><w:r><w:t>Quarterly</w:t></w:r></w:p></w:tc>\n"
        "      </w:tr>\n"
        "      <w:tr>\n"
        "        <w:tc><w:p><w:r><w:t>Tier-2 Document Object Storage</w:t></w:r></w:p></w:tc>\n"
        "        <w:tc><w:p><w:r><w:t>5 minutes</w:t></w:r></w:p></w:tc>\n"
        "        <w:tc><w:p><w:r><w:t>30 minutes</w:t></w:r></w:p></w:tc>\n"
        "        <w:tc><w:p><w:r><w:t>Async Bucket Replication</w:t></w:r></w:p></w:tc>\n"
        "        <w:tc><w:p><w:r><w:t>Quarterly</w:t></w:r></w:p></w:tc>\n"
        "      </w:tr>\n"
        "      <w:tr>\n"
        "        <w:tc><w:p><w:r><w:t>Tier-3 Tablehouse Parquet Analytics</w:t></w:r></w:p></w:tc>\n"
        "        <w:tc><w:p><w:r><w:t>15 minutes</w:t></w:r></w:p></w:tc>\n"
        "        <w:tc><w:p><w:r><w:t>60 minutes</w:t></w:r></w:p></w:tc>\n"
        "        <w:tc><w:p><w:r><w:t>Cold Rebuild From S3</w:t></w:r></w:p></w:tc>\n"
        "        <w:tc><w:p><w:r><w:t>Semi-Annual</w:t></w:r></w:p></w:tc>\n"
        "      </w:tr>\n"
        "    </w:tbl>\n"
        '    <w:p><w:pPr><w:pStyle w:val="Heading2"/></w:pPr><w:r><w:t>2. Failover Authorization and PITR Verification</w:t></w:r></w:p>\n'
        "    <w:p><w:r><w:t>Regional failover declarations require joint sign-off from the Incident Commander and Site Reliability Engineering Director via the break-glass channel. Point-in-Time Recovery (PITR) WAL archives are retained for 35 days and verified by automated restore drills every Sunday at 02:00 UTC.</w:t></w:r></w:p>\n"
        "  </w:body>\n"
        "</w:document>\n"
    )
    return deterministic_zip({
        "[Content_Types].xml": content_types,
        "_rels/.rels": root_rels,
        "word/_rels/document.xml.rels": word_rels,
        "word/styles.xml": styles_xml,
        "word/document.xml": document_xml,
    })


def generate_all(out_dir: Path = FIXTURES_DIR) -> None:
    out_dir.mkdir(parents=True, exist_ok=True)
    builders = _load_b7a_builders()

    # 1. Digital PDF: Security & Compliance Attestation 2025
    attestation_pages = [
        [
            (54, 742, "AetherCloud Security and Compliance Attestation 2025", "F1", 14),
            (54, 714, "Independent Auditor: Vanguard Assurance LLP (Audit ID: SOC2-2025-AC-091)", "F1", 10),
            (54, 696, "Observation Period: 2024-10-01 through 2025-09-30 (Zero Qualified Exceptions)", "F1", 10),
            (54, 668, "1. Certification and Control Attestation Summary", "F1", 12),
            (54, 646, "AetherCloud Technologies Inc. completed annual independent examinations covering", "F1", 10),
            (54, 632, "SOC 2 Type II Trust Services Criteria, ISO/IEC 27001:2022, and KMS encryption", "F1", 10),
            (54, 618, "controls across cn-east-1, cn-north-1, ap-southeast-1, and eu-central-1.", "F1", 10),
            (54, 574, "Framework      CertificateID          ValidUntil    Findings", "F2", 10),
            (54, 558, "SOC2-Type-II   SOC2-2025-AC-091       2026-09-30    0-Qualified", "F2", 10),
            (54, 542, "ISO-27001      ISO27001-2025-8824     2028-06-15    0-Major", "F2", 10),
            (54, 526, "ISO-27701      ISO27701-2025-4410     2028-06-15    0-Major", "F2", 10),
            (54, 510, "CSA-STAR-L2    CSASTAR-2025-773       2027-09-30    0-Open", "F2", 10),
            (54, 464, "2. Cryptographic Key Rotation Verification", "F1", 12),
            (54, 442, "Auditors sampled 48 production key rotation events inside svc-kms-gateway and", "F1", 10),
            (54, 428, "confirmed 100% adherence to the 90-day automated KEK rotation policy, 365-day", "F1", 10),
            (54, 414, "DECRYPT_ONLY retention window, and FIPS 140-3 Level 3 HSM boundary isolation.", "F1", 10),
            (54, 386, "Signed: Elena Rostova, Lead Audit Partner, Vanguard Assurance LLP (2025-10-12).", "F1", 10),
        ]
    ]
    (out_dir / "aethercloud-security-attestation-2025.pdf").write_bytes(
        builders.build_digital_pdf(attestation_pages)
    )

    # 2. Scanned Image-Only PDF: SLA Addendum 2025 (ZERO /Type1 font or Tj operators)
    scanned_sla_lines = [
        "AetherCloud Enterprise SLA Addendum 2025",
        "Addendum ID: SLA-ADD-2025-09  Effective: 2025-10-01",
        "Scope: Enterprise Platinum Dedicated Inference Clusters",
        "",
        "Section 1. Emergency Severity-0 Response Commitment",
        "For Severity-0 total regional unavailability events, AetherCloud",
        "assigns a dedicated incident war room within 10 minutes and",
        "provides executive status updates every 20 minutes until resolved.",
        "",
        "Section 2. Dedicated Failover Credit Schedule",
        "Availability Band | Monthly Credit | Escalation Owner",
        "99.95% to 99.989% | 15% Credit | Regional SRE Lead",
        "99.50% to 99.949% | 35% Credit | VP Engineering",
        "Below 99.50% | 60% Credit | Chief Operations Officer",
        "",
        "Section 3. HSM Standby Synchronization",
        "Dedicated Platinum HSM partitions replicate wrapped key metadata",
        "every 15 seconds across paired availability zones.",
        "Countersigned: Claire Lin (AetherCloud) / Marcus Vance (Client)",
    ]
    scanned_pdf = builders.build_scanned_image_pdf([scanned_sla_lines])
    assert b"/Type1" not in scanned_pdf and b" Tj" not in scanned_pdf and b"/BaseFont" not in scanned_pdf
    (out_dir / "aethercloud-scanned-sla-addendum-2025.pdf").write_bytes(scanned_pdf)

    # 3. OOXML DOCX: Disaster Recovery Runbook 2025
    (out_dir / "aethercloud-dr-runbook-2025.docx").write_bytes(
        build_dr_runbook_docx(builders._deterministic_zip)
    )

    # 4. OOXML XLSX: Regional Cluster Capacity 2025 (2 sheets)
    xlsx_bytes = builders.build_xlsx([
        (
            "RegionalCapacity",
            [
                ["Region", "AvailabilityZones", "VectorNodes", "MaxQPS", "NVMeStorageTiB", "UtilizationPct"],
                ["cn-east-1", 3, 24, 18500, 192, 68.4],
                ["cn-north-1", 3, 18, 13200, 144, 64.1],
                ["ap-southeast-1", 3, 14, 10400, 112, 61.5],
                ["eu-central-1", 3, 12, 9600, 96, 58.2],
            ],
        ),
        (
            "GPUClusterQuotas",
            [
                ["Region", "AcceleratorModel", "TotalGPUs", "ReservedInferenceGPUs", "BurstPoolGPUs"],
                ["cn-east-1", "H100-80GB", 64, 48, 16],
                ["cn-north-1", "H100-80GB", 48, 36, 12],
                ["ap-southeast-1", "L40S-48GB", 32, 24, 8],
                ["eu-central-1", "H100-80GB", 40, 32, 8],
            ],
        ),
    ])
    (out_dir / "aethercloud-region-capacity-2025.xlsx").write_bytes(xlsx_bytes)


if __name__ == "__main__":
    generate_all()
    print(f"Generated 4 binary realistic fixtures in {FIXTURES_DIR}")
