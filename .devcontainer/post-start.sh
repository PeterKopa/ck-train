#!/bin/bash
set -euo pipefail

KUBECONFIG="${KUBECONFIG:-/home/vscode/.kube/config}"
export KUBECONFIG

# Mark workspace as safe for git
git config --global gpg.openpgp.program gpg
git config --global --add safe.directory "$PWD"

# Use workspace name as cluster name for stable, per-project clusters
WORKSPACE_NAME=$(basename "$PWD")
KIND_CLUSTER_NAME="${CKTRAIN_KIND_CLUSTER:-${WORKSPACE_NAME}-kind}"

# Ensure control-plane container exists and is running
CP_NAME="${KIND_CLUSTER_NAME}-control-plane"
if ! docker ps --format '{{.Names}}' | grep -q "^$CP_NAME$"; then
  if docker ps -a --format '{{.Names}}' | grep -q "^$CP_NAME$"; then
    echo "[devcontainer] Starting kind cluster container: $CP_NAME"
    docker start "$CP_NAME" || true
    # Wait for container to be healthy
    sleep 3
  else
    echo "[devcontainer] Kind cluster $CP_NAME not found. Please recreate with post-install."
    exit 1
  fi
fi

# Always update kubeconfig after restart (ports may change when container restarts)
echo "[devcontainer] Updating kubeconfig from kind cluster $KIND_CLUSTER_NAME"
kind export kubeconfig --name "$KIND_CLUSTER_NAME"

# Verify connectivity with retries (cluster takes time to be ready)
MAX_RETRIES=10
RETRY=0
while [ $RETRY -lt $MAX_RETRIES ]; do
  if kubectl get --raw=/healthz >/dev/null 2>&1; then
    echo "[devcontainer] ✓ Kubernetes cluster ready"
    break
  fi
  RETRY=$((RETRY + 1))
  echo "[devcontainer] Waiting for cluster to be ready... ($RETRY/$MAX_RETRIES)"
  sleep 1
done

if [ $RETRY -ge $MAX_RETRIES ]; then
  echo "[devcontainer] ✗ Failed to reach Kubernetes cluster at $KUBECONFIG after $MAX_RETRIES attempts"
  exit 1
fi
