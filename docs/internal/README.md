# Internal notes

These documents are working notes for maintainers. They may reference code paths,
past decisions, and open questions that are not part of the public product
documentation. They are not included in the documentation site navigation and are
not guaranteed to be current.

- [Architecture & competitiveness assessment (2026-12)](architecture-and-competitiveness-assessment-2026-12.md): six-dimension full-codebase architecture audit, market competitiveness comparison, and closure tracking (`v0.17.0` baseline `9246348` → `cd0045b+` including M14-B1..B6 & all 11 P0 fixes).
- [Zero-AGPL & Headless Enterprise Governance Kernel blueprint](zero-agpl-and-headless-kernel-blueprint.md): delivered foundation inventory, remaining Zero-AGPL delivery stack switch (`SeaweedFS` + `pgvector:pg17` / `postgres_fts`), and final 8-week sprint roadmap to `v1.0`.
- [Architecture review (2026-11-07 snapshot)](architecture-review.md): historical architecture snapshot retained for decision traceability.
- [Release pre-flight checklist](release-preflight.md): executable gate sequence before tagging a release.
- [Milestones archive](milestones-archive.md): historical acceptance logs and detailed milestone status records moved out of `MILESTONES.md`.

If a note is still valuable to users, rewrite it as a public document under `docs/`
and remove internal-only details before linking it from the README.
