SHELL := /usr/bin/env bash
.DEFAULT_GOAL := help

# Capture raw overrides as data via $(value) so Make does not expand them;
# recipes resolve and validate the data in the shell before quoting each use.
RAW_KIND_CLUSTER_NAME := $(value KIND_CLUSTER_NAME)
RAW_CKTRAIN_KIND_CLUSTER := $(value CKTRAIN_KIND_CLUSTER)
unexport KIND_CLUSTER_NAME CKTRAIN_KIND_CLUSTER
export RAW_KIND_CLUSTER_NAME RAW_CKTRAIN_KIND_CLUSTER

# Precedence: KIND_CLUSTER_NAME, then CKTRAIN_KIND_CLUSTER, then <directory>-kind.
# An invalid derived default falls back to ck-train-kind; invalid overrides fail.
resolve_kind_cluster_name = cluster_source=""; cluster_name=""; if [ -n "$${RAW_KIND_CLUSTER_NAME:-}" ]; then cluster_source="KIND_CLUSTER_NAME"; cluster_name="$$RAW_KIND_CLUSTER_NAME"; elif [ -n "$${RAW_CKTRAIN_KIND_CLUSTER:-}" ]; then cluster_source="CKTRAIN_KIND_CLUSTER"; cluster_name="$$RAW_CKTRAIN_KIND_CLUSTER"; else cluster_source="derived directory default"; cluster_base="$$(basename "$$PWD")"; cluster_name="$${cluster_base}-kind"; if ! [[ "$$cluster_name" =~ ^[A-Za-z0-9._-]+$$ ]]; then cluster_name="ck-train-kind"; fi; fi; if ! [[ "$$cluster_name" =~ ^[A-Za-z0-9._-]+$$ ]]; then printf 'invalid kind cluster name from %s: must match ^[A-Za-z0-9._-]+$$\n' "$$cluster_source" >&2; exit 2; fi

.PHONY: help
help:
	@set -euo pipefail; $(resolve_kind_cluster_name); \
	printf 'Available targets:\n'; \
	printf '  make run               - start ck-train locally\n'; \
	printf '  make test              - run Go tests without a cluster\n'; \
	printf '  make test-integration  - test basic-workload on the devcontainer kind cluster\n'; \
	printf '  make check             - run lint, tests, and vulnerability checks\n'; \
	printf '  make tilt-check        - verify Tilt installation/setup\n'; \
	printf '  make cluster-info      - show kubectl cluster-info\n'; \
	printf '  make get-nodes         - show nodes\n'; \
	printf '  make kind-create       - create Kind cluster (%s)\n' "$$cluster_name"; \
	printf '  make kind-delete       - delete Kind cluster (%s)\n' "$$cluster_name"; \
	printf '  make cluster-health    - context/API/node health check\n'; \
	printf '  make tilt-up           - start Tilt\n'

.PHONY: run
run:
	@set -euo pipefail; $(resolve_kind_cluster_name); \
	export CKTRAIN_KIND_CLUSTER="$$cluster_name"; \
	go run ./cmd/ck-train

.PHONY: test
test:
	go test ./...

.PHONY: test-integration
test-integration:
	@set -euo pipefail; $(resolve_kind_cluster_name); \
	export CKTRAIN_KIND_CLUSTER="$$cluster_name"; \
	go run ./internal/integration

.PHONY: cluster-info
cluster-info:
	kubectl cluster-info

.PHONY: get-nodes
get-nodes:
	kubectl get nodes -o wide

.PHONY: kind-create
kind-create:
	@set -euo pipefail; $(resolve_kind_cluster_name); \
	kind create cluster --config .devcontainer/kindconfig.yaml --name="$$cluster_name"

.PHONY: kind-delete
kind-delete:
	@set -euo pipefail; $(resolve_kind_cluster_name); \
	kind delete cluster --name="$$cluster_name"

.PHONY: cluster-health
cluster-health:
	@echo "[health] kube context"
	@CTX="$$(kubectl config current-context 2>&1)" && \
		echo "[health] current-context: $$CTX" || { \
			echo "[health][error] No active kube context"; \
			echo "$$CTX"; \
			exit 1; \
		}
	@INFO="$$(kubectl cluster-info 2>&1)" || { echo "[health][error] Cluster API unreachable"; echo "$$INFO"; exit 1; }
	@echo "[health] cluster-info ok"
	@kubectl get nodes -o wide
	@NOT_READY="$$(kubectl get nodes --no-headers 2>/dev/null | awk '$$2 !~ /^Ready/ {print $$1}')"; \
	if [[ -n "$$NOT_READY" ]]; then \
		echo "[health][error] Found non-Ready nodes: $$NOT_READY"; \
		for node in $$NOT_READY; do \
			echo "[health][diag] node=$$node conditions"; \
			kubectl get node "$$node" -o jsonpath='{range .status.conditions[*]}{.type}={.status} {.reason}{"\\n"}{end}' || true; \
			echo "[health][diag] node=$$node non-running pods"; \
			kubectl get pods -A --field-selector "spec.nodeName=$$node" --no-headers 2>/dev/null | awk '$$4 != "Running" {print $$0}' || true; \
		done; \
		echo "[health][hint] Wait 1-2 minutes after cluster creation or check CNI/CoreDNS pods in kube-system."; \
		exit 1; \
	fi
	@echo "[health] OK: API reachable and all nodes Ready"

.PHONY: tilt-up
tilt-up:
	@set -euo pipefail; $(resolve_kind_cluster_name); \
	export CKTRAIN_KIND_CLUSTER="$$cluster_name"; \
	tilt up

.PHONY: check
check:
	@echo "[check] golangci-lint"
	golangci-lint run ./...
	@echo "[check] go test"
	go test ./...
	@echo "[check] arbitre"
	arbitre
	@echo "[check] govulncheck"
	govulncheck ./...
	@echo "[check] OK"

.PHONY: tilt-check
tilt-check:
	@echo "[tilt] doctor"
	tilt doctor
