#!/bin/bash
set -euo pipefail

: "${AZURE_API_KEY:?AZURE_API_KEY is required}"
: "${AZURE_RESOURCE_NAME:?AZURE_RESOURCE_NAME is required}"
: "${MI6_SERVER_FINGERPRINT:?MI6_SERVER_FINGERPRINT is required}"
: "${MP_MI6_ADDRESS:?MP_MI6_ADDRESS is required}"

CONTAINER_NAME="moneypenny"
create_args=(--name "$CONTAINER_NAME" --restart unless-stopped)
if [[ -n "${DOCKER_NETWORK:-}" ]]; then
    docker network inspect -- "$DOCKER_NETWORK" >/dev/null
    create_args+=(--network "$DOCKER_NETWORK")
fi

echo "Stopping existing ${CONTAINER_NAME} container..."
docker stop "${CONTAINER_NAME}" 2>/dev/null || true
docker rm "${CONTAINER_NAME}" 2>/dev/null || true

echo "Starting ${CONTAINER_NAME} container..."
docker create \
    "${create_args[@]}" \
    -e MP_MI6_ADDRESS="${MP_MI6_ADDRESS}" \
    -e MI6_SERVER_FINGERPRINT="${MI6_SERVER_FINGERPRINT}" \
    -e AZURE_API_KEY \
    -e AZURE_RESOURCE_NAME="${AZURE_RESOURCE_NAME}" \
    ${MP_AUTO_UPDATE:+-e MP_AUTO_UPDATE="${MP_AUTO_UPDATE}"} \
    ${MP_UPDATE_INTERVAL:+-e MP_UPDATE_INTERVAL="${MP_UPDATE_INTERVAL}"} \
    ${MP_VERBOSE:+-e MP_VERBOSE="${MP_VERBOSE}"} \
    -v "${MP_SSH_PATH}:/home/mp/.ssh" \
    -v "${MP_CLAUDE_PATH}:/home/mp/.claude" \
    -v "${MP_DATA_PATH}:/data" \
    moneypenny

docker start "${CONTAINER_NAME}"

echo "${CONTAINER_NAME} container started."
