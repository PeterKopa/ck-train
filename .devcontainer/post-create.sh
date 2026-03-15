#!/usr/bin/env bash
set -euo pipefail


echo "[devcontainer] post-install starting"
export KIND_NODE_IMAGE="kindest/node:v1.35.0"

# Create kind network if it does not exist
if ! docker network ls --format '{{.Name}}' | grep -q '^kind$'; then
  docker network create -d=bridge --subnet=172.19.0.0/24 kind
fi

# Use workspace name as cluster name for stable, per-project clusters
WORKSPACE_NAME=$(basename "$PWD")
KIND_CLUSTER_NAME="${CKTRAIN_KIND_CLUSTER:-${WORKSPACE_NAME}-kind}"

# Create kind cluster if it does not exist
if ! kind get clusters | grep -q "^${KIND_CLUSTER_NAME}$"; then
  echo "[devcontainer] Creating Kind cluster: ${KIND_CLUSTER_NAME} with image ${KIND_NODE_IMAGE}"
  kind create cluster --image "${KIND_NODE_IMAGE}" --config .devcontainer/kindconfig.yaml --name "${KIND_CLUSTER_NAME}"

  # Always export kubeconfig (even if cluster already existed) 
  # cluster exists but kubeconfig was deleted
  kind export kubeconfig --name "${KIND_CLUSTER_NAME}"

  # Set kubectl context to use the workspace kubeconfig
  export KUBECONFIG="/home/vscode/.kube/config"
fi  

if [ -f go.mod ]; then
  go mod tidy
fi
