#!/bin/sh
# Waits for Valkey primary DNS + PING and generates a writable runtime
# sentinel.conf because Valkey Sentinel rewrites it during automatic failover.
# Persists sentinel.conf in ${SENTINEL_DATA_DIR:-/data} when writable so
# failover state survives container restarts; falls back to /tmp only when
# the data directory is read-only.
set -eu

master_host="${SENTINEL_MONITOR_HOST:-valkey-primary}"
master_port="${SENTINEL_MONITOR_PORT:-6379}"
master_name="${SENTINEL_MASTER_NAME:-rag-primary}"
quorum="${SENTINEL_QUORUM:-2}"
announce_host="${SENTINEL_ANNOUNCE_HOST:-}"
data_dir="${SENTINEL_DATA_DIR:-/data}"

mkdir -p "$data_dir" 2>/dev/null || true
if ( : > "${data_dir}/.sentinel_writable" ) 2>/dev/null; then
  rm -f "${data_dir}/.sentinel_writable"
  work_dir="$data_dir"
else
  work_dir="/tmp"
fi
conf_file="${work_dir}/sentinel.conf"

# If Sentinel already persisted its config on a writable volume, reuse it so
# automatic failover epochs and promoted masters survive restarts.
if [ -s "$conf_file" ] && grep -q '^sentinel monitor ' "$conf_file" 2>/dev/null; then
  exec valkey-sentinel "$conf_file"
fi

ping_master() {
  if [ -n "${REDIS_PASSWORD:-}" ]; then
    REDISCLI_AUTH="$REDIS_PASSWORD" valkey-cli -h "$master_host" -p "$master_port" ping 2>/dev/null | grep -q PONG
  else
    valkey-cli -h "$master_host" -p "$master_port" ping 2>/dev/null | grep -q PONG
  fi
}

i=0
while [ "$i" -lt 60 ]; do
  if ping_master; then
    break
  fi
  i=$((i + 1))
  sleep 1
done

if ! ping_master; then
  echo "Timed out waiting for ${master_host}:${master_port}" >&2
  exit 1
fi

tmp_conf="${conf_file}.tmp.$$"
cat >"$tmp_conf" <<EOF
port 26379
dir ${work_dir}
sentinel resolve-hostnames yes
sentinel announce-hostnames yes
sentinel monitor ${master_name} ${master_host} ${master_port} ${quorum}
sentinel down-after-milliseconds ${master_name} 3000
sentinel parallel-syncs ${master_name} 1
sentinel failover-timeout ${master_name} 10000
EOF

if [ -n "$announce_host" ]; then
  echo "sentinel announce-ip ${announce_host}" >> "$tmp_conf"
fi
if [ -n "${REDIS_PASSWORD:-}" ]; then
  echo "sentinel auth-pass ${master_name} ${REDIS_PASSWORD}" >> "$tmp_conf"
fi
if [ -n "${REDIS_SENTINEL_PASSWORD:-}" ]; then
  echo "requirepass ${REDIS_SENTINEL_PASSWORD}" >> "$tmp_conf"
  echo "sentinel sentinel-pass ${REDIS_SENTINEL_PASSWORD}" >> "$tmp_conf"
fi

mv "$tmp_conf" "$conf_file"
exec valkey-sentinel "$conf_file"
