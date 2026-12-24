#!/bin/bash
set -euo pipefail

KUBECONFIG="${KUBECONFIG:-/home/vscode/.kube/config}"
export KUBECONFIG

# Mark workspace as safe for git
git config --global gpg.openpgp.program gpg
git config --global --add safe.directory "$PWD"

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
KINDCONFIG="${SCRIPT_DIR}/kindconfig.yaml"

# Use workspace name as cluster name for stable, per-project clusters
WORKSPACE_NAME="$(basename "$PWD")"
KIND_CLUSTER_NAME="${CKTRAIN_KIND_CLUSTER:-${WORKSPACE_NAME}-kind}"

run_post_create() {
  echo "[devcontainer] $1"
  bash "${SCRIPT_DIR}/post-create.sh"
  exit 0
}

# Check whether the cluster survived a devcontainer rebuild
CLUSTERS="$(kind get clusters)"
if ! grep -Fxq -- "${KIND_CLUSTER_NAME}" <<< "${CLUSTERS}"; then
  run_post_create "Kind cluster ${KIND_CLUSTER_NAME} not found; running post-create."
fi

# Recreate when kindconfig.yaml changed since the cluster was created
KINDCONFIG_STATE_VOLUME="ck-train-kindconfig-${KIND_CLUSTER_NAME}"
KINDCONFIG_STATE_OWNER_LABEL="ck-train.kindconfig-owner"
KINDCONFIG_STATE_OWNER="ck-train"
KINDCONFIG_STATE_HASH_LABEL="ck-train.kindconfig-sha256"
VOLUMES="$(docker volume ls --format '{{.Name}}')"
if grep -Fxq -- "${KINDCONFIG_STATE_VOLUME}" <<< "${VOLUMES}"; then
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
  if [ -n "${STATE_HASH}" ]; then
    KINDCONFIG_HASH_LINE="$(sha256sum -- "${KINDCONFIG}")"
    KINDCONFIG_HASH="${KINDCONFIG_HASH_LINE%% *}"
    if [ "${STATE_HASH}" != "${KINDCONFIG_HASH}" ]; then
      run_post_create "kindconfig.yaml changed; running post-create."
    fi
  fi
fi

CP_NAME="${KIND_CLUSTER_NAME}-control-plane"
ALL_CONTAINERS="$(docker ps -a --format '{{.Names}}')"
if ! grep -Fxq -- "${CP_NAME}" <<< "${ALL_CONTAINERS}"; then
  run_post_create "Kind control-plane container ${CP_NAME} missing; running post-create."
fi

# Start all kind nodes (control-plane and workers) that are stopped
REUSE_OK=true
RUNNING_CONTAINERS="$(docker ps --format '{{.Names}}')"
NODES="$(kind get nodes --name "${KIND_CLUSTER_NAME}")"
while IFS= read -r node; do
  if [ -z "${node}" ]; then
    continue
  fi
  if ! grep -Fxq -- "${node}" <<< "${RUNNING_CONTAINERS}"; then
    echo "[devcontainer] Starting Kind node: ${node}"
    if ! docker start "${node}" >/dev/null; then
      echo "[devcontainer] Failed to start Kind node: ${node}"
      REUSE_OK=false
      break
    fi
  fi
done <<< "${NODES}"

if [ "${REUSE_OK}" != "true" ]; then
  run_post_create "Failed to start Kind cluster nodes; running post-create."
fi

# Always update kubeconfig after restart (ports may change when container restarts)
echo "[devcontainer] Updating kubeconfig from kind cluster ${KIND_CLUSTER_NAME}"
if ! kind export kubeconfig --name "${KIND_CLUSTER_NAME}"; then
  run_post_create "Failed to export kubeconfig; running post-create."
fi

# Verify API connectivity with retries (cluster takes time to be ready)
MAX_WAIT_SECONDS=120
API_READY=false
API_ATTEMPT=0
DEADLINE=$((SECONDS + MAX_WAIT_SECONDS))
while [ "${SECONDS}" -lt "${DEADLINE}" ]; do
  API_ATTEMPT=$((API_ATTEMPT + 1))
  if kubectl get --raw=/healthz --request-timeout=5s >/dev/null 2>&1; then
    API_READY=true
    break
  fi
  echo "[devcontainer] Waiting for cluster API to be ready... (${API_ATTEMPT})"
  sleep 2
done

if [ "${API_READY}" != "true" ]; then
  run_post_create "Failed to reach Kubernetes API within ${MAX_WAIT_SECONDS}s; running post-create."
fi

if ! kubectl wait --for=condition=Ready nodes --all --timeout=120s >/dev/null; then
  run_post_create "Kind cluster nodes did not become Ready; running post-create."
fi

echo "[devcontainer] ✓ Kubernetes cluster ready (${KIND_CLUSTER_NAME})"
