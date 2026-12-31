# Third-Party Notices

RAG Platform is licensed under the [MIT License](LICENSE). It depends on and
distributes third-party open-source software; each component remains under its own
license and copyright.

## Authoritative inventory

- Go modules: `go.mod` and `go.sum`.
- Frontend: `web/package.json` and `web/package-lock.json`.
- Document reader: `services/docreader/requirements.txt` and `services/docreader/Dockerfile`.
- Tablehouse columnar service: `services/tablehouse/requirements.txt` and `services/tablehouse/Dockerfile`.
- SDKs: `sdk/typescript/package.json` and `sdk/python/pyproject.toml`.
- Container images and pinned digests: `deploy/docker-compose/*.yml`, `deploy/helm/rag-platform/values.yaml`, `Dockerfile`, `Dockerfile.mcp`, `services/*/Dockerfile`, and `web/Dockerfile.prod`.
- Release SBOMs: every GitHub Release includes 10 per-architecture CycloneDX SBOMs (`rag-platform-{api,docreader,tablehouse,mcp,web}-<version>-{amd64,arm64}.cdx.json`) covering all 5 multi-arch (`linux/amd64`, `linux/arm64`) images (`api`, `docreader`, `tablehouse`, `mcp`, and `web`). Each SBOM is the authoritative component inventory for a released artifact and records the image digest it describes.

## High-attention components

The following components have licenses that deserve review before commercial
distribution. This table is an inventory, not a legal conclusion.

| Component | License | Note |
| --- | --- | --- |
| ParadeDB (PostgreSQL image) | AGPL-3.0 | `paradedb/paradedb:v0.22.6-pg17` (PG `17.9`), digest pinned; review AGPL obligations for your distribution model |
| MinIO (`pgsty/minio` fork) | AGPL-3.0 | `pgsty/minio:RELEASE.2026-08-04T00-00-00Z` built on `ubi9/ubi-micro` (`commit-id=d88f46cc...`, `/licenses/LICENSE` verified as `GNU AGPLv3`); external S3/OSS/OBS or non-AGPL S3 storage is selectable in production (`bundledDependencies.enabled=false`) |
| Valkey | BSD-3-Clause | `valkey/valkey:8.1-alpine@sha256:082126f460d612af52b7266ca1b20e870a2f03487c680fabd1d6c053f6d2d6b1` (Valkey `8.1.13`, drop-in Redis replacement; `scripts/check_image_pins.sh` rejects RSALv2/SSPLv1 `redis:` images) |
| Nginx Unprivileged (`web` container image) | BSD-2-Clause (Nginx) + Alpine base | `nginxinc/nginx-unprivileged:1.27-alpine` in `web/Dockerfile.prod` (port `8080`); published as multi-arch `ghcr.io/hzc19970630/rag-platform/web:<version>` (Trivy-scanned, cosign-signed, with `amd64`/`arm64` CycloneDX SBOMs) alongside the static `rag-platform-web-<version>.tar.gz` tarball (Helm `web.enabled=false` by default) |
| Grafana (optional local observability overlay) | AGPL-3.0 | `grafana/grafana:12.0.0@sha256:263cbefd5d9b179893c47c415daab4da5c1f3d6770154741eca4f45c81119884` in `deploy/docker-compose/observability.compose.yml` (local/POC overlay only; Helm uses `ServiceMonitor`/`PrometheusRule` CRDs with customer monitoring; Prometheus `v3.5.0` & Alertmanager `v0.28.1` in the same overlay are Apache-2.0) |
| OpenLDAP (`osixia/openldap`, local test fixture) | MIT (wrapper scripts) + OpenLDAP Public License (`slapd`) | `osixia/openldap:1.5.0@sha256:18742e9c449c9c1afe129d3f2f3ee15fb34cc43e5f940a20f3399728f41d7c28` in `deploy/docker-compose/ldap.compose.yml` (disposable local LDAP acceptance fixture only; unmaintained upstream image — never deploy in production) |
| Keycloak | Apache-2.0 | Optional local OIDC fixture |
| pgvector | PostgreSQL License | Bundled with the PostgreSQL image |
| Tesseract OCR (`tesseract-ocr`, `chi-sim`, `eng`) | Apache-2.0 | `tesseract 5.5.0`, bundled offline inside `docreader` image for pure-intranet CPU OCR (B42) |
| `pypdfium2` / `pillow` / `olefile` / `xlrd` | BSD-3-Clause & Apache-2.0 / MIT-CMU / BSD | `docreader` PDF page renderer & WPS legacy OLE2 / BIFF8 parsers (`B7a`/`B42`) |
| `fastapi` / `starlette` / `uvicorn` / `pyarrow` / `duckdb` | MIT / BSD-3-Clause / BSD-3-Clause / Apache-2.0 / MIT | `tablehouse` columnar Parquet/DuckDB service (`B39`) |
| `github.com/emmansun/gmsm` | MIT | Go GM/T 0002/0003/0004 (SM2/SM3/SM4) constant-time cryptographic library (`B31`) |
| Tengine + Tongsuo (optional GM/T 0024 gateway) | BSD-2-Clause / Apache-2.0 | Optional edge reverse-proxy overlay (`deploy/tls/gm/`) for GM/T 0024 TLCP dual-cert TLS termination (`B31`) |
| Frontend build/test-time npm dependencies (`@axe-core/playwright`, `axe-core`, `lightningcss`) | MPL-2.0 | `web/package-lock.json` (`@axe-core/playwright` / `axe-core` `4.14.0` Playwright a11y test devDependencies; `lightningcss` `1.33.0` build-time CSS bundler transitive dependency of `vite` — build/test-time only, not bundled into shipped static assets `dist/`) |
| Go and other npm dependencies | Mostly MIT, BSD, Apache-2.0 | See lockfiles and SBOM |

Exact image digests, container provenance inspection (`2026-12-30`, `v0.17.0`), and non-AGPL storage substitution guidance are recorded in [docs/licensing.md](docs/licensing.md).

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
