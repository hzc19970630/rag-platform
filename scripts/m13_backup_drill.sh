#!/usr/bin/env bash
# M13-A backup drill: run the logical dump/restore drill and verify it against
# explicit RTO/RPO targets. Targets are deployment inputs, not defaults; the
# script refuses to run without them so a drill cannot silently use invented
# numbers.
#
# Usage:
#   RTO_TARGET_SECONDS=900 RPO_TARGET_SECONDS=300 ./scripts/m13_backup_drill.sh
#   RTO_TARGET_SECONDS=900 RPO_TARGET_SECONDS=300 BACKUP_INTERVAL_SECONDS=300 ./scripts/m13_backup_drill.sh
#   RTO_TARGET_SECONDS=900 RPO_TARGET_SECONDS=300 ./scripts/m13_backup_drill.sh --dry-run
#
# This drill measures logical dump+restore duration (RTO). Logical dump RPO is
# governed by the scheduled backup interval (BACKUP_INTERVAL_SECONDS) or
# continuous WAL/PITR archiving (tested by scripts/m13_pitr_drill.sh), NOT by
# restore duration. See docs/operations.md §3.
set -euo pipefail

if [[ -f .env ]]; then
  set -a
  # shellcheck disable=SC1091
  . ./.env
  set +a
fi

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$repo_root"

dry_run=0
if [[ "${1:-}" == "--dry-run" ]]; then
  dry_run=1
elif [[ $# -gt 0 ]]; then
  printf 'usage: %s [--dry-run]\n' "$0" >&2
  exit 2
fi

fail() { printf 'M13 backup drill failed: %s\n' "$*" >&2; exit 1; }

positive_int() {
  [[ "$1" =~ ^[1-9][0-9]*$ ]]
}

rto_target="${RTO_TARGET_SECONDS:-}"
rpo_target="${RPO_TARGET_SECONDS:-}"
scheduled_rpo="${BACKUP_INTERVAL_SECONDS:-}"
positive_int "$rto_target" || fail "RTO_TARGET_SECONDS must be a positive integer (owner-provided target)"
positive_int "$rpo_target" || fail "RPO_TARGET_SECONDS must be a positive integer (owner-provided target)"
if [[ -n "$scheduled_rpo" ]]; then
  positive_int "$scheduled_rpo" || fail "BACKUP_INTERVAL_SECONDS must be a positive integer when set"
fi

printf 'RTO target: %ss\nRPO target: %ss\n' "$rto_target" "$rpo_target"
if [[ -n "$scheduled_rpo" ]]; then
  printf 'Scheduled logical backup interval (RPO): %ss\n' "$scheduled_rpo"
else
  printf 'Scheduled logical backup interval (RPO): not provided (pass BACKUP_INTERVAL_SECONDS or measure WAL RPO via scripts/m13_pitr_drill.sh)\n'
fi
if [[ "$dry_run" == "1" ]]; then
  printf 'dry run: would execute ./scripts/m4_backup_restore.sh and compare restore_duration_seconds against RTO_TARGET_SECONDS\n'
  exit 0
fi

report_dir="tests/eval"
mkdir -p "$report_dir"
report="$report_dir/m13_backup_drill_report.json"
started_at="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
start_epoch="$(date +%s)"

./scripts/m4_backup_restore.sh

finished_at="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
restore_duration_seconds=$(( $(date +%s) - start_epoch ))

# Logical dump/restore wall time measures recovery time (RTO), NOT data-loss
# window (RPO). RPO is bounded by the deployment's backup schedule interval
# (BACKUP_INTERVAL_SECONDS) or WAL archiving lag (scripts/m13_pitr_drill.sh).
rto_observed="$restore_duration_seconds"
rto_ok=false
[[ "$rto_observed" -le "$rto_target" ]] && rto_ok=true

scheduled_rpo_json="null"
rpo_ok_json="null"
rpo_ok="unmeasured"
if [[ -n "$scheduled_rpo" ]]; then
  scheduled_rpo_json="$scheduled_rpo"
  if [[ "$scheduled_rpo" -le "$rpo_target" ]]; then
    rpo_ok="true"
    rpo_ok_json="true"
  else
    rpo_ok="false"
    rpo_ok_json="false"
  fi
fi

cat > "$report" <<JSON
{
  "schemaVersion": "M13BackupDrillReportV2",
  "startedAt": "$started_at",
  "finishedAt": "$finished_at",
  "rtoTargetSeconds": $rto_target,
  "rpoTargetSeconds": $rpo_target,
  "restoreDurationSeconds": $restore_duration_seconds,
  "rtoObservedSeconds": $rto_observed,
  "scheduledRpoSeconds": $scheduled_rpo_json,
  "rtoPassed": $rto_ok,
  "rpoPassed": $rpo_ok_json,
  "rpoNote": "Logical pg_dump/pg_restore duration measures restore RTO only; RPO depends on BACKUP_INTERVAL_SECONDS (scheduled dump cadence) or continuous WAL/PITR archiving (see scripts/m13_pitr_drill.sh).",
  "scope": "logical pg_dump/pg_restore drill; production WAL/PITR and object-storage versioning are deployment inputs"
}
JSON
printf 'report: %s\n' "$report"

[[ "$rto_ok" == "true" ]] || fail "measured restore_duration_seconds ${restore_duration_seconds}s exceeds RTO target ${rto_target}s"
if [[ "$rpo_ok" == "false" ]]; then
  fail "scheduled logical backup interval ${scheduled_rpo}s exceeds RPO target ${rpo_target}s (reduce BACKUP_INTERVAL_SECONDS or enable WAL/PITR)"
fi
if [[ "$rpo_ok" == "true" ]]; then
  printf 'M13 backup drill passed: restore_duration_seconds=%ss <= RTO %ss, scheduled_rpo=%ss <= RPO %ss\n' \
    "$restore_duration_seconds" "$rto_target" "$scheduled_rpo" "$rpo_target"
else
  printf 'M13 backup drill passed: restore_duration_seconds=%ss <= RTO %ss (RPO not measured by one-shot logical dump; pass BACKUP_INTERVAL_SECONDS or run scripts/m13_pitr_drill.sh)\n' \
    "$restore_duration_seconds" "$rto_target"
fi
