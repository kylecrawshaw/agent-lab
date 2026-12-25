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

.PHONY: kagent-cli
kagent-cli: ## Download the pinned kagent CLI into ./bin and check its SHA-256
	hack/install-kagent-cli.sh

.PHONY: preflight
preflight: ## Check that the required tools are installed
	@source hack/lib.sh && need minikube kubectl helm tilt kagent jq curl docker go && \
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
down: ## Remove what Tilt deployed (agents, bridge, Grafana, demo); kagent stays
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

.PHONY: gitops-up
gitops-up: env ## GitOps cluster: second minikube profile, Argo CD, tailnet-only apps (deploy/gitops/README.md)
	hack/gitops-up.sh

.PHONY: gitops-status
gitops-status: ## Argo CD apps and tailnet ingresses on the GitOps cluster
	@source hack/lib.sh && kubectl --context "$$GITOPS_PROFILE" -n argocd get applications && \
	  kubectl --context "$$GITOPS_PROFILE" get ingress -A -l agent-lab.dev/tailnet=true

.PHONY: gitops-password
gitops-password: ## Print the admin passwords for Argo CD and Grafana (user admin for both)
	@source hack/lib.sh && \
	  printf 'Argo CD: ' && { kubectl --context "$$GITOPS_PROFILE" -n argocd get secret argocd-initial-admin-secret \
	    -o jsonpath='{.data.password}' 2>/dev/null | base64 -d || printf '(initial secret deleted; use the password you set)'; } && echo && \
	  printf 'Grafana: ' && kubectl --context "$$GITOPS_PROFILE" -n observability get secret grafana-admin \
	    -o jsonpath='{.data.password}' | base64 -d && echo

.PHONY: gitops-stop
gitops-stop: ## Stop the GitOps cluster and keep its state
	hack/gitops-down.sh

.PHONY: gitops-nuke
gitops-nuke: ## Take the GitOps apps off the tailnet and delete that cluster
	hack/gitops-down.sh --delete

.PHONY: invoke
invoke: ## Send PROMPT to AGENT over A2A, e.g. make invoke AGENT=k8s-triage PROMPT="..."
	hack/invoke.sh "$(AGENT)" "$(PROMPT)"

.PHONY: ask
ask: ## Ask the company concierge, e.g. make ask PROMPT="How much parental leave do I get?"
	hack/invoke.sh concierge "$(PROMPT)"

.PHONY: openrouter
openrouter: ## Send PROMPT straight to OpenRouter (no cluster), e.g. make openrouter OPENROUTER_MODEL=anthropic/claude-opus-5.5
	hack/openrouter.sh "$(PROMPT)"

.PHONY: skills
skills: ## Re-pin the skills library digest after editing skills/ (no push; Tilt pushes)
	hack/skills-publish.sh --no-push

.PHONY: skills-check
skills-check: ## Fail if skills/ and agents/skills-library/skills-digest.yaml disagree
	@tmp=$$(mktemp) && trap 'rm -f $$tmp' EXIT && \
	  (cd tools/skillpack && go run . --dir ../../skills/acme --ref localhost:5000/skills/acme --write $$tmp) && \
	  cmp -s $$tmp agents/skills-library/skills-digest.yaml || { echo "skills digest is stale: run make skills and commit agents/skills-library/skills-digest.yaml"; exit 1; }

.PHONY: slack-app
slack-app: ## Create the Slack app with the Slack CLI (interactive); run again to push manifest changes
	hack/slack-app.sh

.PHONY: secrets
secrets: ## Copy Slack and connector keys from .env into Kubernetes Secrets
	hack/secrets.sh

.PHONY: sessions
sessions: ## List agent Sessions (needs the kagent-api port-forward from Tilt)
	source hack/lib.sh && kagent agent session list

.PHONY: demo-crash
demo-crash: ## Deploy the crash-looping demo app (fires the crashloop-triage trigger)
	source hack/lib.sh && kc apply -f demo/crashloop.yaml

.PHONY: demo-clean
demo-clean: ## Remove the demo app
	source hack/lib.sh && kc delete -f demo/crashloop.yaml --ignore-not-found

.PHONY: demo-alert
demo-alert: ## Post demo/alert.json to the bridge's Alertmanager-style webhook
	curl -sS --fail-with-body -H 'Content-Type: application/json' --data @demo/alert.json localhost:$(BRIDGE_PORT)/webhooks/alert | jq .

.PHONY: test-hack
test-hack: ## Run the bats tests for hack/ (no cluster; needs bats)
	bats test/hack

# Every directory with a go.mod; CI discovers them the same way.
GO_MODULES := $(patsubst ./%/go.mod,%,$(shell find . -name go.mod -not -path ./.git/\* | sort))

.PHONY: test
test: ## Go tests, shellcheck, the skills digest check, and kustomize renders (what CI runs)
	for m in $(GO_MODULES); do (cd $$m && go test -race ./... && go vet ./...) || exit 1; done
	@$(MAKE) --no-print-directory skills-check
	@if command -v bats >/dev/null; then bats test/hack; else echo "bats not installed; skipped"; fi
	@if command -v shellcheck >/dev/null; then shellcheck -x -P hack hack/*.sh; else echo "shellcheck not installed; skipped"; fi
	kubectl kustomize agents >/dev/null
	kubectl kustomize triggers/bridge/deploy >/dev/null
	kubectl kustomize triggers/slack/deploy >/dev/null
	kubectl kustomize company >/dev/null
	kubectl kustomize platform/observability >/dev/null
	for d in deploy/gitops/apps deploy/gitops/tailnet deploy/gitops/overlays/*/; do \
	  [[ -f $$d/kustomization.yaml ]] && grep -q '^kind: Component' $$d/kustomization.yaml && continue; \
	  kubectl kustomize "$$d" >/dev/null || exit 1; done
	kubectl kustomize agents/company >/dev/null
	for c in agents/connectors/*/; do kubectl kustomize "$$c" >/dev/null || exit 1; done
	@echo ok
