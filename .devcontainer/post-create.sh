#!/usr/bin/env bash
set -euo pipefail


echo "[devcontainer] post-install starting"
export KIND_NODE_IMAGE="kindest/node:v1.37.0"

# Set kubectl and kind kubeconfig to use the workspace kubeconfig
export KUBECONFIG="/home/vscode/.kube/config"

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
KINDCONFIG="${SCRIPT_DIR}/kindconfig.yaml"

# Create kind network if it does not exist
NETWORKS="$(docker network ls --format '{{.Name}}')"
if ! grep -Fxq -- 'kind' <<< "${NETWORKS}"; then
  docker network create -d=bridge --subnet=172.19.0.0/24 kind
fi

# Use workspace name as cluster name for stable, per-project clusters
WORKSPACE_NAME="$(basename "$PWD")"
KIND_CLUSTER_NAME="${CKTRAIN_KIND_CLUSTER:-${WORKSPACE_NAME}-kind}"

# Track the kindconfig revision alongside the cluster across rebuilds
KINDCONFIG_STATE_VOLUME="ck-train-kindconfig-${KIND_CLUSTER_NAME}"
KINDCONFIG_STATE_OWNER_LABEL="ck-train.kindconfig-owner"
KINDCONFIG_STATE_OWNER="ck-train"
KINDCONFIG_STATE_HASH_LABEL="ck-train.kindconfig-sha256"
KINDCONFIG_HASH_LINE="$(sha256sum -- "${KINDCONFIG}")"
KINDCONFIG_HASH="${KINDCONFIG_HASH_LINE%% *}"

VOLUMES="$(docker volume ls --format '{{.Name}}')"
STATE_VOLUME_EXISTS=false
STATE_HASH=""
if grep -Fxq -- "${KINDCONFIG_STATE_VOLUME}" <<< "${VOLUMES}"; then
  STATE_VOLUME_EXISTS=true
  STATE_OWNER="$(docker volume inspect --format "{{ index .Labels \"${KINDCONFIG_STATE_OWNER_LABEL}\" }}" "${KINDCONFIG_STATE_VOLUME}")"
  if [ "${STATE_OWNER}" != "${KINDCONFIG_STATE_OWNER}" ]; then
    echo "[devcontainer] Error: volume ${KINDCONFIG_STATE_VOLUME} exists but is not owned by ck-train (${KINDCONFIG_STATE_OWNER_LABEL}=${STATE_OWNER}); refusing to reuse or modify it." >&2
    exit 1
  fi
  STATE_HASH="$(docker volume inspect --format "{{ index .Labels \"${KINDCONFIG_STATE_HASH_LABEL}\" }}" "${KINDCONFIG_STATE_VOLUME}")"
  if [ "${STATE_HASH}" = "<no value>" ]; then
    STATE_HASH=""
  fi
  if [ -n "${STATE_HASH}" ] && ! [[ "${STATE_HASH}" =~ ^[0-9a-f]{64}$ ]]; then
    echo "[devcontainer] Warning: volume ${KINDCONFIG_STATE_VOLUME} has an invalid kindconfig hash label; treating it as uninitialized." >&2
    STATE_HASH=""
  fi
fi

CLUSTERS="$(kind get clusters)"
NEED_CREATE=true

if grep -Fxq -- "${KIND_CLUSTER_NAME}" <<< "${CLUSTERS}"; then
  CP_NAME="${KIND_CLUSTER_NAME}-control-plane"
  ALL_CONTAINERS="$(docker ps -a --format '{{.Names}}')"
  if ! grep -Fxq -- "${CP_NAME}" <<< "${ALL_CONTAINERS}"; then
    echo "[devcontainer] Removing incomplete Kind cluster: ${KIND_CLUSTER_NAME} (control-plane container missing)"
    kind delete cluster --name "${KIND_CLUSTER_NAME}"
  else
    CP_IMAGE="$(docker inspect --format '{{.Config.Image}}' "${CP_NAME}")"
    if [ "${CP_IMAGE}" != "${KIND_NODE_IMAGE}" ]; then
      echo "[devcontainer] Removing Kind cluster: ${KIND_CLUSTER_NAME} (node image changed from ${CP_IMAGE} to ${KIND_NODE_IMAGE})"
      kind delete cluster --name "${KIND_CLUSTER_NAME}"
    elif [ "${STATE_VOLUME_EXISTS}" = "true" ] && [ -n "${STATE_HASH}" ] && [ "${STATE_HASH}" != "${KINDCONFIG_HASH}" ]; then
      echo "[devcontainer] Removing Kind cluster: ${KIND_CLUSTER_NAME} (kindconfig.yaml changed)"
      kind delete cluster --name "${KIND_CLUSTER_NAME}"
    else
      echo "[devcontainer] Reusing existing Kind cluster: ${KIND_CLUSTER_NAME}"
      REUSE_OK=true
      RUNNING_CONTAINERS="$(docker ps --format '{{.Names}}')"
      NODES="$(kind get nodes --name "${KIND_CLUSTER_NAME}")"
      while IFS= read -r node; do
        if [ -z "${node}" ]; then
          continue
        fi
        if ! grep -Fxq -- "${node}" <<< "${RUNNING_CONTAINERS}"; then
          echo "[devcontainer] Starting stopped node: ${node}"
          if ! docker start "${node}" >/dev/null; then
            echo "[devcontainer] Failed to start node: ${node}"
            REUSE_OK=false
            break
          fi
        fi
      done <<< "${NODES}"

      if [ "${REUSE_OK}" = "true" ]; then
        if ! kind export kubeconfig --name "${KIND_CLUSTER_NAME}"; then
          echo "[devcontainer] Failed to export kubeconfig for existing Kind cluster"
          REUSE_OK=false
        fi
      fi

      if [ "${REUSE_OK}" = "true" ]; then
        API_READY=false
        API_ATTEMPT=0
        DEADLINE=$((SECONDS + 120))
        while [ "${SECONDS}" -lt "${DEADLINE}" ]; do
          API_ATTEMPT=$((API_ATTEMPT + 1))
          if kubectl get --raw=/healthz --request-timeout=5s >/dev/null 2>&1; then
            API_READY=true
            break
          fi
          echo "[devcontainer] Waiting for reused cluster API... (${API_ATTEMPT})"
          sleep 2
        done
        if [ "${API_READY}" != "true" ]; then
          echo "[devcontainer] Reused cluster API did not become ready within 120s"
          REUSE_OK=false
        fi
      fi

      if [ "${REUSE_OK}" = "true" ]; then
        if ! kubectl wait --for=condition=Ready nodes --all --timeout=120s >/dev/null; then
          echo "[devcontainer] Reused cluster nodes did not become Ready"
          REUSE_OK=false
        fi
      fi

      if [ "${REUSE_OK}" = "true" ]; then
        echo "[devcontainer] Reused existing Kind cluster: ${KIND_CLUSTER_NAME}"
        NEED_CREATE=false
      else
        echo "[devcontainer] Removing Kind cluster for recreation: ${KIND_CLUSTER_NAME}"
        kind delete cluster --name "${KIND_CLUSTER_NAME}"
      fi
    fi
  fi
fi

if [ "${NEED_CREATE}" = "true" ]; then
  echo "[devcontainer] Creating Kind cluster: ${KIND_CLUSTER_NAME} with image ${KIND_NODE_IMAGE}"
  kind create cluster --image "${KIND_NODE_IMAGE}" --config "${KINDCONFIG}" --name "${KIND_CLUSTER_NAME}"
  kind export kubeconfig --name "${KIND_CLUSTER_NAME}"
  # Wait for all nodes to be Ready after a fresh cluster is created
  kubectl wait --for=condition=Ready nodes --all --timeout=120s >/dev/null
fi

# Record the kindconfig hash after the cluster is ready
if [ "${STATE_VOLUME_EXISTS}" = "false" ] || [ "${STATE_HASH}" != "${KINDCONFIG_HASH}" ]; then
  if [ "${STATE_VOLUME_EXISTS}" = "true" ]; then
    docker volume rm "${KINDCONFIG_STATE_VOLUME}" >/dev/null
  fi
  docker volume create \
    --label "${KINDCONFIG_STATE_OWNER_LABEL}=${KINDCONFIG_STATE_OWNER}" \
    --label "${KINDCONFIG_STATE_HASH_LABEL}=${KINDCONFIG_HASH}" \
    "${KINDCONFIG_STATE_VOLUME}" >/dev/null
fi

echo "[devcontainer] Kind cluster ready: ${KIND_CLUSTER_NAME}"

if [ -f go.mod ]; then
  go mod tidy
fi
