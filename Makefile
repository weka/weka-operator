# CHANNELS define the bundle channels used in the bundle.
# Add a new line here if you would like to change its default config. (E.g CHANNELS = "candidate,fast,stable")
# To re-generate a bundle for other specific channels without changing the standard setup, you can:
# - use the CHANNELS as arg of the bundle target (e.g make bundle CHANNELS=candidate,fast,stable)
# - use environment variables to overwrite this value (e.g export CHANNELS="candidate,fast,stable")
ifneq ($(origin CHANNELS), undefined)
BUNDLE_CHANNELS := --channels=$(CHANNELS)
endif

# DEFAULT_CHANNEL defines the default channel used in the bundle.
# Add a new line here if you would like to change its default config. (E.g DEFAULT_CHANNEL = "stable")
# To re-generate a bundle for any other default channel without changing the default setup, you can:
# - use the DEFAULT_CHANNEL as arg of the bundle target (e.g make bundle DEFAULT_CHANNEL=stable)
# - use environment variables to overwrite this value (e.g export DEFAULT_CHANNEL="stable")
ifneq ($(origin DEFAULT_CHANNEL), undefined)
BUNDLE_DEFAULT_CHANNEL := --default-channel=$(DEFAULT_CHANNEL)
endif
BUNDLE_METADATA_OPTS ?= $(BUNDLE_CHANNELS) $(BUNDLE_DEFAULT_CHANNEL)

# IMAGE_TAG_BASE defines the docker.io namespace and part of the image name for remote images.
# This variable is used to construct full image tags for bundle and catalog images.
#
# For example, running 'make bundle-build bundle-push catalog-build catalog-push' will build and push both
# weka.io/weka-operator-bundle:$VERSION and weka.io/weka-operator-catalog:$VERSION.
#IMAGE_TAG_BASE ?= weka.io/weka-operator

# Determine repository name based on branch
# Use production repository for any release/* branch, otherwise use -dev repository
CURRENT_BRANCH := $(shell git rev-parse --abbrev-ref HEAD 2>/dev/null || echo "unknown")
ifneq ($(findstring release/,$(CURRENT_BRANCH)),)
REPO ?= quay.io/weka.io/weka-operator
else
REPO ?= quay.io/weka.io/weka-operator-dev
endif
VERSION ?= dev-$(shell git rev-parse --short HEAD)
DEPLOY_CONTROLLER ?= true
WH_ENABLE_INSECURE ?= false
WH_ENDPOINT ?= https://api.home.weka.io
WH_CACERT_SECRET ?=
OTEL_EXPORTER_OTLP_ENDPOINT ?=
ENABLE_CLUSTER_API ?= false
SKIP_CRD_INSTALL ?= false
RECONCILE_TIMEOUT ?= 10m
KUBE_EXEC_TIMEOUT ?= 2m
METRICS_CLUSTERS_ENABLED ?= true
METRICS_CONTAINERS_ENABLED ?= true
METRICS_POD_METRICS_ENABLED ?= true
CLEANUP_REMOVED_NODES ?= true
CLEANUP_BACKENDS_ON_NODE_SELECTOR_MISMATCH ?= false
CLEANUP_CLIENTS_ON_NODE_SELECTOR_MISMATCH ?= false
CLEANUP_CONTAINERS_ON_TOLERATIONS_MISMATCH ?= false

SIGN_DRIVES_IMAGE ?= quay.io/weka.io/weka-sign-tool:b1fa0a139479f2489d176a6f1235c36beb179410_x86_64

# Optional environment variable to specify custom values.yaml for Helm
VALUES_YAML ?= charts/weka-operator/values.yaml

# Set the Operator SDK version to use. By default, what is installed on the system is used.
# This is useful for CI or a project to utilize a specific version of the operator-sdk toolkit.
OPERATOR_SDK_VERSION ?= v1.32.0

# Image URL to use all building/pushing image targets
#IMG ?= $(REPO):$(VERSION)
# ENVTEST_K8S_VERSION refers to the version of kubebuilder assets to be downloaded by envtest binary.
ENVTEST_K8S_VERSION = 1.26.0

# Get the currently used golang install path (in GOPATH/bin, unless GOBIN is set)
ifeq (,$(shell go env GOBIN))
GOBIN=$(shell go env GOPATH)/bin
else
GOBIN=$(shell go env GOBIN)
endif

# Setting SHELL to bash allows bash commands to be executed by recipes.
# Options are set to exit when a recipe line exits non-zero or a piped command fails.
SHELL = /usr/bin/env bash -o pipefail
.SHELLFLAGS = -ec

.PHONY: all
all: build

##@ General

# The help target prints out all targets with their descriptions organized
# beneath their categories. The categories are represented by '##@' and the
# target descriptions by '##'. The awk commands is responsible for reading the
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

CRD_TYPES = pkg/weka-k8s-api/api/v1alpha1/driveclaims_types.go \
		pkg/weka-k8s-api/api/v1alpha1/container_types.go \
		pkg/weka-k8s-api/api/v1alpha1/wekacluster_types.go \
		pkg/weka-k8s-api/api/v1alpha1/wekamanualoperation_types.go \
		pkg/weka-k8s-api/api/v1alpha1/wekapolicy_types.go

.PHONY: crd
crd: ## Generate CustomResourceDefinition objects.
	mkdir -p charts/weka-operator/crds/
	rm -f charts/weka-operator/crds/*
	$(CONTROLLER_GEN) crd paths="./pkg/weka-k8s-api/..." output:crd:artifacts:config=charts/weka-operator/crds
	$(CONTROLLER_GEN) crd paths="./pkg/weka-k8s-api/..." output:crd:artifacts:config=pkg/weka-k8s-api/crds/v1alpha1

RBAC = charts/weka-operator/files/rbac/role.yaml
$(RBAC): internal/controllers/*.go internal/controllers/*/*.go internal/admission/*.go internal/platformrbac/*.go

.PHONY: rbac
rbac: $(RBAC) ## Generate RBAC objects.
	mkdir -p charts/weka-operator/files/rbac charts/weka-operator/files/rbac/platform
	$(CONTROLLER_GEN) rbac:roleName=weka-operator-manager-role paths="./internal/controllers/..." paths="./internal/admission/..." output:rbac:artifacts:config=charts/weka-operator/files/rbac
	$(CONTROLLER_GEN) rbac:roleName=weka-operator-platform-role paths="./internal/platformrbac/..." output:rbac:artifacts:config=charts/weka-operator/files/rbac/platform

.PHONY: manifests
manifests: crd rbac api-docs## Generate WebhookConfiguration, ClusterRole and CustomResourceDefinition objects.

api-docs: ## Generate API reference documentation from source files
	@echo "Generating API documentation..."
	@mkdir -p doc/api_dump
	@go run scripts/gen-api-docs.go

.PHONY: helm-docs
helm-docs: ## Generate the Helm chart README from values.yaml.
	$(HELM_DOCS) --chart-search-root charts/weka-operator

.PHONY: generate
generate: helm-docs ## Generate code containing DeepCopy, DeepCopyInto, and DeepCopyObject method implementations.
	$(CONTROLLER_GEN) object:headerFile="" paths="./pkg/weka-k8s-api/..."

.PHONY: fmt
fmt: ## Run go fmt against code.
	go fmt ./...

.PHONY: vet
vet: ## Run go vet against code.
	go vet ./...

.PHONY: lint
lint: check-ainav lint-go lint-deadcode ## Run navigation checks, golangci-lint, and deadcode.

.PHONY: check-ainav
check-ainav: ## Check navigation Markdown file size limits.
	python3 scripts/check-ainav.py

.PHONY: lint-go
lint-go: ## Run golangci-lint against code.
	golangci-lint run ./...

.PHONY: lint-deadcode
lint-deadcode: ## Run deadcode analysis (includes test coverage).
	deadcode -test ./...

.PHONY: lint-govulncheck
lint-govulncheck: ## Run govulncheck against known vulnerability database.
	govulncheck ./...

.PHONY: lint-fix
lint-fix: ## Run golangci-lint and auto-fix issues where possible.
	golangci-lint run --fix ./...

.PHONY: test
test: ## Run tests.
	go test -v ./internal/... -coverprofile cover.out
	cd pkg/weka-k8s-api && go test -v ./...

.PHONY: test-e2e
test-e2e: ## Run e2e tests.
	# WEKA_IMAGE and CLUSTER_NAME must be set in the environment.
	go test -v -tags e2e ./test -run TestHappyPath -weka-image "${WEKA_IMAGE}" -cluster-name ${CLUSTER_NAME} -debug -timeout 30m -cleanup=false

CLUSTER_SAMPLE=config/samples/weka_v1alpha1_cluster.yaml
.PHONY: cluster-sample
cluster-sample: ## Deploy sample cluster CRD
	kubectl apply -f $(CLUSTER_SAMPLE)

##@ Build

.PHONY: build
build: ## Build the operator binary.
	go build ./...

.PHONY: build-weka-capacity
build-weka-capacity: ## Build the weka-capacity dry-run CLI binary into bin/.
	go build -o bin/weka-capacity ./cmd/weka-capacity

.PHONY: run-weka-capacity
run-weka-capacity: ## Run the weka-capacity CLI (pass args via ARGS, e.g. ARGS="explore-nodes -n weka-operator-system").
	go run ./cmd/weka-capacity $(ARGS)

.PHONY: verify
verify: ## Verify go.mod is tidy and generated files are current.
	go mod tidy
	git diff --exit-code go.mod go.sum
	$(MAKE) generate
	$(MAKE) manifests
	git diff --exit-code

.PHONY: clean
clean: ## Clean build artifacts.
	find . -name 'mock_*.go' -delete
	find . -name 'prog.bin' -delete
	rm -rf dist
	rm -rf cover.out cover.html

.PHONY: dev
dev:
	$(MAKE) build VERSION=${VERSION} REPO=${REPO}
	$(MAKE) docker-push VERSION=${VERSION} REPO=${REPO}
	- $(MAKE) undeploy
	- $(MAKE) uninstall
	$(MAKE) deploy VERSION=${VERSION} REPO=${REPO}

.PHONY: devupdate
devupdate:
	$(MAKE) build VERSION=${VERSION} REPO=${REPO}
	$(MAKE) docker-push VERSION=${VERSION} REPO=${REPO}
	$(MAKE) deploy VERSION=${VERSION} REPO=${REPO}

.PHONY: run
run: generate manifests install fmt vet deploy runcontroller ## Run a controller from your host.
	;

.PHONY: runocp
runocp: generate manifests install fmt vet deployocp runcontroller ## Run a controller from your host.
	;

.PHONY: runcontroller
runcontroller: ## Run a controller from your host.
	WEKA_OPERATOR_MAINTENANCE_SA_NAME=weka-operator-maintenance \
	WEKA_OPERATOR_WEKA_HOME_ENDPOINT=${WH_ENDPOINT} \
	WEKA_OPERATOR_WEKA_HOME_INSECURE="${WH_ENABLE_INSECURE}" \
	WEKA_OPERATOR_WEKA_HOME_CACERT_SECRET="${WH_CACERT_SECRET}" \
	WEKA_OCP_PULL_SECRET=ocp-buildkit-secret \
	WEKA_OCP_TOOLKIT_IMAGE_BASE_URL=quay.io/openshift-release-dev/ocp-v4.0-art-dev \
	WEKA_COS_SERVICE_ACCOUNT_SECRET=weka-builder \
	WEKA_COS_ALLOW_HUGEPAGE_CONFIG=true \
	OTEL_DEPLOYMENT_IDENTIFIER="dev"-${USER} \
	WEKA_COS_GLOBAL_HUGEPAGE_SIZE=2M \
	WEKA_COS_GLOBAL_HUGEPAGE_COUNT=2000 \
	OPERATOR_DEV_MODE=true \
	OTEL_EXPORTER_OTLP_ENDPOINT="$(OTEL_EXPORTER_OTLP_ENDPOINT)" \
	VERSION=${VERSION} \
	LOG_LEVEL=0 \
	LOG_TIME_ONLY=true \
	ENABLE_CLUSTER_API=$(ENABLE_CLUSTER_API) \
	RECONCILE_TIMEOUT=$(RECONCILE_TIMEOUT) \
	KUBE_EXEC_TIMEOUT=$(KUBE_EXEC_TIMEOUT) \
	METRICS_CLUSTERS_ENABLED=$(METRICS_CLUSTERS_ENABLED) \
	METRICS_CONTAINERS_ENABLED=$(METRICS_CONTAINERS_ENABLED) \
	METRICS_POD_METRICS_ENABLED=$(METRICS_POD_METRICS_ENABLED) \
	CLEANUP_REMOVED_NODES=$(CLEANUP_REMOVED_NODES) \
	CLEANUP_BACKENDS_ON_NODE_SELECTOR_MISMATCH=$(CLEANUP_BACKENDS_ON_NODE_SELECTOR_MISMATCH) \
	CLEANUP_CLIENTS_ON_NODE_SELECTOR_MISMATCH=$(CLEANUP_CLIENTS_ON_NODE_SELECTOR_MISMATCH) \
	CLEANUP_CONTAINERS_ON_TOLERATIONS_MISMATCH=$(CLEANUP_CONTAINERS_ON_TOLERATIONS_MISMATCH) \
	OPERATOR_METRICS_BIND_ADDRESS=":8080" \
	HEALTH_PROBE_BIND_ADDRESS=":8081" \
	SIGN_DRIVES_IMAGE=${SIGN_DRIVES_IMAGE} \
	go run ./cmd/manager/main.go

.PHONY: debugcontroller
debugcontroller: ## Run a controller from your host.
	WEKA_OPERATOR_MAINTENANCE_SA_NAME=weka-operator-maintenance \
	WEKA_OPERATOR_WEKA_HOME_ENDPOINT=${WH_ENDPOINT}
	WEKA_OPERATOR_WEKA_HOME_INSECURE="${WH_ENABLE_INSECURE}" \
	WEKA_OPERATOR_WEKA_HOME_CACERT_SECRET="${WH_CACERT_SECRET}" \
	WEKA_OCP_PULL_SECRET=ocp-buildkit-secret \
	WEKA_OCP_TOOLKIT_IMAGE_BASE_URL=quay.io/openshift-release-dev/ocp-v4.0-art-dev \
	WEKA_COS_SERVICE_ACCOUNT_SECRET=weka-builder \
	WEKA_COS_ALLOW_HUGEPAGE_CONFIG=true \
	WEKA_COS_GLOBAL_HUGEPAGE_SIZE=2M \
	WEKA_COS_GLOBAL_HUGEPAGE_COUNT=2000 \
	ENABLE_CLUSTER_API=$(ENABLE_CLUSTER_API) \
	SIGN_DRIVES_IMAGE=${SIGN_DRIVES_IMAGE} \
	OPERATOR_DEV_MODE=true \
	OTEL_EXPORTER_OTLP_ENDPOINT="$(OTEL_EXPORTER_OTLP_ENDPOINT)" \
	dlv debug \
	--headless \
	--listen=:2345 \
	--api-version=2 \
	--accept-multiclient \
	./cmd/manager/main.go

.PHONY: deploy-debug
deploy-debug: ## Run the in-cluster manager under Delve (restore: ./script/deploy-debug.sh restore).
	./script/deploy-debug.sh

#.PHONY: docker-build
#docker-build: ## Build docker image with the manager.
#	docker buildx build --push --platform linux/x86_64 -t ${IMG} .

.PHONY: docker-push
docker-push: ## Push docker image with the manager.
	docker push ${REPO}:${VERSION}

##@ Deployment

ifndef ignore-not-found
  ignore-not-found = false
endif

.PHONY: install
install: manifests ## Install CRDs into the K8s cluster specified in ~/.kube/config.
	if [ "$(SKIP_CRD_INSTALL)" = "false" ]; then kubectl apply --server-side -f charts/weka-operator/crds; fi

.PHONY: uninstall
uninstall: manifests ## Uninstall CRDs from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	kubectl delete --ignore-not-found=$(ignore-not-found) -f charts/weka-operator/crds

NAMESPACE="weka-operator-system"
VALUES="prefix=weka-operator,image.repository=$(REPO),image.tag=$(VERSION)"

.PHONY: deploy
deploy: generate install ## Deploy controller to the K8s cluster specified in ~/.kube/config.
	$(HELM) upgrade --install weka-operator charts/weka-operator \
		--namespace $(NAMESPACE) \
		--values $(VALUES_YAML) \
		--create-namespace \
		--set $(VALUES) \
		--set deployController=${DEPLOY_CONTROLLER} \
		--set otelExporterOtlpEndpoint="$(OTEL_EXPORTER_OTLP_ENDPOINT)" \
		--set wekahome.endpoint="${WH_ENDPOINT}" \
		--set wekahome.allowInsecureTLS=${WH_ENABLE_INSECURE} \
		--set wekahome.cacertSecret="${WH_CACERT_SECRET}" \
		--set ocpCompatibility.hugepageConfiguration.enabled=true \
		--set ocpCompatibility.driverToolkitSecretName=ocp-buildkit-secret \
		--set ocpCompatibility.driverToolkitImageBaseUrl=quay.io/weka.io/gke-toolkit \
		--set gkeCompatibility.hugepageConfiguration.enabled=true \
		--set gkeCompatibility.disableDriverSigning=true \
		--set deploymentIdentifier="dev-${USER}" \
		--set cleanupRemovedNodes=$(CLEANUP_REMOVED_NODES) \
		--set gkeCompatibility.gkeServiceAccountSecret=weka-builder \
        --set skipUnhealthyToleration=true \
        --set csi.installationEnabled=true

.PHONY: deployocp
deployocp: generate install ## Deploy controller to the K8s cluster specified in ~/.kube/config.
	$(HELM) upgrade --install weka-operator charts/weka-operator \
		--namespace $(NAMESPACE) \
		--values $(VALUES_YAML) \
		--create-namespace \
		--set $(VALUES) \
		--set deployController=${DEPLOY_CONTROLLER} \
		--set otelExporterOtlpEndpoint="$(OTEL_EXPORTER_OTLP_ENDPOINT)" \
		--set wekahome.endpoint="${WH_ENDPOINT}" \
		--set wekahome.allowInsecureTLS=${WH_ENABLE_INSECURE} \
		--set wekahome.cacertSecret="${WH_CACERT_SECRET}" \
		--set ocpCompatibility.hugepageConfiguration.enabled=true \
		--set ocpCompatibility.hugepageConfiguration.hugepagesCount=8000 \
		--set ocpCompatibility.driverToolkitSecretName=ocp-buildkit-secret \
		--set ocpCompatibility.driverToolkitImageBaseUrl=quay.io/weka.io/gke-toolkit \
		--set gkeCompatibility.hugepageConfiguration.enabled=true \
		--set gkeCompatibility.disableDriverSigning=true \
		--set deploymentIdentifier="dev-${USER}" \
		--set gkeCompatibility.gkeServiceAccountSecret=weka-builder \
		--set csi.installationEnabled=true
	kubectl apply --namespace $(NAMESPACE) -f doc/examples/node-agent/ocp-configuration-policy.yaml


.PHONY: undeploy
undeploy: ## Undeploy controller from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	$(HELM) uninstall weka-operator --namespace $(NAMESPACE)

##@ Helm Chart
HELM=helm
CHART=	charts/weka-operator
CHART_ARCHIVE=charts/weka-operator-$(VERSION).tgz

.PHONY: chart
chart: $(CHART_ARCHIVE) ## Build Helm chart.
	$(HELM) lint $(CHART)
	$(HELM) package $(CHART) --destination charts --version $(VERSION)

$(CHART_ARCHIVE): crd

##@ Build Dependencies

## Location to install dependencies to
LOCALBIN ?= $(shell pwd)/bin
$(LOCALBIN):
	mkdir -p $(LOCALBIN)

## Tool Binaries
CONTROLLER_GEN ?= go run sigs.k8s.io/controller-tools/cmd/controller-gen@$(CONTROLLER_TOOLS_VERSION)
HELM_DOCS ?= go run github.com/norwoodj/helm-docs/cmd/helm-docs@$(HELM_DOCS_VERSION)
ENVTEST ?= $(LOCALBIN)/setup-envtest

## Tool Versions
CONTROLLER_TOOLS_VERSION ?= v0.16.5
HELM_DOCS_VERSION ?= v1.14.2


.PHONY: envtest
envtest: $(ENVTEST) ## Download envtest-setup locally if necessary.
$(ENVTEST): $(LOCALBIN)
	test -s $(LOCALBIN)/setup-envtest || GOBIN=$(LOCALBIN) go install sigs.k8s.io/controller-runtime/tools/setup-envtest@latest

.PHONY: operator-sdk
OPERATOR_SDK ?= $(LOCALBIN)/operator-sdk
operator-sdk: ## Download operator-sdk locally if necessary.
ifeq (,$(wildcard $(OPERATOR_SDK)))
ifeq (, $(shell which operator-sdk 2>/dev/null))
	@{ \
	set -e ;\
	mkdir -p $(dir $(OPERATOR_SDK)) ;\
	OS=$(shell go env GOOS) && ARCH=$(shell go env GOARCH) && \
	curl -sSLo $(OPERATOR_SDK) https://github.com/operator-framework/operator-sdk/releases/download/$(OPERATOR_SDK_VERSION)/operator-sdk_$${OS}_$${ARCH} ;\
	chmod +x $(OPERATOR_SDK) ;\
	}
else
OPERATOR_SDK = $(shell which operator-sdk)
endif
endif

