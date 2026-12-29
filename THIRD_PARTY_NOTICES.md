# Third-Party Notices

RAG Platform is licensed under the [MIT License](LICENSE). It depends on and
distributes third-party open-source software; each component remains under its own
license and copyright.

## Authoritative inventory

- Go modules: `go.mod` and `go.sum`.
- Frontend: `web/package.json` and `web/package-lock.json`.
- Document reader: `services/docreader/requirements.txt`.
- Container images and pinned digests: `deploy/docker-compose/docker-compose.yml`,
  `Dockerfile`, and `services/docreader/Dockerfile`.
- Release SBOMs: every GitHub Release includes CycloneDX SBOMs for the `api` and
  `docreader` images. The SBOM is the authoritative component inventory for a
  released artifact and records the image digest it describes.

## High-attention components

The following components have licenses that deserve review before commercial
distribution. This table is an inventory, not a legal conclusion.

| Component | License | Note |
| --- | --- | --- |
| ParadeDB (PostgreSQL image) | AGPL-3.0 | `paradedb/paradedb:v0.22.6-pg17` (PG 17.9), digest pinned; review AGPL obligations for your distribution model |
| MinIO | AGPL-3.0 | Actual image is the `pgsty/minio:RELEASE.2026-08-04T00-00-00Z` third-party build of upstream MinIO; review AGPL obligations and image provenance |
| Valkey | BSD-3-Clause | `valkey/valkey:8.1-alpine@sha256:082126f460d612af52b7266ca1b20e870a2f03487c680fabd1d6c053f6d2d6b1` (Valkey 8.1.13, drop-in Redis replacement; `scripts/check_image_pins.sh` rejects RSALv2/SSPLv1 `redis:` images) |
| Keycloak | Apache-2.0 | Optional local OIDC fixture |
| pgvector | PostgreSQL License | Bundled with the PostgreSQL image |
| Tesseract OCR (`tesseract-ocr`, `chi-sim`, `eng`) | Apache-2.0 | Bundled offline inside `docreader` image for pure-intranet CPU OCR (B42) |
| `olefile` / `xlrd` | BSD-2-Clause / BSD-3-Clause | Pure-Python WPS legacy OLE2 / BIFF8 parsers in `docreader` (B42) |
| Go and npm dependencies | Mostly MIT, BSD, Apache-2.0 | See lockfiles and SBOM |

Exact image digests and the 2026-11-12 runtime version check are recorded in
[docs/licensing.md](docs/licensing.md).

See [docs/licensing.md](docs/licensing.md) for the current review notes and open
questions. Commercial redistribution requires a legal review of the components
above; this file does not replace that review.

## Source offers and attributions

Do not remove copyright, license, or attribution notices from third-party files.
If you modify an AGPL/SSPL component or offer it as a network service, evaluate the
corresponding source-availability obligations with counsel.

## Reporting an inventory error

Open an issue with the component, version, and the conflicting license text. We will
correct the inventory and, when needed, ship a new SBOM with the next release.
