#!/usr/bin/env python3
"""Print canonical RLS table names from the Go single source of truth.

Reads internal/platform/tenantdb/tables.go (tenantTables) and optionally
internal/archtest/tenancy.go (tenantChildTables) so shell scripts stay locked to
the Go runtime and static tenancy checks without needing a Go toolchain on host.
"""

import argparse
import os
import re
import sys

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))


def parse_tenant_tables():
    path = os.path.join(ROOT, "internal", "platform", "tenantdb", "tables.go")
    with open(path, encoding="utf-8") as handle:
        content = handle.read()
    match = re.search(r"var\s+tenantTables\s*=\s*\[\]string\s*\{(.*?)\}", content, re.S)
    if not match:
        raise RuntimeError(f"tenantTables block not found in {path}")
    return re.findall(r'"([a-z0-9_]+)"', match.group(1))


def parse_child_tables():
    path = os.path.join(ROOT, "internal", "archtest", "tenancy.go")
    with open(path, encoding="utf-8") as handle:
        content = handle.read()
    match = re.search(
        r"var\s+tenantChildTables\s*=\s*map\[string\]\[\]string\s*\{(.*?)\n\}",
        content,
        re.S,
    )
    if not match:
        raise RuntimeError(f"tenantChildTables block not found in {path}")
    return re.findall(r'^\s*"([a-z0-9_]+)"\s*:', match.group(1), re.M)


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--include-children", action="store_true")
    parser.add_argument("--format", choices=("lines", "sql-array"), default="lines")
    args = parser.parse_args()

    tables = list(parse_tenant_tables())
    if args.include_children:
        tables.extend(parse_child_tables())

    if args.format == "sql-array":
        print(", ".join(f"'{name}'" for name in tables))
    else:
        for name in tables:
            print(name)


if __name__ == "__main__":
    try:
        main()
    except Exception as exc:  # noqa: BLE001
        print(f"rls_tables error: {exc}", file=sys.stderr)
        sys.exit(1)
