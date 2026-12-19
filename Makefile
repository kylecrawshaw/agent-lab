# Thin wrappers around hack/ and Tilt. `make help` lists them.
SHELL := /usr/bin/env bash
.DEFAULT_GOAL := help

AGENT ?= hello
PROMPT ?= Say hello and tell me where you are running.
BRIDGE_PORT ?= 8090

.PHONY: help
help: ## List targets
	@grep -hE '^[a-zA-Z_-]+:.*?## ' $(MAKEFILE_LIST) | awk 'BEGIN{FS=":.*?## "}{printf "  \033[36m%-14s\033[0m %s\n",$$1,$$2}'

.PHONY: env
env: ## Create .env from .env.example if it is missing
	@test -f .env || { cp .env.example .env && echo "created .env; add your model API key"; }

.PHONY: preflight
preflight: ## Check that the required tools are installed
	@source hack/lib.sh && need minikube kubectl helm tilt kagent jq curl docker && \
	  echo "minikube $$(minikube version --short)" && \
	  echo "kagent   $$(kagent version | jq -r .kagent_version) (repo pins $$KAGENT_VERSION)" && \
	  echo "tilt     $$(tilt version)" && echo "ok"

.PHONY: cluster
cluster: ## Create or start the minikube cluster (Kubernetes 1.37)
	hack/cluster-up.sh

.PHONY: up
up: env cluster ## Start everything with Tilt (UI at http://localhost:10350)
	hack/tilt.sh up

.PHONY: down
down: ## Remove what Tilt deployed (agents, bridge, Jaeger, demo); kagent stays
	hack/tilt.sh down

.PHONY: uninstall
uninstall: ## Remove kagent and Agent Substrate; keep the cluster
	hack/kagent-uninstall.sh

.PHONY: stop
stop: ## Stop the cluster and keep its state
	hack/cluster-down.sh

.PHONY: nuke
nuke: ## Delete the cluster and everything in it
	hack/cluster-down.sh --delete

.PHONY: invoke
invoke: ## Send PROMPT to AGENT over A2A, e.g. make invoke AGENT=k8s-triage PROMPT="..."
	hack/invoke.sh "$(AGENT)" "$(PROMPT)"

.PHONY: sessions
sessions: ## List agent Sessions (needs the kagent-api port-forward from Tilt)
	kagent agent session list

.PHONY: demo-crash
demo-crash: ## Deploy the crash-looping demo app (fires the crashloop-triage trigger)
	source hack/lib.sh && kc apply -f demo/crashloop.yaml

.PHONY: demo-clean
demo-clean: ## Remove the demo app
	source hack/lib.sh && kc delete -f demo/crashloop.yaml --ignore-not-found

.PHONY: demo-alert
demo-alert: ## Post demo/alert.json to the bridge's Alertmanager-style webhook
	curl -sS --fail-with-body -H 'Content-Type: application/json' --data @demo/alert.json localhost:$(BRIDGE_PORT)/webhooks/alert | jq .

.PHONY: test
test: ## Unit tests for the trigger bridge, shellcheck, and a kustomize render
	cd triggers/bridge && go test -race ./... && go vet ./...
	@if command -v shellcheck >/dev/null; then shellcheck -x -P hack hack/*.sh; else echo "shellcheck not installed; skipped"; fi
	kubectl kustomize agents >/dev/null
	kubectl kustomize triggers/bridge/deploy >/dev/null
	@echo ok
