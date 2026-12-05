#!/bin/bash
set -euo pipefail

CONTAINER_NAME="mi6"
BACKUP_NAME="${CONTAINER_NAME}-previous"
if [[ -n "${MI6_METRICS_PORT:-}" ]]; then
    if [[ ! "$MI6_METRICS_PORT" =~ ^[1-9][0-9]{0,4}$ ]] || (( MI6_METRICS_PORT > 65535 || MI6_METRICS_PORT == 7007 )); then
        echo "MI6_METRICS_PORT must be a TCP port from 1 to 65535 other than 7007" >&2
        exit 1
    fi
fi

: "${CONFIG:?MI6 config directory is required}"

if [[ -n "${DOCKER_NETWORK:-}" ]]; then
    docker network inspect -- "$DOCKER_NETWORK" >/dev/null
fi

create_relay() {
    local -a args=(--name "$CONTAINER_NAME" --restart unless-stopped -p 7007:7007 -v "${CONFIG}:/etc/mi6"
        -e "MI6_LOG_TOP_TALKERS=${MI6_LOG_TOP_TALKERS:-}")
    if [[ -n "${DOCKER_NETWORK:-}" ]]; then
        args+=(--network "$DOCKER_NETWORK")
    fi
    if [[ -n "$1" ]]; then
        docker create "${args[@]}" -p "127.0.0.1:$1:9090" mi6 --metrics-listen :9090
    else
        docker create "${args[@]}" mi6
    fi
}

start_relay() {
    create_relay "$1" || return 1
    if ! docker start "$CONTAINER_NAME"; then
        docker rm "$CONTAINER_NAME" || return 1
        return 1
    fi
}

previous=false
if docker container inspect "$CONTAINER_NAME" >/dev/null 2>&1; then
    docker rename "$CONTAINER_NAME" "$BACKUP_NAME"
    previous=true
    if ! docker stop "$BACKUP_NAME"; then
        docker rename "$BACKUP_NAME" "$CONTAINER_NAME"
        exit 1
    fi
fi

metrics_port="${MI6_METRICS_PORT:-}"
if start_relay "$metrics_port"; then
    echo "${CONTAINER_NAME} container started."
elif [[ -n "$metrics_port" ]] && start_relay ""; then
    echo "WARNING: ${CONTAINER_NAME} started with metrics disabled after the metrics-enabled startup failed on host port $metrics_port." >&2
else
    if "$previous"; then
        echo "MI6 startup failed; restoring the previous container." >&2
        docker rename "$BACKUP_NAME" "$CONTAINER_NAME"
        docker start "$CONTAINER_NAME"
    fi
    exit 1
fi

if "$previous"; then
    docker rm "$BACKUP_NAME"
fi
