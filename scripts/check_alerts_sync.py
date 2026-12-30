#!/usr/bin/env python3
"""Verify Prometheus alert rule parity between Compose and Helm templates.

Parses all Prometheus alert rules (group, alert name, expr, for, labels.severity,
and labels.service) from:
  - deploy/observability/alerts.yml
  - deploy/helm/rag-platform/templates/monitoring.yaml

Exits 0 if both sources define the exact same set of alerts with identical
expressions, durations, severities, services, and groups; otherwise prints a
structured diff and exits 1. Uses only the Python 3 standard library so it runs
reliably in minimal CI and developer environments.
"""

from __future__ import annotations

import argparse
import difflib
import re
import sys
from dataclasses import dataclass
from pathlib import Path
from typing import Dict, List, Optional, Tuple


@dataclass(frozen=True)
class AlertRule:
    group: str
    alert: str
    expr: str
    for_duration: str
    severity: str
    service: str


_BLOCK_SCALAR_RE = re.compile(r"^([|>])([+-]?\d*|\d*[+-]?)\s*(?:#.*)?$")
_KEY_VAL_RE = re.compile(r"^([A-Za-z_][A-Za-z0-9_-]*)\s*:(.*)$")


def _strip_inline_comment(value: str) -> str:
    """Strip an unquoted YAML `# comment` suffix while preserving quoted strings."""
    in_single = False
    in_double = False
    escaped = False
    for idx, ch in enumerate(value):
        if in_double:
            if escaped:
                escaped = False
            elif ch == "\\":
                escaped = True
            elif ch == '"':
                in_double = False
        elif in_single:
            if ch == "'":
                in_single = False
        else:
            if ch == '"':
                in_double = True
            elif ch == "'":
                in_single = True
            elif ch == "#" and (idx == 0 or value[idx - 1].isspace()):
                return value[:idx].rstrip()
    return value.rstrip()


def _unquote_scalar(raw: str) -> str:
    val = _strip_inline_comment(raw).strip()
    if len(val) >= 2 and val[0] == '"' and val[-1] == '"':
        inner = val[1:-1]
        return inner.replace('\\"', '"').replace("\\\\", "\\")
    if len(val) >= 2 and val[0] == "'" and val[-1] == "'":
        return val[1:-1].replace("''", "'")
    return val


def _normalize_expr(expr: str) -> str:
    lines = [line.rstrip() for line in expr.strip().splitlines()]
    return "\n".join(lines)


def _indent_of(line: str) -> int:
    return len(line) - len(line.lstrip(" "))


def _read_block_scalar(lines: List[str], start_idx: int, parent_indent: int, style: str) -> Tuple[str, int]:
    """Read a YAML literal (`|`) or folded (`>`) block scalar."""
    collected: List[str] = []
    idx = start_idx
    while idx < len(lines):
        raw = lines[idx]
        if raw.strip() == "":
            collected.append("")
            idx += 1
            continue
        if _indent_of(raw) <= parent_indent:
            break
        collected.append(raw)
        idx += 1

    non_empty_indents = [_indent_of(line) for line in collected if line.strip() != ""]
    block_indent = min(non_empty_indents) if non_empty_indents else parent_indent + 2
    dedented = [line[block_indent:] if len(line) >= block_indent else "" for line in collected]
    while dedented and dedented[-1] == "":
        dedented.pop()

    if style == ">":
        paragraphs: List[str] = []
        current: List[str] = []
        for line in dedented:
            if line == "":
                if current:
                    paragraphs.append(" ".join(current))
                    current = []
            else:
                current.append(line.strip())
        if current:
            paragraphs.append(" ".join(current))
        return "\n".join(paragraphs), idx

    return "\n".join(dedented), idx


def _extract_helm_prometheus_rule_lines(text: str) -> List[str]:
    """Extract the `groups:` section from the Helm PrometheusRule template."""
    raw_lines = text.splitlines()
    in_prom_rule = False
    groups_start: Optional[int] = None
    groups_indent = -1

    for idx, line in enumerate(raw_lines):
        stripped = line.strip()
        if stripped == "kind: PrometheusRule":
            in_prom_rule = True
            continue
        if in_prom_rule and stripped == "groups:":
            groups_start = idx
            groups_indent = _indent_of(line)
            break

    if groups_start is None:
        raise ValueError("Could not locate PrometheusRule `groups:` block in Helm template")

    extracted: List[str] = []
    for line in raw_lines[groups_start:]:
        stripped = line.strip()
        if stripped.startswith("{{"):
            # Stop at the closing `{{- end }}` of the PrometheusRule conditional block.
            if re.match(r"^\{\{-?\s*end\b", stripped):
                break
            continue
        if stripped and not stripped.startswith("#") and _indent_of(line) < groups_indent:
            break
        if stripped == "---":
            break
        extracted.append(line)
    return extracted


def _parse_rules_from_lines(lines: List[str], source_label: str) -> Tuple[List[AlertRule], List[str]]:
    """Parse Prometheus alert rule groups from YAML lines.

    Returns (rules, duplicate_alert_names).
    """
    groups_idx: Optional[int] = None
    groups_indent = -1
    for idx, line in enumerate(lines):
        stripped = line.strip()
        if stripped == "groups:":
            groups_idx = idx
            groups_indent = _indent_of(line)
            break
    if groups_idx is None:
        raise ValueError(f"{source_label}: missing `groups:` key")

    rules: List[AlertRule] = []
    duplicates: List[str] = []
    seen_alerts: set[str] = set()

    current_group = ""
    group_item_indent: Optional[int] = None
    in_rules = False
    rules_key_indent = -1

    idx = groups_idx + 1
    n = len(lines)

    while idx < n:
        line = lines[idx]
        stripped = line.strip()
        if not stripped or stripped.startswith("#"):
            idx += 1
            continue

        indent = _indent_of(line)
        if indent <= groups_indent:
            break

        # Detect start of a group entry: `- name: ...`
        if stripped.startswith("- ") and (group_item_indent is None or indent == group_item_indent):
            group_item_indent = indent
            in_rules = False
            rest = stripped[2:].strip()
            match = _KEY_VAL_RE.match(rest)
            if match and match.group(1) == "name":
                current_group = _unquote_scalar(match.group(2))
            else:
                current_group = ""
            idx += 1
            continue

        if group_item_indent is not None and indent > group_item_indent and not in_rules:
            match = _KEY_VAL_RE.match(stripped)
            if match:
                key, val = match.group(1), match.group(2)
                if key == "name":
                    current_group = _unquote_scalar(val)
                elif key == "rules":
                    in_rules = True
                    rules_key_indent = indent
            idx += 1
            continue

        if in_rules and indent <= rules_key_indent:
            in_rules = False
            continue

        if in_rules and stripped.startswith("- "):
            rule_dash_indent = indent
            rule_fields: Dict[str, str] = {}
            labels: Dict[str, str] = {}

            # Parse the inline key-value on the `- ...` line itself.
            first_rest = stripped[2:].strip()
            first_match = _KEY_VAL_RE.match(first_rest)
            idx += 1
            if first_match:
                k, v = first_match.group(1), first_match.group(2).strip()
                block_match = _BLOCK_SCALAR_RE.match(v)
                if block_match:
                    val_str, idx = _read_block_scalar(lines, idx, rule_dash_indent + 2, block_match.group(1))
                    rule_fields[k] = val_str
                else:
                    rule_fields[k] = _unquote_scalar(v)

            # Parse remaining fields belonging to this rule entry.
            while idx < n:
                rline = lines[idx]
                rstripped = rline.strip()
                if not rstripped or rstripped.startswith("#"):
                    idx += 1
                    continue
                rindent = _indent_of(rline)
                if rindent <= rule_dash_indent:
                    break
                rmatch = _KEY_VAL_RE.match(rstripped)
                if not rmatch:
                    idx += 1
                    continue
                rkey, rval_raw = rmatch.group(1), rmatch.group(2).strip()
                idx += 1

                if rkey in ("labels", "annotations") and rval_raw == "":
                    sub_parent_indent = rindent
                    while idx < n:
                        sline = lines[idx]
                        sstripped = sline.strip()
                        if not sstripped or sstripped.startswith("#"):
                            idx += 1
                            continue
                        sindent = _indent_of(sline)
                        if sindent <= sub_parent_indent:
                            break
                        smatch = _KEY_VAL_RE.match(sstripped)
                        idx += 1
                        if smatch and rkey == "labels":
                            sk, sv = smatch.group(1), smatch.group(2).strip()
                            sb = _BLOCK_SCALAR_RE.match(sv)
                            if sb:
                                sv_str, idx = _read_block_scalar(lines, idx, sindent, sb.group(1))
                                labels[sk] = sv_str
                            else:
                                labels[sk] = _unquote_scalar(sv)
                        elif smatch and rkey == "annotations":
                            sv = smatch.group(2).strip()
                            sb = _BLOCK_SCALAR_RE.match(sv)
                            if sb:
                                _, idx = _read_block_scalar(lines, idx, sindent, sb.group(1))
                    continue

                block_match = _BLOCK_SCALAR_RE.match(rval_raw)
                if block_match:
                    val_str, idx = _read_block_scalar(lines, idx, rindent, block_match.group(1))
                    rule_fields[rkey] = val_str
                else:
                    rule_fields[rkey] = _unquote_scalar(rval_raw)

            alert_name = rule_fields.get("alert", "").strip()
            if alert_name:
                if alert_name in seen_alerts:
                    duplicates.append(alert_name)
                seen_alerts.add(alert_name)
                rules.append(
                    AlertRule(
                        group=current_group,
                        alert=alert_name,
                        expr=_normalize_expr(rule_fields.get("expr", "")),
                        for_duration=rule_fields.get("for", "").strip(),
                        severity=labels.get("severity", "").strip(),
                        service=labels.get("service", "").strip(),
                    )
                )
            continue

        idx += 1

    return rules, duplicates


def load_compose_rules(path: Path) -> Tuple[List[AlertRule], List[str]]:
    return _parse_rules_from_lines(path.read_text(encoding="utf-8").splitlines(), str(path))


def load_helm_rules(path: Path) -> Tuple[List[AlertRule], List[str]]:
    prom_lines = _extract_helm_prometheus_rule_lines(path.read_text(encoding="utf-8"))
    return _parse_rules_from_lines(prom_lines, str(path))


def compare_rules(
    compose_rules: List[AlertRule],
    compose_dups: List[str],
    helm_rules: List[AlertRule],
    helm_dups: List[str],
) -> List[str]:
    errors: List[str] = []

    if compose_dups:
        errors.append(f"Duplicate alert names in Compose alerts.yml: {', '.join(sorted(set(compose_dups)))}")
    if helm_dups:
        errors.append(f"Duplicate alert names in Helm monitoring.yaml: {', '.join(sorted(set(helm_dups)))}")

    if not compose_rules:
        errors.append("Compose alerts.yml parsed 0 alert rules")
    if not helm_rules:
        errors.append("Helm monitoring.yaml parsed 0 alert rules")

    compose_map = {rule.alert: rule for rule in compose_rules}
    helm_map = {rule.alert: rule for rule in helm_rules}

    if len(compose_rules) != len(helm_rules):
        errors.append(f"Alert count mismatch: Compose has {len(compose_rules)}, Helm has {len(helm_rules)}")

    missing_in_helm = [rule.alert for rule in compose_rules if rule.alert not in helm_map]
    extra_in_helm = [rule.alert for rule in helm_rules if rule.alert not in compose_map]

    if missing_in_helm:
        errors.append(f"Missing in Helm monitoring.yaml ({len(missing_in_helm)}): {', '.join(missing_in_helm)}")
    if extra_in_helm:
        errors.append(f"Extra in Helm monitoring.yaml ({len(extra_in_helm)}): {', '.join(extra_in_helm)}")

    for rule in compose_rules:
        other = helm_map.get(rule.alert)
        if other is None:
            continue
        if rule.group != other.group:
            errors.append(f"[{rule.alert}] group drift: compose={rule.group!r} vs helm={other.group!r}")
        if rule.severity != other.severity:
            errors.append(f"[{rule.alert}] severity drift: compose={rule.severity!r} vs helm={other.severity!r}")
        if rule.service != other.service:
            errors.append(f"[{rule.alert}] service label drift: compose={rule.service!r} vs helm={other.service!r}")
        if rule.for_duration != other.for_duration:
            errors.append(f"[{rule.alert}] 'for' duration drift: compose={rule.for_duration!r} vs helm={other.for_duration!r}")
        if rule.expr != other.expr:
            diff = "\n".join(
                difflib.unified_diff(
                    rule.expr.splitlines(),
                    other.expr.splitlines(),
                    fromfile=f"compose/{rule.alert}",
                    tofile=f"helm/{rule.alert}",
                    lineterm="",
                )
            )
            errors.append(f"[{rule.alert}] expr drift:\n{diff}")

    return errors


def main(argv: Optional[List[str]] = None) -> int:
    repo_root = Path(__file__).resolve().parent.parent
    parser = argparse.ArgumentParser(description="Verify Compose and Helm Prometheus alert rule parity.")
    parser.add_argument(
        "--compose",
        type=Path,
        default=repo_root / "deploy" / "observability" / "alerts.yml",
        help="Path to Compose Prometheus alerts.yml",
    )
    parser.add_argument(
        "--helm",
        type=Path,
        default=repo_root / "deploy" / "helm" / "rag-platform" / "templates" / "monitoring.yaml",
        help="Path to Helm monitoring.yaml PrometheusRule template",
    )
    args = parser.parse_args(argv)

    try:
        compose_rules, compose_dups = load_compose_rules(args.compose)
        helm_rules, helm_dups = load_helm_rules(args.helm)
    except (OSError, ValueError) as exc:
        print(f"ERROR: {exc}", file=sys.stderr)
        return 1

    errors = compare_rules(compose_rules, compose_dups, helm_rules, helm_dups)
    if errors:
        print("FAIL: Compose and Helm Prometheus alert rules have drifted:", file=sys.stderr)
        for err in errors:
            print(f"  - {err}", file=sys.stderr)
        return 1

    groups = {rule.group for rule in compose_rules}
    print(f"OK: Compose and Helm alert rules are in sync ({len(compose_rules)}/{len(helm_rules)} alerts across {len(groups)} groups).")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
