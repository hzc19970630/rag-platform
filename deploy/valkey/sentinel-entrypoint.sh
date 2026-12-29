#!/bin/sh
# Waits for Valkey primary DNS + PING and generates a writable runtime
# sentinel.conf because Valkey Sentinel rewrites it during automatic failover.
set -eu

master_host="${SENTINEL_MONITOR_HOST:-valkey-primary}"
master_port="${SENTINEL_MONITOR_PORT:-6379}"
master_name="${SENTINEL_MASTER_NAME:-rag-primary}"
quorum="${SENTINEL_QUORUM:-2}"
announce_host="${SENTINEL_ANNOUNCE_HOST:-}"

i=0
while [ "$i" -lt 60 ]; do
  if valkey-cli -h "$master_host" -p "$master_port" ping 2>/dev/null | grep -q PONG; then
    break
  fi
  i=$((i + 1))
  sleep 1
done

if ! valkey-cli -h "$master_host" -p "$master_port" ping 2>/dev/null | grep -q PONG; then
  echo "Timed out waiting for ${master_host}:${master_port}" >&2
  exit 1
fi

cat >/tmp/sentinel.conf <<EOF
port 26379
dir /tmp
sentinel resolve-hostnames yes
sentinel announce-hostnames yes
sentinel monitor ${master_name} ${master_host} ${master_port} ${quorum}
sentinel down-after-milliseconds ${master_name} 3000
sentinel parallel-syncs ${master_name} 1
sentinel failover-timeout ${master_name} 10000
EOF

if [ -n "$announce_host" ]; then
  echo "sentinel announce-ip ${announce_host}" >> /tmp/sentinel.conf
fi
if [ -n "${REDIS_PASSWORD:-}" ]; then
  echo "sentinel auth-pass ${master_name} ${REDIS_PASSWORD}" >> /tmp/sentinel.conf
fi
if [ -n "${REDIS_SENTINEL_PASSWORD:-}" ]; then
  echo "requirepass ${REDIS_SENTINEL_PASSWORD}" >> /tmp/sentinel.conf
fi

exec valkey-sentinel /tmp/sentinel.conf
