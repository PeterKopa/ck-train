SHELL := /usr/bin/env bash
.DEFAULT_GOAL := help

KIND_CLUSTER_NAME ?= $(or $(CKTRAIN_KIND_CLUSTER),$(notdir $(CURDIR))-kind)

.PHONY: help
help:
	@echo "Verfuegbare Targets:"
	@echo "  make run               - startet ck-train lokal"
	@echo "  make check             - fuehrt lint, test, vuln-check aus"
	@echo "  make tilt-check        - prueft Tilt Installation/Setup"
	@echo "  make cluster-info      - zeigt kubectl cluster-info"
	@echo "  make get-nodes         - zeigt Nodes"
	@echo "  make kind-create       - erstellt Kind Cluster ($(KIND_CLUSTER_NAME))"
	@echo "  make kind-delete       - loescht Kind Cluster ($(KIND_CLUSTER_NAME))"
	@echo "  make cluster-health    - Kontext/API/Node-Health Check"
	@echo "  make tilt-up           - startet Tilt"

.PHONY: run
run:
	go run ./cmd/ck-train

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
	@CTX="$$(kubectl config current-context 2>&1)" || { echo "[health][error] Kein aktiver kube-context"; echo "$$CTX"; exit 1; }
	@echo "[health] current-context: $$CTX"
	@INFO="$$(kubectl cluster-info 2>&1)" || { echo "[health][error] Cluster API nicht erreichbar"; echo "$$INFO"; exit 1; }
	@echo "[health] cluster-info ok"
	@kubectl get nodes -o wide
	@NOT_READY="$$(kubectl get nodes --no-headers 2>/dev/null | awk '$$2 != "Ready" {print $$1}')"; \
	if [[ -n "$$NOT_READY" ]]; then \
		echo "[health][error] Nicht-Ready Nodes gefunden: $$NOT_READY"; \
		for node in $$NOT_READY; do \
			echo "[health][diag] node=$$node conditions"; \
			kubectl get node "$$node" -o jsonpath='{range .status.conditions[*]}{.type}={.status} {.reason}{"\\n"}{end}' || true; \
			echo "[health][diag] node=$$node non-running pods"; \
			kubectl get pods -A --field-selector "spec.nodeName=$$node" --no-headers 2>/dev/null | awk '$$4 != "Running" {print $$0}' || true; \
		done; \
		echo "[health][hint] Warte 1-2 Minuten nach Cluster-Create oder pruefe CNI/CoreDNS Pods in kube-system."; \
		exit 1; \
	fi
	@echo "[health] OK: API erreichbar und alle Nodes Ready"

.PHONY: tilt-up
tilt-up:
	tilt up

.PHONY: check
check:
	@echo "[check] golangci-lint"
	golangci-lint run ./...
	@echo "[check] go test"
	go test ./...
	@echo "[check] govulncheck"
	govulncheck ./...
	@echo "[check] OK"

.PHONY: tilt-check
tilt-check:
	@echo "[tilt] doctor"
	tilt doctor
