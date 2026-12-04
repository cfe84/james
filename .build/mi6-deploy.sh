#!/bin/bash
set -euo pipefail

CONTAINER_NAME="mi6"
metrics_ports=()
metrics_args=()
if [[ -n "${MI6_METRICS_PORT:-}" ]]; then
    if [[ ! "$MI6_METRICS_PORT" =~ ^[1-9][0-9]{0,4}$ ]] || (( MI6_METRICS_PORT > 65535 || MI6_METRICS_PORT == 7007 )); then
        echo "MI6_METRICS_PORT must be a TCP port from 1 to 65535 other than 7007" >&2
        exit 1
    fi
    metrics_ports=(-p "127.0.0.1:${MI6_METRICS_PORT}:9090")
    metrics_args=(--metrics-listen :9090)
fi

echo "Stopping existing ${CONTAINER_NAME} container..."
docker stop "${CONTAINER_NAME}" 2>/dev/null || true
docker rm "${CONTAINER_NAME}" 2>/dev/null || true

echo "Starting ${CONTAINER_NAME} container..."
docker create \
    --name "${CONTAINER_NAME}" \
    --restart unless-stopped \
    -p 7007:7007 \
    "${metrics_ports[@]}" \
    -v "${CONFIG}:/etc/mi6" \
    mi6 "${metrics_args[@]}"

docker start "${CONTAINER_NAME}"

echo "${CONTAINER_NAME} container started."
