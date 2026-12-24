SHELL := /usr/bin/env bash
.DEFAULT_GOAL := help

KIND_CLUSTER_NAME ?= $(or $(CKTRAIN_KIND_CLUSTER),$(notdir $(CURDIR))-kind)

.PHONY: help
help:
	@echo "Available targets:"
	@echo "  make run               - start ck-train locally"
	@echo "  make test              - run Go tests without a cluster"
	@echo "  make test-integration  - test basic-workload on the devcontainer kind cluster"
	@echo "  make check             - run lint, tests, and vulnerability checks"
	@echo "  make tilt-check        - verify Tilt installation/setup"
	@echo "  make cluster-info      - show kubectl cluster-info"
	@echo "  make get-nodes         - show nodes"
	@echo "  make kind-create       - create Kind cluster ($(KIND_CLUSTER_NAME))"
	@echo "  make kind-delete       - delete Kind cluster ($(KIND_CLUSTER_NAME))"
	@echo "  make cluster-health    - context/API/node health check"
	@echo "  make tilt-up           - start Tilt"

.PHONY: run
run:
	go run ./cmd/ck-train

.PHONY: test
test:
	go test ./...

.PHONY: test-integration
test-integration: export CKTRAIN_KIND_CLUSTER := $(KIND_CLUSTER_NAME)
test-integration:
	go run ./internal/integration

.PHONY: cluster-info
cluster-info:
	kubectl cluster-info

.PHONY: get-nodes
get-nodes:
	kubectl get nodes -o wide

.PHONY: kind-create
kind-create:
	kind create cluster --config .devcontainer/kindconfig.yaml --name $(KIND_CLUSTER_NAME)

.PHONY: kind-delete
kind-delete:
	kind delete cluster --name $(KIND_CLUSTER_NAME)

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
	tilt up

.PHONY: check
check:
	@echo "[check] golangci-lint"
	golangci-lint run ./...
	@echo "[check] go test"
	go test ./...
	@echo "[check] jactionlint"
	jactionlint
	@echo "[check] govulncheck"
	govulncheck ./...
	@echo "[check] OK"

.PHONY: tilt-check
tilt-check:
	@echo "[tilt] doctor"
	tilt doctor
