#!/usr/bin/env python3
"""Check or synchronize release version numbers across OpenAPI, SDKs, MCP packages, and Helm chart.

Usage:
    python scripts/sync_version.py --check
    python scripts/sync_version.py --check --expected 0.17.0
    python scripts/sync_version.py --set 0.18.0
    python scripts/sync_version.py --set 0.18.0 --dry-run
"""

from __future__ import annotations

import argparse
import json
import re
import sys
from dataclasses import dataclass
from pathlib import Path

SEMVER_RE = re.compile(
    r"^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)"
    r"(?:-[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?"
    r"(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$"
)


@dataclass(frozen=True)
class VersionTarget:
    name: str
    rel_path: str
    kind: str  # "json", "toml", "regex"
    pattern: str = ""
    replacement: str = ""
    field: str = ""

    @property
    def display_key(self) -> str:
        return f"{self.rel_path}#{self.field}" if self.field else self.rel_path


TARGETS: tuple[VersionTarget, ...] = (
    VersionTarget(
        name="openapi",
        rel_path="cmd/openapi/main.go",
        kind="regex",
        pattern=r'("version":\s*")([^"]+)(")',
        replacement=r"\g<1>{version}\g<3>",
    ),
    VersionTarget(
        name="sdk-typescript",
        rel_path="sdk/typescript/package.json",
        kind="json",
    ),
    VersionTarget(
        name="sdk-python",
        rel_path="sdk/python/pyproject.toml",
        kind="regex",
        pattern=r'(^version\s*=\s*")([^"]+)(")',
        replacement=r"\g<1>{version}\g<3>",
    ),
    VersionTarget(
        name="mcp-npm",
        rel_path="packages/mcp-npm/package.json",
        kind="json",
    ),
    VersionTarget(
        name="mcp-python",
        rel_path="packages/mcp-python/pyproject.toml",
        kind="regex",
        pattern=r'(^version\s*=\s*")([^"]+)(")',
        replacement=r"\g<1>{version}\g<3>",
    ),
    VersionTarget(
        name="mcp-python-cli",
        rel_path="packages/mcp-python/src/rag_platform_mcp/cli.py",
        kind="regex",
        pattern=r'(^PACKAGE_VERSION\s*=\s*")([^"]+)(")',
        replacement=r"\g<1>{version}\g<3>",
    ),
    VersionTarget(
        name="helm-chart-version",
        rel_path="deploy/helm/rag-platform/Chart.yaml",
        kind="regex",
        field="version",
        pattern=r"(^version:[ \t]*)([^\s#]+)([ \t]*\r?$)",
        replacement=r"\g<1>{version}\g<3>",
    ),
    VersionTarget(
        name="helm-chart-app-version",
        rel_path="deploy/helm/rag-platform/Chart.yaml",
        kind="regex",
        field="appVersion",
        pattern=r'(^appVersion:[ \t]*")v?([^"]+)(")',
        replacement=r"\g<1>v{version}\g<3>",
    ),
)


def read_version(root: Path, target: VersionTarget) -> str:
    path = root / target.rel_path
    if not path.is_file():
        raise FileNotFoundError(f"missing version file: {target.rel_path}")
    text = path.read_text(encoding="utf-8")
    if target.kind == "json":
        payload = json.loads(text)
        version = payload.get("version")
        if not isinstance(version, str) or not version.strip():
            raise ValueError(f"{target.rel_path}: missing string 'version' key")
        return version.strip()
    match = re.search(target.pattern, text, flags=re.MULTILINE)
    if not match:
        raise ValueError(f"{target.rel_path}: could not locate version declaration")
    return match.group(2).strip()


def write_version(root: Path, target: VersionTarget, new_version: str, *, dry_run: bool = False) -> tuple[str, str]:
    path = root / target.rel_path
    current = read_version(root, target)
    if current == new_version:
        return current, new_version

    text = path.read_text(encoding="utf-8")
    if target.kind == "json":
        updated, count = re.subn(
            r'("version"\s*:\s*")([^"]+)(")',
            rf"\g<1>{new_version}\g<3>",
            text,
            count=1,
        )
        if count != 1:
            raise ValueError(f"{target.rel_path}: failed to update JSON version field")
    else:
        updated, count = re.subn(
            target.pattern,
            target.replacement.format(version=new_version),
            text,
            count=1,
            flags=re.MULTILINE,
        )
        if count != 1:
            raise ValueError(f"{target.rel_path}: failed to update version pattern")

    if not dry_run:
        path.write_text(updated, encoding="utf-8")
    return current, new_version


def collect_versions(root: Path) -> dict[str, str]:
    return {target.display_key: read_version(root, target) for target in TARGETS}


def validate_semver(version: str) -> str:
    cleaned = version.strip().lstrip("v")
    if not SEMVER_RE.match(cleaned):
        raise ValueError(f"invalid semantic version: {version!r}")
    return cleaned


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="Check or synchronize RAG Platform API/SDK/MCP versions.")
    mode = parser.add_mutually_exclusive_group(required=True)
    mode.add_argument("--check", action="store_true", help="Verify all version declarations are identical.")
    mode.add_argument("--set", dest="set_version", metavar="VERSION", help="Set all version declarations to VERSION.")
    parser.add_argument("--expected", metavar="VERSION", help="With --check, assert every file equals VERSION.")
    parser.add_argument("--dry-run", action="store_true", help="With --set, report changes without writing files.")
    parser.add_argument("--json", action="store_true", help="Output machine-readable JSON.")
    parser.add_argument(
        "--root",
        type=Path,
        default=Path(__file__).resolve().parents[1],
        help="Repository root directory (defaults to parent of scripts/).",
    )
    args = parser.parse_args(argv)
    root = args.root.resolve()

    if args.set_version is not None:
        try:
            new_version = validate_semver(args.set_version)
        except ValueError as exc:
            print(f"error: {exc}", file=sys.stderr)
            return 2
        changes: dict[str, dict[str, str]] = {}
        for target in TARGETS:
            old, new = write_version(root, target, new_version, dry_run=args.dry_run)
            changes[target.display_key] = {"before": old, "after": new}
        if args.json:
            print(json.dumps({"version": new_version, "dry_run": args.dry_run, "files": changes}, indent=2))
        else:
            prefix = "[dry-run] " if args.dry_run else ""
            for rel_path, diff in changes.items():
                status = "unchanged" if diff["before"] == diff["after"] else f"{diff['before']} -> {diff['after']}"
                print(f"{prefix}{rel_path}: {status}")
        return 0

    versions = collect_versions(root)
    unique = sorted(set(versions.values()))
    expected = validate_semver(args.expected) if args.expected else None
    ok = (len(unique) == 1) and (expected is None or unique[0] == expected)

    if args.json:
        print(json.dumps({"in_sync": ok, "expected": expected, "unique": unique, "files": versions}, indent=2))
    else:
        for rel_path, ver in versions.items():
            print(f"{rel_path}: {ver}")
        if not ok:
            if expected is not None:
                print(f"version mismatch: expected all targets to be {expected}, found {unique}", file=sys.stderr)
            else:
                print(f"version mismatch across targets: {unique}", file=sys.stderr)
    return 0 if ok else 1


if __name__ == "__main__":
    raise SystemExit(main())
