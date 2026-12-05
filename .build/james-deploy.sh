#!/bin/bash
set -euo pipefail

CONTAINER_NAME="james"
NETWORK_NAME="${DOCKER_NETWORK:-caddy}"
docker network inspect -- "$NETWORK_NAME" >/dev/null

echo "Stopping existing ${CONTAINER_NAME} container..."
docker stop "${CONTAINER_NAME}" 2>/dev/null || true
docker rm "${CONTAINER_NAME}" 2>/dev/null || true

echo "Starting ${CONTAINER_NAME} container..."
docker create \
    --name "${CONTAINER_NAME}" \
    --restart unless-stopped \
    -e HEM_MI6_URL="${HEM_MI6_URL}" \
    -e MI6_SERVER_FINGERPRINT="${MI6_SERVER_FINGERPRINT}" \
    ${QEW_PASSWORD:+-e QEW_PASSWORD="${QEW_PASSWORD}"} \
    -v "${JAMES_CONFIG_PATH}:/root/.config/james" \
    james

docker network connect --alias james -- "$NETWORK_NAME" "$CONTAINER_NAME"

docker start "${CONTAINER_NAME}"

echo "${CONTAINER_NAME} container started."
