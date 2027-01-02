# Image URL to use all building/pushing image targets
IMG ?= controller:latest
# YEAR defines the year value used for substituting the YEAR placeholder in the boilerplate header.
YEAR ?= $(shell date +%Y)

# Get the currently used golang install path (in GOPATH/bin, unless GOBIN is set)
ifeq (,$(shell go env GOBIN))
GOBIN=$(shell go env GOPATH)/bin
else
GOBIN=$(shell go env GOBIN)
endif

# CONTAINER_TOOL defines the container tool to be used for building images.
# Be aware that the target commands are only tested with Docker which is
# scaffolded by default. However, you might want to replace it to use other
# tools. (i.e. podman)
CONTAINER_TOOL ?= docker

# Setting SHELL to bash allows bash commands to be executed by recipes.
# Options are set to exit when a recipe line exits non-zero or a piped command fails.
SHELL = /usr/bin/env bash -o pipefail
.SHELLFLAGS = -ec

.PHONY: all
all: build

##@ General

# The help target prints out all targets with their descriptions organized
# beneath their categories. The categories are represented by '##@' and the
# target descriptions by '##'. The awk command is responsible for reading the
# entire set of makefiles included in this invocation, looking for lines of the
# file as xyz: ## something, and then pretty-format the target and help. Then,
# if there's a line with ##@ something, that gets pretty-printed as a category.
# More info on the usage of ANSI control characters for terminal formatting:
# https://en.wikipedia.org/wiki/ANSI_escape_code#SGR_parameters
# More info on the awk command:
# http://linuxcommand.org/lc3_adv_awk.php

.PHONY: help
help: ## Display this help.
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-15s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)

##@ Development

.PHONY: manifests
# The webhook output of controller-gen goes to a new temporary directory, and the trap deletes it.
# set -eu stops the recipe if mktemp fails. A controller-gen failure keeps its exit status.
# The Agent ingress guard is not generated, so no config/webhook output or default registration occurs.
manifests: controller-gen ## Generate ClusterRole and CustomResourceDefinition objects.
	set -eu; \
	webhook_out="$$(mktemp -d "$${TMPDIR:-/tmp}/koodam-webhook.XXXXXX")"; \
	crd_out="$$(mktemp -d "$${TMPDIR:-/tmp}/koodam-crd.XXXXXX")"; \
	trap 'rm -rf -- "$$webhook_out" "$$crd_out"' EXIT; \
	"$(CONTROLLER_GEN)" crd webhook paths="./..." output:crd:artifacts:config="$$crd_out" \
		output:webhook:artifacts:config="$$webhook_out"; \
	go run ./hack/crd-route "$$crd_out"
	go run ./hack/rbac-route "$(CONTROLLER_GEN)"
	go run ./hack/crd-optional config/crd/bases/core.koodam.dev_agents.yaml config/crd/bases/core.koodam.dev_workspaces.yaml
	go run ./hack/crd-descriptions config/crd/bases/core.koodam.dev_agents.yaml config/crd/bases/core.koodam.dev_workspaces.yaml config/apps/crd/bases/core.koodam.dev_appversions.yaml
	go run ./hack/agent-ingress-crd config/crd/bases/core.koodam.dev_agents.yaml config/agent-ingress/crd/bases/core.koodam.dev_agents.yaml

.PHONY: generate
generate: controller-gen conversion-gen ## Generate code containing DeepCopy, DeepCopyInto, and DeepCopyObject method implementations.
	"$(CONTROLLER_GEN)" object:headerFile="hack/boilerplate.go.txt",year=$(YEAR) paths="./..."
	sed 's/YEAR/$(YEAR)/' hack/boilerplate.go.txt | "$(CONVERSION_GEN)" --skip-unsafe --go-header-file /dev/stdin --output-file zz_generated.conversion.go ./api/v1alpha1

.PHONY: fmt
fmt: ## Run go fmt against code.
	go fmt ./...

.PHONY: vet
vet: ## Run go vet against code.
	go vet ./...

.PHONY: test
test: manifests generate fmt vet setup-envtest ## Run tests.
	assets="$$("$(ENVTEST)" use "$(ENVTEST_K8S_VERSION)" --installed-only --bin-dir "$(LOCALBIN)" -p path)"; \
	KUBEBUILDER_ASSETS="$$assets" go test $$(go list ./... | grep -v /e2e) -coverprofile cover.out

.PHONY: test-tools
test-tools: ## Run the Python tests of tools/.
	python3 -B -m unittest discover -s tests -p 'test_*.py'

.PHONY: check
check: test test-tools ## Run the local checks before a push.

.PHONY: guard-image-check
guard-image-check: ## Run the gateway guard hook in the pinned gateway image with docker.
	python3 -B hack/guard-image-check/check.py

# The e2e tests need kind, helm and kubectl. They build the manager image, load it into kind,
# and install charts/koodam with the bundled gateway. Then they run Agents and probe the
# credentials of each run after the run ends.
KIND_CLUSTER ?= koodam-test-e2e
# E2E_ARGS are more flags for go test, for example -ginkgo.label-filter=egress.
E2E_ARGS ?=

.PHONY: setup-test-e2e
setup-test-e2e: ## Set up a Kind cluster for e2e tests if it does not exist
	@command -v $(KIND) >/dev/null 2>&1 || { \
		echo "Kind is not installed. Please install Kind manually."; \
		exit 1; \
	}
	@command -v helm >/dev/null 2>&1 || { echo "Helm is not installed."; exit 1; }
	@case "$$($(KIND) get clusters)" in \
		*"$(KIND_CLUSTER)"*) \
			echo "Kind cluster '$(KIND_CLUSTER)' already exists. Skipping creation." ;; \
		*) \
			echo "Creating Kind cluster '$(KIND_CLUSTER)'..."; \
			$(KIND) create cluster --name $(KIND_CLUSTER) $(if $(KIND_NODE_IMAGE),--image $(KIND_NODE_IMAGE)) ;; \
	esac

.PHONY: test-e2e
test-e2e: setup-test-e2e manifests generate fmt vet ## Run the e2e tests. Expected an isolated environment using Kind.
	KIND=$(KIND) KIND_CLUSTER=$(KIND_CLUSTER) go test -tags=e2e ./test/e2e/ -v -ginkgo.v -timeout 50m $(E2E_ARGS)
	$(MAKE) cleanup-test-e2e

# The upgrade test installs the released chart on kind, makes one v1alpha1 object of each kind,
# upgrades to the chart and the image of this tree, and runs hack/migrate-storage.sh. It needs
# kind, helm, kubectl and access to the registry of the release. UPGRADE_ARGS are more flags for
# go test. The flag -count=1 turns off the test cache: go test does not see the charts, the
# images and the script as inputs, so a cached result does not show a change of them.
UPGRADE_ARGS ?=

.PHONY: test-upgrade
test-upgrade: setup-test-e2e manifests generate fmt vet ## Run the upgrade test from the last release on Kind.
	KIND=$(KIND) KIND_CLUSTER=$(KIND_CLUSTER) go test -tags=upgrade ./test/upgrade/ -run TestUpgrade -count=1 -v -timeout 40m $(UPGRADE_ARGS)
	$(MAKE) cleanup-test-e2e

.PHONY: cleanup-test-e2e
cleanup-test-e2e: ## Tear down the Kind cluster used for e2e tests
	@$(KIND) delete cluster --name $(KIND_CLUSTER)

.PHONY: lint
lint: golangci-lint ## Run golangci-lint linter
	"$(GOLANGCI_LINT)" run

.PHONY: lint-fix
lint-fix: golangci-lint ## Run golangci-lint linter and perform fixes
	"$(GOLANGCI_LINT)" run --fix

.PHONY: lint-config
lint-config: golangci-lint ## Verify golangci-lint linter configuration
	"$(GOLANGCI_LINT)" config verify

##@ Build

.PHONY: build
build: manifests generate fmt vet ## Build manager binary.
	go build -o bin/manager cmd/main.go

.PHONY: run
run: manifests generate fmt vet ## Run a controller from your host.
	go run ./cmd/main.go

# If you wish to build the manager image targeting other platforms you can use the --platform flag.
# (i.e. docker build --platform linux/arm64). However, you must enable docker buildKit for it.
# More info: https://docs.docker.com/develop/develop-images/build_enhancements/
# Override BASE_IMAGE to build from another registry, e.g.
# make docker-build IMG=<img> BASE_IMAGE=docker.io/library/golang:1.26
.PHONY: docker-build
docker-build: ## Build docker image with the manager.
	$(CONTAINER_TOOL) build $(if $(BASE_IMAGE),--build-arg BASE_IMAGE=$(BASE_IMAGE)) -t ${IMG} .

# WORKSPACE_IMG is the tag of the workspace image. The e2e tests build it and load it into kind.
WORKSPACE_IMG ?= koodam-workspace:dev

.PHONY: docker-build-workspace
docker-build-workspace: ## Build the workspace image from images/workspace.
	$(CONTAINER_TOOL) build -t ${WORKSPACE_IMG} images/workspace

# NOOKKU_IMG is the tag of the Nookku data image (#83). Each publication needs the approval of the
# maintainer. The build reads the 3 values of internal/evidence/nookku.pin.
NOOKKU_IMG ?= koodam-nookku:dev

.PHONY: docker-build-nookku
docker-build-nookku: ## Build the Nookku data image from images/nookku.
	$(CONTAINER_TOOL) build -f images/nookku/Dockerfile -t ${NOOKKU_IMG} \
		$$(sed -n 's/^\(NOOKKU_[A-Z0-9_]*\)=\([0-9a-f.]*\)$$/--build-arg \1=\2/p' internal/evidence/nookku.pin) .

# SPEND_API_IMG is the tag of the spend-api image (#406), the spend-api target of the root Dockerfile.
SPEND_API_IMG ?= koodam-spend-api:dev

.PHONY: docker-build-spend-api
docker-build-spend-api: ## Build the spend-api image from the spend-api target of the Dockerfile.
	$(CONTAINER_TOOL) build $(if $(BASE_IMAGE),--build-arg BASE_IMAGE=$(BASE_IMAGE)) --target spend-api -t ${SPEND_API_IMG} .

.PHONY: docker-push
docker-push: ## Push docker image with the manager.
	$(CONTAINER_TOOL) push ${IMG}

# PLATFORMS defines the target platforms for the manager image be built to provide support to multiple
# architectures. (i.e. make docker-buildx IMG=myregistry/mypoperator:0.0.1). To use this option you need to:
# - be able to use docker buildx. More info: https://docs.docker.com/build/buildx/
# - have enabled BuildKit. More info: https://docs.docker.com/develop/develop-images/build_enhancements/
# - be able to push the image to your registry (i.e. if you do not set a valid value via IMG=<myregistry/image:<tag>> then the export will fail)
# To adequately provide solutions that are compatible with multiple platforms, you should consider using this option.
PLATFORMS ?= linux/arm64,linux/amd64,linux/s390x,linux/ppc64le
.PHONY: docker-buildx
docker-buildx: ## Build and push docker image for the manager for cross-platform support
	# copy existing Dockerfile and insert --platform=${BUILDPLATFORM} into Dockerfile.cross, and preserve the original Dockerfile
	sed -e '1 s/\(^FROM\)/FROM --platform=\$$\{BUILDPLATFORM\}/; t' -e ' 1,// s//FROM --platform=\$$\{BUILDPLATFORM\}/' Dockerfile > Dockerfile.cross
	- $(CONTAINER_TOOL) buildx create --name koodam-builder
	$(CONTAINER_TOOL) buildx use koodam-builder
	- $(CONTAINER_TOOL) buildx build --push --platform=$(PLATFORMS) $(if $(BASE_IMAGE),--build-arg BASE_IMAGE=$(BASE_IMAGE)) --tag ${IMG} -f Dockerfile.cross .
	- $(CONTAINER_TOOL) buildx rm koodam-builder
	rm Dockerfile.cross

.PHONY: build-installer
build-installer: manifests generate kustomize ## Generate a consolidated YAML with CRDs and deployment.
	mkdir -p dist
	cd config/manager && "$(KUSTOMIZE)" edit set image controller=${IMG}
	"$(KUSTOMIZE)" build config/default > dist/install.yaml

##@ Helm

HELM ?= helm
CHART ?= charts/koodam

.PHONY: helm-sync
# LONG_RELEASE is a release name with the Helm maximum of 53 characters.
LONG_RELEASE ?= koodam-production-controller-eu-west-1-aaaaaaaaaaaaa

helm-sync: manifests ## Copy the CRD and the RBAC rules from config/ into the Helm chart.
	rm -f $(CHART)/files/*.yaml
	cp config/crd/bases/*.yaml $(CHART)/files/
	cp config/rbac/role.yaml $(CHART)/files/manager-role.yaml
	cp config/rbac/agent_ceiling_role.yaml $(CHART)/files/agent-ceiling-role.yaml
	cp config/rbac/leader_election_role.yaml $(CHART)/files/leader-election-role.yaml
	cp config/rbac/metrics_auth_role.yaml $(CHART)/files/metrics-auth-role.yaml
	cp config/rbac/spendbudget_viewer_role.yaml $(CHART)/files/spendbudget-viewer-role.yaml
	cp config/rbac/hold_viewer_role.yaml $(CHART)/files/hold-viewer-role.yaml
	cp config/rbac/approvalrecord_creator_role.yaml $(CHART)/files/approvalrecord-creator-role.yaml
	cp config/hold/admission/policy.yaml $(CHART)/files/hold-admission-policy.yaml
	cp config/apps/rbac/role.yaml $(CHART)/files/app-manager-role.yaml
	cp config/apps/admission/policy.yaml $(CHART)/files/app-admission-policy.yaml
	cp config/apps/crd/bases/core.koodam.dev_apps.yaml $(CHART)/files/app-crd-apps.yaml
	cp config/apps/crd/bases/core.koodam.dev_appversions.yaml $(CHART)/files/app-crd-appversions.yaml
	cp config/apps/crd/bases/core.koodam.dev_tenantquotas.yaml $(CHART)/files/app-crd-tenantquotas.yaml
	cp config/gateway/koodam_zone.py $(CHART)/files/litellm-zone-hook.py
	cp config/gateway/koodam_guard.py $(CHART)/files/litellm-guard-hook.py
	cp config/gateway/koodam_caller_key.py $(CHART)/files/litellm-caller-key-hook.py
	cp config/gateway/koodam_callers.py $(CHART)/files/litellm-callers-hook.py

# LITELLM_COMMIT pins the LiteLLM price file for koodam usage. Change it, then run make prices.
LITELLM_COMMIT ?= 191967c20781877d606885f03f50721ab825ba0a
LITELLM_RAW = https://raw.githubusercontent.com/BerriAI/litellm/$(LITELLM_COMMIT)
PRICES_DIR = internal/usage/prices

.PHONY: prices
prices: ## Make the LiteLLM price subset of koodam usage again from LITELLM_COMMIT.
	mkdir -p "$(LOCALBIN)"
	curl -fsSL "$(LITELLM_RAW)/model_prices_and_context_window.json" -o "$(LOCALBIN)/litellm-prices.json"
	curl -fsSL "$(LITELLM_RAW)/LICENSE" -o "$(LOCALBIN)/litellm-LICENSE"
	go run ./hack/litellm-prices -commit "$(LITELLM_COMMIT)" -license "$(LOCALBIN)/litellm-LICENSE" \
		"$(LOCALBIN)/litellm-prices.json" > "$(LOCALBIN)/litellm.json.tmp"
	mv "$(LOCALBIN)/litellm.json.tmp" "$(PRICES_DIR)/litellm.json"
	mv "$(LOCALBIN)/litellm-LICENSE" "$(PRICES_DIR)/LICENSE"

# GENERATED_YEAR is the year in the committed deepcopy header. Thus a new calendar year does not fail the check.
# The check leaves out the price files, because make prices needs the network and LITELLM_COMMIT.
GENERATED_YEAR = $(shell sed -n 's/^Copyright \([0-9]\{4\}\) .*/\1/p' api/v1alpha1/zz_generated.deepcopy.go | head -n 1)
GENERATED_EXCLUDE = ':(exclude)$(PRICES_DIR)/*.json'

.PHONY: generated-check
generated-check: ## Fail if a generated file is not the same as the generator output.
	@test -n "$(GENERATED_YEAR)" || { echo "The deepcopy header has no year."; exit 1; }
	$(MAKE) manifests generate helm-sync YEAR=$(GENERATED_YEAR)
	@git diff --exit-code -- . $(GENERATED_EXCLUDE) || \
		{ echo "A generated file is not up to date. Run 'make manifests generate helm-sync' and commit the result."; exit 1; }
	@new="$$(git ls-files --others --exclude-standard -- . $(GENERATED_EXCLUDE))"; \
		test -z "$$new" || { echo "$$new"; echo "The generators made new files. Add them."; exit 1; }

# HELM_GATEWAY_URL is a gateway address for the render checks of the existing mode.
HELM_GATEWAY_URL ?= http://litellm.example.svc:4000

# A check keeps the output of helm in a variable before it searches the output. In a pipe, grep -q stops
# at the first match, and then helm can fail because the pipe is closed.
.PHONY: helm-check
helm-check: helm-sync ## Fail if the Helm chart is not in sync with config/, then lint and render the chart.
	@git diff --exit-code -- $(CHART) || { echo "The chart is not in sync with config/. Run 'make helm-sync'."; exit 1; }
	@test -z "$$(git ls-files --others --exclude-standard -- $(CHART))" || { echo "The chart has new files. Run 'make helm-sync' and add them."; exit 1; }
	"$(HELM)" lint --strict $(CHART) --set gateway.url=$(HELM_GATEWAY_URL)
	"$(HELM)" lint --strict $(CHART) -f $(CHART)/values-ollama.yaml
	"$(HELM)" lint --strict $(CHART) -f $(CHART)/values-bundled.yaml
	@out="$$( "$(HELM)" template koodam $(CHART) --namespace koodam-system --set gateway.url=$(HELM_GATEWAY_URL) )" || exit 1; \
		grep -q -- "--job-ttl-seconds=86400$$" <<< "$$out" || { echo "The Deployment does not have --job-ttl-seconds=86400."; exit 1; }
	@out="$$( "$(HELM)" template koodam $(CHART) --namespace koodam-system --set gateway.url=$(HELM_GATEWAY_URL) \
		--set jobTTLSeconds=3600 )" || exit 1; \
		grep -q -- "--job-ttl-seconds=3600$$" <<< "$$out" || { echo "The chart ignores jobTTLSeconds."; exit 1; }
	@for v in 0 2147483648; do \
		out="$$( "$(HELM)" template koodam $(CHART) --namespace koodam-system --set gateway.url=$(HELM_GATEWAY_URL) \
		--set jobTTLSeconds=$$v 2>&1 )" && { echo "The chart must refuse jobTTLSeconds=$$v."; exit 1; }; \
		echo "$$out" | grep -q "jobTTLSeconds must be from 60 to 2147483647" || { echo "$$out"; exit 1; }; \
	done
	@out="$$( "$(HELM)" template koodam $(CHART) --namespace koodam-system 2>&1 )" && \
		{ echo "The existing mode must fail if gateway.url is empty."; exit 1; }; \
		echo "$$out" | grep -q "gateway.url is necessary" || { echo "$$out"; exit 1; }
	"$(HELM)" template koodam $(CHART) --namespace koodam-system -f $(CHART)/values-ollama.yaml > /dev/null
	"$(HELM)" template koodam $(CHART) --namespace koodam-system --set metrics.enabled=true --set gateway.url=$(HELM_GATEWAY_URL) > /dev/null
	@out="$$( "$(HELM)" template koodam $(CHART) --namespace koodam-system --set metrics.enabled=true \
		--set gateway.url=$(HELM_GATEWAY_URL) )" || exit 1; \
		if grep -q "^kind: ServiceMonitor$$" <<< "$$out"; then \
		echo "The ServiceMonitor must be off by default."; exit 1; fi
	@out="$$( "$(HELM)" template koodam $(CHART) --namespace koodam-system --set metrics.enabled=true \
		--set metrics.serviceMonitor.enabled=true --set metrics.serviceMonitor.interval=30s \
		--set gateway.url=$(HELM_GATEWAY_URL) )" || exit 1; \
		grep -q "^kind: ServiceMonitor$$" <<< "$$out" || \
		{ echo "The chart has no ServiceMonitor with metrics.serviceMonitor.enabled."; exit 1; }
	@n="$$( "$(HELM)" template koodam $(CHART) --namespace koodam-system --set metrics.enabled=true \
		--set metrics.serviceMonitor.enabled=true -f $(CHART)/values-bundled.yaml | \
		grep -c "app.kubernetes.io/component: metrics$$" )"; \
		test "$$n" = 2 || { echo "The metrics Service and the ServiceMonitor selector must have the component label, found $$n."; exit 1; }
	@out="$$( "$(HELM)" template koodam $(CHART) --namespace koodam-system --set metrics.serviceMonitor.enabled=true \
		--set gateway.url=$(HELM_GATEWAY_URL) 2>&1 )" && { echo "The chart must refuse a ServiceMonitor with no metrics."; exit 1; }; \
		echo "$$out" | grep -q "metrics.serviceMonitor.enabled needs metrics.enabled" || { echo "$$out"; exit 1; }
	"$(HELM)" template koodam $(CHART) --namespace koodam-system -f $(CHART)/values-bundled.yaml > /dev/null
	"$(HELM)" template koodam $(CHART) --namespace koodam-system -f $(CHART)/values-bundled.yaml \
		--set gateway.bundled.postgres.persistence.enabled=true --set gateway.bundled.postgres.passwordSecret.name=pg > /dev/null
	"$(HELM)" template $(LONG_RELEASE) $(CHART) --namespace koodam-system --set metrics.enabled=true \
		-f $(CHART)/values-bundled.yaml | \
		awk '/^kind: Service$$/{s=1} s && /^  name:/{n++; if (length($$2) > 63) {print "The Service name " $$2 " is too long."; exit 1}; s=0} END {if (n < 3) {print "The check found " n " Services, not 3."; exit 1}}'

##@ Deployment

ifndef ignore-not-found
  ignore-not-found = false
endif

.PHONY: install
install: manifests kustomize ## Install CRDs into the K8s cluster specified in ~/.kube/config.
	@out="$$( "$(KUSTOMIZE)" build config/crd 2>/dev/null || true )"; \
	if [ -n "$$out" ]; then echo "$$out" | "$(KUBECTL)" apply --server-side --force-conflicts -f -; else echo "No CRDs to install; skipping."; fi

.PHONY: uninstall
uninstall: manifests kustomize ## Uninstall CRDs from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	@out="$$( "$(KUSTOMIZE)" build config/crd 2>/dev/null || true )"; \
	if [ -n "$$out" ]; then echo "$$out" | "$(KUBECTL)" delete --ignore-not-found=$(ignore-not-found) -f -; else echo "No CRDs to delete; skipping."; fi

.PHONY: deploy
deploy: manifests kustomize ## Deploy controller to the K8s cluster specified in ~/.kube/config.
	cd config/manager && "$(KUSTOMIZE)" edit set image controller=${IMG}
	"$(KUSTOMIZE)" build config/default | "$(KUBECTL)" apply --server-side --force-conflicts -f -

.PHONY: undeploy
undeploy: kustomize ## Undeploy controller from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	"$(KUSTOMIZE)" build config/default | "$(KUBECTL)" delete --ignore-not-found=$(ignore-not-found) -f -

##@ Dependencies

## Location to install dependencies to
LOCALBIN ?= $(shell pwd)/bin
$(LOCALBIN):
	mkdir -p "$(LOCALBIN)"

## Tool Binaries
KUBECTL ?= kubectl
KIND ?= kind
# The node image for the e2e cluster. CI sets it. If empty, kind uses its default image.
KIND_NODE_IMAGE ?=
KUSTOMIZE ?= $(LOCALBIN)/kustomize
CONTROLLER_GEN ?= $(LOCALBIN)/controller-gen
CONVERSION_GEN ?= $(LOCALBIN)/conversion-gen
ENVTEST ?= $(LOCALBIN)/setup-envtest
GOLANGCI_LINT = $(LOCALBIN)/golangci-lint

## Tool Versions
KUSTOMIZE_VERSION ?= v5.8.1
CONTROLLER_TOOLS_VERSION ?= v0.22.0
# CODE_GENERATOR_VERSION is the version of conversion-gen. Keep it the same as k8s.io/apimachinery in go.mod.
CODE_GENERATOR_VERSION ?= v0.37.0

#ENVTEST_VERSION is the controller-runtime version to use for setup-envtest, derived from go.mod
ENVTEST_VERSION ?= $(shell v='$(call gomodver,sigs.k8s.io/controller-runtime)'; \
  [ -n "$$v" ] || { echo "Set ENVTEST_VERSION manually (controller-runtime replace has no tag)" >&2; exit 1; }; \
  printf '%s\n' "$$v")

#ENVTEST_K8S_VERSION is the version of Kubernetes to use for setting up ENVTEST binaries (i.e. 1.31)
ENVTEST_K8S_VERSION ?= $(shell v='$(call gomodver,k8s.io/api)'; \
  [ -n "$$v" ] || { echo "Set ENVTEST_K8S_VERSION manually (k8s.io/api replace has no tag)" >&2; exit 1; }; \
  printf '%s\n' "$$v" | sed -E 's/^v?[0-9]+\.([0-9]+).*/1.\1/')

GOLANGCI_LINT_VERSION ?= v2.13.1
.PHONY: kustomize
kustomize: $(KUSTOMIZE) ## Download kustomize locally if necessary.
$(KUSTOMIZE): $(LOCALBIN)
	$(call go-install-tool,$(KUSTOMIZE),sigs.k8s.io/kustomize/kustomize/v5,$(KUSTOMIZE_VERSION))

.PHONY: controller-gen
controller-gen: $(CONTROLLER_GEN) ## Download controller-gen locally if necessary.
$(CONTROLLER_GEN): $(LOCALBIN)
	$(call go-install-tool,$(CONTROLLER_GEN),sigs.k8s.io/controller-tools/cmd/controller-gen,$(CONTROLLER_TOOLS_VERSION))

.PHONY: conversion-gen
conversion-gen: $(CONVERSION_GEN) ## Download conversion-gen locally if necessary.
$(CONVERSION_GEN): $(LOCALBIN)
	$(call go-install-tool,$(CONVERSION_GEN),k8s.io/code-generator/cmd/conversion-gen,$(CODE_GENERATOR_VERSION))

.PHONY: setup-envtest
setup-envtest: envtest ## Download the binaries required for ENVTEST in the local bin directory.
	@echo "Setting up envtest binaries for Kubernetes version $(ENVTEST_K8S_VERSION)..."
	@for delay in 0 2 5 10; do \
		sleep "$$delay"; \
		if "$(ENVTEST)" use "$(ENVTEST_K8S_VERSION)" --bin-dir "$(LOCALBIN)" -p path; then \
			exit 0; \
		fi; \
	done; \
	echo "Error: Failed to set up envtest binaries for version $(ENVTEST_K8S_VERSION) after 4 attempts." >&2; \
	exit 1

.PHONY: envtest
envtest: $(ENVTEST) ## Download setup-envtest locally if necessary.
$(ENVTEST): $(LOCALBIN)
	$(call go-install-tool,$(ENVTEST),sigs.k8s.io/controller-runtime/tools/setup-envtest,$(ENVTEST_VERSION))

.PHONY: golangci-lint
golangci-lint: $(GOLANGCI_LINT) ## Download golangci-lint locally if necessary.
$(GOLANGCI_LINT): $(LOCALBIN)
	$(call go-install-tool,$(GOLANGCI_LINT),github.com/golangci/golangci-lint/v2/cmd/golangci-lint,$(GOLANGCI_LINT_VERSION))
	@test -f .custom-gcl.yml && { \
		echo "Building custom golangci-lint with plugins..." && \
		$(GOLANGCI_LINT) custom --destination $(LOCALBIN) --name golangci-lint-custom && \
		mv -f $(LOCALBIN)/golangci-lint-custom $(GOLANGCI_LINT); \
	} || true

# go-install-tool will 'go install' any package with custom target and name of binary, if it doesn't exist
# $1 - target path with name of binary
# $2 - package url which can be installed
# $3 - specific version of package
define go-install-tool
@[ -f "$(1)-$(3)" ] && [ "$$(readlink -- "$(1)" 2>/dev/null)" = "$(1)-$(3)" ] || { \
set -e; \
package=$(2)@$(3) ;\
echo "Downloading $${package}" ;\
rm -f "$(1)" ;\
GOBIN="$(LOCALBIN)" go install $${package} ;\
mv "$(LOCALBIN)/$$(basename "$(1)")" "$(1)-$(3)" ;\
} ;\
ln -sf "$$(realpath "$(1)-$(3)")" "$(1)"
endef

define gomodver
$(shell go list -m -f '{{if .Replace}}{{.Replace.Version}}{{else}}{{.Version}}{{end}}' $(1) 2>/dev/null)
endef
