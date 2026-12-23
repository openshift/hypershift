DIR := ${CURDIR}

# Image URL to use all building/pushing image targets
IMG ?= hypershift:latest

# Produce CRDs that work back to Kubernetes 1.11 (no version conversion)
CRD_OPTIONS ?= "crd"

# Runtime CLI to use for building and pushing images
RUNTIME ?= $(shell sh hack/utils.sh get_container_engine)

ARTIFACT_DIR ?= /tmp/artifacts
TOOLS_DIR=./hack/tools
BIN_DIR=bin
TOOLS_BIN_DIR := $(TOOLS_DIR)/$(BIN_DIR)
CONTROLLER_GEN := $(abspath $(TOOLS_BIN_DIR)/controller-gen)
CODE_GEN := $(abspath $(TOOLS_BIN_DIR)/codegen)
STATICCHECK := $(abspath $(TOOLS_BIN_DIR)/staticcheck)
DEADCODE := $(abspath $(TOOLS_BIN_DIR)/deadcode)
DEADCODE_REPORT := $(abspath $(TOOLS_BIN_DIR)/deadcode-report)
DEADCODE_REPORT_SRC := $(wildcard $(TOOLS_DIR)/deadcode-report/*.go)
GENAPIDOCS := $(abspath $(TOOLS_BIN_DIR)/gen-crd-api-reference-docs)
MOCKGEN := $(abspath $(TOOLS_BIN_DIR)/mockgen)
YQ := $(abspath $(TOOLS_BIN_DIR)/yq)
VERIFY_API_DEPS := $(abspath $(TOOLS_BIN_DIR)/verify-api-deps)
VERIFY_API_DEPS_SRC := $(shell find $(TOOLS_DIR)/verify-api-deps -name '*.go' ! -name '*_test.go' 2>/dev/null)
CRD_SCHEMA_CHECK := $(abspath $(TOOLS_BIN_DIR)/crd-schema-check)

CODESPELL_VER := 2.4.1
CODESPELL_BIN := codespell
GITLINT_VER := 0.19.1
GITLINT_BIN := gitlint
PYYAML_VER := 6.0.3
PYTEST_VER := 8.3.5

PYTHON_VENV := $(TOOLS_BIN_DIR)/python-venv
PYTHON_VENV_STAMP := $(PYTHON_VENV)/.installed
CODESPELL := $(PYTHON_VENV)/bin/$(CODESPELL_BIN)
GITLINT := $(PYTHON_VENV)/bin/$(GITLINT_BIN)

PROMTOOL=$(abspath $(TOOLS_BIN_DIR)/promtool)

# Setup envtest for running tests that require a Kubernetes API server
# SETUP_ENVTEST_VER is the version of setup-envtest to use, matching the version in hack/tools/go.mod
KUBEBUILDER_ENVTEST_KUBERNETES_VERSION ?= 1.34.0
SETUP_ENVTEST_VER := release-0.22
SETUP_ENVTEST := $(abspath $(TOOLS_BIN_DIR)/setup-envtest)
ENVTEST_ASSETS_DIR ?= $(abspath $(TOOLS_BIN_DIR)/envtest)
ENVTEST_OCP_ASSETS_DIR ?= $(abspath $(TOOLS_BIN_DIR)/envtest-ocp)
ENVTEST_KUBE_ASSETS_DIR ?= $(abspath $(TOOLS_BIN_DIR)/envtest-kube)

GO_GCFLAGS ?= -gcflags=all='-N -l'
GO=GO111MODULE=on GOWORK=off GOFLAGS=-mod=vendor go
GOWS=GO111MODULE=on GOWORK=$(shell pwd)/hack/workspace/go.work GOFLAGS=-mod=vendor go
COMMIT_HASH ?= $(shell git rev-parse HEAD 2>/dev/null)
VERSION_PKG=github.com/openshift/hypershift/support/supportedversion
GO_LDFLAGS=-ldflags '-X $(VERSION_PKG).commitHash=$(COMMIT_HASH)'
GO_BUILD_RECIPE=CGO_ENABLED=1 $(GO) build $(GO_GCFLAGS) $(GO_LDFLAGS)
GO_CLI_RECIPE=CGO_ENABLED=0 $(GO) build $(GO_GCFLAGS) -ldflags '-X $(VERSION_PKG).commitHash=$(COMMIT_HASH) -extldflags "-static"'
GO_E2E_RECIPE=CGO_ENABLED=1 $(GO) test $(GO_GCFLAGS) -tags e2e -c
GO_E2EV2_RECIPE=CGO_ENABLED=1 $(GO) test $(GO_GCFLAGS) -tags e2ev2 -c
GO_BACKUPRESTORE_E2E_RECIPE=CGO_ENABLED=1 $(GO) test $(GO_GCFLAGS) -tags e2ev2,backuprestore -c
GO_REQSERVING_E2E_RECIPE=CGO_ENABLED=1 $(GO) test $(GO_GCFLAGS) -tags reqserving -c

OUT_DIR ?= bin

# run the HO locally
HYPERSHIFT_INSTALL_AWS := ./hack/dev/aws/hypershft-install-aws.sh
RUN_OPERATOR_LOCALLY_AWS := ./hack/dev/aws/run-operator-locally-aws-dev.sh

OPENSHIFT_CI ?= false
FAIL_FAST ?= true

# Do not fail fast in OpenShift CI, it's expensive to start the cluster, run all tests and report the results.
ifeq ($(OPENSHIFT_CI),true)
	FAIL_FAST = false
endif

# Get the currently used golang install path (in GOPATH/bin, unless GOBIN is set)
ifeq (,$(shell go env GOBIN))
GOBIN=$(shell go env GOPATH)/bin
else
GOBIN=$(shell go env GOBIN)
endif

# Change HOME to writeable location in CI for staticcheck
ifeq ("/","${HOME}")
HOME=/tmp
endif

all: build e2e tests

pre-commit: all verify test

build: hypershift-operator control-plane-operator control-plane-pki-operator karpenter-operator hypershift product-cli

CAPI_PROVIDERS := agent aws azure gcp ibmcloud kubevirt openstack

.PHONY: update
update: api-deps workspace-sync capi-sync gmp-sync deps api api-docs clients docs-aggregate
	$(MAKE) ownership-rules

GOLANGCI_LINT := $(abspath $(TOOLS_BIN_DIR)/golangci-lint)
$(GOLANGCI_LINT): $(TOOLS_DIR)/go.mod # Build golangci-lint from tools folder.
	cd $(TOOLS_DIR); $(GO) build -tags=tools -o $(GOLANGCI_LINT) github.com/golangci/golangci-lint/v2/cmd/golangci-lint

KUBEAPILINTER_PLUGIN := $(abspath $(TOOLS_BIN_DIR)/kube-api-linter.so)
$(KUBEAPILINTER_PLUGIN): $(TOOLS_DIR)/go.mod # Build kube-api-linter as Go plugin
	cd $(TOOLS_DIR); CGO_ENABLED=1 $(GO) build -buildmode=plugin -ldflags '-s -w' -o $(KUBEAPILINTER_PLUGIN) sigs.k8s.io/kube-api-linter/pkg/plugin

HYPERSHIFTLINTER_PLUGIN := $(abspath $(TOOLS_BIN_DIR)/hypershiftlinter.so)
HYPERSHIFTLINTER_SRC := $(shell find $(TOOLS_DIR)/hypershiftlinter -name '*.go' 2>/dev/null)
$(HYPERSHIFTLINTER_PLUGIN): $(TOOLS_DIR)/go.mod $(HYPERSHIFTLINTER_SRC) # Build hypershiftlinter as Go plugin
	cd $(TOOLS_DIR); CGO_ENABLED=1 $(GO) build -a -buildmode=plugin -ldflags '-s -w' -o $(HYPERSHIFTLINTER_PLUGIN) ./hypershiftlinter/cmd/plugin

# When not otherwise set, diff/lint against the upstream main branch.
# This is always set in OpenShift CI.
UPSTREAM_REMOTE ?= $(shell git remote -v 2>/dev/null | grep 'openshift/hypershift.*fetch' | head -1 | cut -f1)
PULL_BASE_SHA ?= $(if $(UPSTREAM_REMOTE),$(shell git rev-parse $(UPSTREAM_REMOTE)/main),$(shell git rev-parse main))

.PHONY: api-lint
api-lint: $(GOLANGCI_LINT) $(KUBEAPILINTER_PLUGIN) $(HYPERSHIFTLINTER_PLUGIN)
	cd api && $(GOLANGCI_LINT) run --config ./.golangci.yml --modules-download-mode=readonly -v --new-from-rev=${PULL_BASE_SHA}

.PHONY: api-lint-fix
api-lint-fix: $(GOLANGCI_LINT) $(KUBEAPILINTER_PLUGIN) $(HYPERSHIFTLINTER_PLUGIN)
	cd api && $(GOLANGCI_LINT) run --config ./.golangci.yml --fix -v --new-from-rev=${PULL_BASE_SHA}

.PHONY: precommit-api-lint-fix
precommit-api-lint-fix: $(GOLANGCI_LINT)
	cd api && $(GOLANGCI_LINT) fmt --config ./.golangci.yml --enable gci $(patsubst api/%,%,$(FILES))

.PHONY: lint
lint: generate verify-capi-sync verify-gmp-sync $(HYPERSHIFTLINTER_PLUGIN)
	$(MAKE) api-lint; api_rc=$$?; \
	$(GOLANGCI_LINT) run --config ./.golangci.yml --modules-download-mode=readonly -v; main_rc=$$?; \
	exit $$(( api_rc > main_rc ? api_rc : main_rc ))

.PHONY: main-lint-fix
main-lint-fix: generate $(GOLANGCI_LINT) $(HYPERSHIFTLINTER_PLUGIN)
	$(GOLANGCI_LINT) run --config ./.golangci.yml --fix -v $(if $(PULL_BASE_SHA),--new-from-rev=$(PULL_BASE_SHA) --whole-files)

.PHONY: precommit-main-lint-fix
precommit-main-lint-fix: $(GOLANGCI_LINT)
	$(GOLANGCI_LINT) fmt --config ./.golangci.yml --enable gci $(FILES)

.PHONY: lint-fix
lint-fix: generate $(HYPERSHIFTLINTER_PLUGIN)
	$(MAKE) api-lint-fix; api_rc=$$?; \
	$(GOLANGCI_LINT) run --config ./.golangci.yml --fix -v; main_rc=$$?; \
	exit $$(( api_rc > main_rc ? api_rc : main_rc ))

.PHONY: hypershift-lint-all
hypershift-lint-all: $(GOLANGCI_LINT) $(HYPERSHIFTLINTER_PLUGIN)
	$(GOLANGCI_LINT) run --config ./.golangci.yml --modules-download-mode=readonly -v --enable-only hypershiftlinter

.PHONY: test-linter
test-linter:
	cd $(TOOLS_DIR) && $(GO) test ./hypershiftlinter/... -count=1

.PHONY: verify-git-clean
verify-git-clean:
	git update-index --refresh
	git diff-index --cached --quiet --ignore-submodules HEAD --
	git diff-files --quiet --ignore-submodules
	git diff --exit-code HEAD --
	$(eval STATUS = $(shell git status -s))
	$(if $(strip $(STATUS)),$(error untracked files detected: ${STATUS}))

.PHONY: verify-codecov
verify-codecov: ## Validate codecov.yml against Codecov's API.
	@curl --silent --show-error \
		--connect-timeout 5 --max-time 30 \
		--retry 3 --retry-all-errors --retry-delay 1 \
		--data-binary @codecov.yml https://codecov.io/validate \
		| tee /dev/stderr | grep -q "^Valid!"

LINTER_BASELINE_PKGS := ./hypershiftlinter/analyzers/testfuncstructure ./hypershiftlinter/analyzers/e2eutilallowlist
LINTER_BASELINE_TESTS := ^(TestLegacyExceptions|TestAllowlist)$$

.PHONY: verify-linter-baselines
verify-linter-baselines: ## Verify hypershiftlinter baselines and allowlists only name existing tests and files.
	@# go test passes when -run matches nothing, so first check that both tests still exist.
	@cd $(TOOLS_DIR) && \
	listed=$$($(GO) test -list '$(LINTER_BASELINE_TESTS)' $(LINTER_BASELINE_PKGS)) || { echo "$$listed"; exit 1; }; \
	if [ "$$(echo "$$listed" | grep -c '^Test')" -ne 2 ]; then \
		echo "verify-linter-baselines: expected TestLegacyExceptions and TestAllowlist, found:"; \
		echo "$$listed"; \
		echo "Update LINTER_BASELINE_PKGS and LINTER_BASELINE_TESTS in the Makefile."; \
		exit 1; \
	fi; \
	$(GO) test $(LINTER_BASELINE_PKGS) -run '$(LINTER_BASELINE_TESTS)' -count=1 || { \
		echo "If the failure above names a baselined test or file that no longer exists, remove its entry from" \
			"hack/tools/hypershiftlinter/analyzers/testfuncstructure/legacy.go or" \
			"hack/tools/hypershiftlinter/analyzers/e2eutilallowlist/allowlist.go."; \
		exit 1; }

.PHONY: verify-crd-schema
verify-crd-schema: $(CRD_SCHEMA_CHECK) ## Verify CRD schemas for breaking changes against base branch.
	$(CRD_SCHEMA_CHECK) --comparison-base=$(PULL_BASE_SHA) \
		--config=hack/tools/crd-schema-check/crdify-config.yaml \
		--crd-dir=cmd/install/assets/crds/hypershift-operator \
		--crd-dir=karpenter-operator/controllers/karpenter/assets/zz_generated.crd-manifests

# Targets that conflict, such as deleting or mutating a directory another target
# reads, must move to verify-serial-targets instead of running in parallel here.
.PHONY: verify-parallel-targets
verify-parallel-targets: verify-linter-baselines verify-codespell verify-codecov verify-api-deps verify-crd-schema lint cpo-container-sync run-gitlint verify-docs-nav verify-tekton-pipeline-pairs verify-hypershift-ci-daily-health

# Run target checks sequentially after preparation.
.PHONY: verify-serial-targets
verify-serial-targets:
	# Sync regenerates provider sources that decoupling builds and lint reads.
	$(MAKE) verify-capi-sync
	$(MAKE) verify-capi-decoupling

.PHONY: verify-ci
verify-ci: verify-linter-baselines generate update staticcheck fmt vet verify-api-deps verify-crd-schema verify-docs-nav verify-tekton-pipeline-pairs verify-hypershift-ci-daily-health ## Run the same checks as the GHA verify workflow.
	$(MAKE) verify-serial-targets
	$(MAKE) lint
	$(MAKE) verify-git-clean

.PHONY: verify
verify: generate update staticcheck fmt vet
	$(MAKE) verify-serial-targets
	$(MAKE) -j verify-parallel-targets
	$(MAKE) verify-git-clean

.PHONY: verify-quick
verify-quick: generate update
	$(MAKE) verify-git-clean

$(CONTROLLER_GEN): $(TOOLS_DIR)/go.mod # Build controller-gen from tools folder.
	cd $(TOOLS_DIR); $(GO) build -tags=tools -o $(BIN_DIR)/controller-gen sigs.k8s.io/controller-tools/cmd/controller-gen

$(YQ): $(TOOLS_DIR)/go.mod # Build yq v4 from tools folder.
	cd $(TOOLS_DIR); $(GO) build -tags=tools -o $(BIN_DIR)/yq github.com/mikefarah/yq/v4

$(CODE_GEN): $(TOOLS_DIR)/go.mod # Build code-gen from tools folder.
	cd $(TOOLS_DIR); $(GO) build -tags=tools -o $(BIN_DIR)/codegen github.com/openshift/api/tools/codegen/cmd

$(STATICCHECK): $(TOOLS_DIR)/go.mod # Build staticcheck from tools folder.
	cd $(TOOLS_DIR); $(GO) build -tags=tools -o $(BIN_DIR)/staticcheck honnef.co/go/tools/cmd/staticcheck

$(DEADCODE): $(TOOLS_DIR)/go.mod $(TOOLS_DIR)/go.sum $(TOOLS_DIR)/tools.go $(TOOLS_DIR)/vendor/modules.txt
	cd $(TOOLS_DIR); GOOS=$(shell go env GOHOSTOS) GOARCH=$(shell go env GOHOSTARCH) CGO_ENABLED=0 $(GO) build -o $(DEADCODE) golang.org/x/tools/cmd/deadcode

$(DEADCODE_REPORT): $(TOOLS_DIR)/go.mod $(TOOLS_DIR)/go.sum $(TOOLS_DIR)/vendor/modules.txt $(DEADCODE_REPORT_SRC)
	cd $(TOOLS_DIR); GOOS=$(shell go env GOHOSTOS) GOARCH=$(shell go env GOHOSTARCH) CGO_ENABLED=0 $(GO) build -o $(DEADCODE_REPORT) ./deadcode-report

.PHONY: deadcode
deadcode: $(DEADCODE) $(DEADCODE_REPORT)
	# Always replace a cached cross-compiled mockgen before executing it.
	cd $(TOOLS_DIR); GOOS=$(shell go env GOHOSTOS) GOARCH=$(shell go env GOHOSTARCH) CGO_ENABLED=0 $(GO) build -tags=tools -o $(MOCKGEN) go.uber.org/mock/mockgen
	$(MAKE) generate GOOS=$(shell go env GOHOSTOS) GOARCH=$(shell go env GOHOSTARCH)
	$(DEADCODE_REPORT) -artifact-dir='$(subst ','\'',$(value ARTIFACT_DIR))'

.PHONY: deadcode-gate
deadcode-gate: ## Fail if the last deadcode scan reported any candidate.
	@report='$(subst ','\'',$(value ARTIFACT_DIR))/deadcode.txt'; \
	if [ -s "$$report" ]; then \
		echo "dead-code candidates found:"; \
		cat "$$report"; \
		exit 1; \
	fi

.PHONY: verify-deadcode
verify-deadcode: deadcode ## Run a whole-program dead-code scan and fail on any candidate.
	@$(MAKE) --no-print-directory deadcode-gate

$(GENAPIDOCS): $(TOOLS_DIR)/go.mod
	cd $(TOOLS_DIR); $(GO) build -tags=tools -o $(GENAPIDOCS) github.com/ahmetb/gen-crd-api-reference-docs

$(MOCKGEN): ${TOOLS_DIR}/go.mod
	cd $(TOOLS_DIR); $(GO) build -tags=tools -o $(BIN_DIR)/mockgen go.uber.org/mock/mockgen

$(VERIFY_API_DEPS): $(TOOLS_DIR)/go.mod $(VERIFY_API_DEPS_SRC) # Build verify-api-deps tool
	cd $(TOOLS_DIR); $(GO) build -o $(BIN_DIR)/verify-api-deps ./verify-api-deps

$(CRD_SCHEMA_CHECK): $(TOOLS_DIR)/go.mod # Build crd-schema-check tool
	cd $(TOOLS_DIR); $(GO) build -o $(BIN_DIR)/crd-schema-check ./crd-schema-check

.PHONY: generate
generate: $(MOCKGEN) $(CONTROLLER_GEN)
	$(GO) generate ./...

.PHONY: gmp-sync
gmp-sync: $(CONTROLLER_GEN)
	CONTROLLER_GEN=$(CONTROLLER_GEN) ./hack/update-gmp-api.sh --sync

.PHONY: verify-gmp-sync
verify-gmp-sync: generate $(CONTROLLER_GEN)
	CONTROLLER_GEN=$(CONTROLLER_GEN) ./hack/update-gmp-api.sh --verify

# Compile all tests
.PHONY: tests
tests: generate
	$(GO) test -o /dev/null -c ./...

# Build hypershift-operator binary
.PHONY: hypershift-operator
hypershift-operator:
	$(GO_BUILD_RECIPE) -o $(OUT_DIR)/hypershift-operator ./hypershift-operator

.PHONY: karpenter-operator
karpenter-operator:
	$(GO_BUILD_RECIPE) -o $(OUT_DIR)/karpenter-operator ./karpenter-operator

.PHONY: karpenter-api
# Sync upstream CRDs from vendor, apply OpenShift CEL/schema adjustments, then generate OpenshiftEC2NodeClass from api/karpenter.
karpenter-api: $(CONTROLLER_GEN) $(YQ)
	karpenter-operator/hack/crds-sync.sh
	karpenter-operator/hack/adjust-cel.sh
	$(CONTROLLER_GEN) $(CRD_OPTIONS) paths="./api/karpenter/..." output:crd:artifacts:config=karpenter-operator/controllers/karpenter/assets
	cp karpenter-operator/controllers/karpenter/assets/karpenter.hypershift.openshift.io_openshiftec2nodeclasses.yaml karpenter-operator/controllers/karpenter/assets/zz_generated.crd-manifests/openshiftec2nodeclasses.crd.yaml
	$(GO) run ./hack/kubelet-ratcheting-gen/main.go

.PHONY: control-plane-operator
control-plane-operator:
	$(GO_BUILD_RECIPE) -o $(OUT_DIR)/control-plane-operator ./control-plane-operator

.PHONY: control-plane-pki-operator
control-plane-pki-operator:
	$(GO_BUILD_RECIPE) -o $(OUT_DIR)/control-plane-pki-operator ./control-plane-pki-operator

.PHONY: hypershift
hypershift:
	$(GO_BUILD_RECIPE) -o $(OUT_DIR)/hypershift .

.PHONY: hypershift-no-cgo
hypershift-no-cgo:
	$(GO_CLI_RECIPE) -o $(OUT_DIR)/hypershift-no-cgo .

# hcp plugins: each contrib/hcp-plugins/hcp-<name> directory builds an
# hcp-<name> binary that hcp runs for "hcp <name>" (for example hcp-from-hub).
PRODUCT_CLI_PLUGINS := $(notdir $(wildcard contrib/hcp-plugins/hcp-*))

.PHONY: product-cli
product-cli:
	$(GO_CLI_RECIPE) -o $(OUT_DIR)/hcp ./product-cli
	@EXT=; if [ "$${GOOS:-$$(go env GOOS)}" = windows ]; then EXT=.exe; fi; \
	for PLUGIN in $(PRODUCT_CLI_PLUGINS); do \
		echo "# Building $${PLUGIN}$${EXT}"; \
		$(GO_CLI_RECIPE) -o $(OUT_DIR)/$${PLUGIN}$${EXT} ./contrib/hcp-plugins/$${PLUGIN} || exit 1; \
	done

.PHONY: product-cli-release
product-cli-release:
	@for OS in linux; do for ARCH in amd64 arm64 ppc64 ppc64le s390x; do \
		echo "# Building $${OS}/$${ARCH}/hcp"; \
		GOOS=$${OS} GOARCH=$${ARCH} $(GO_CLI_RECIPE) -o $(OUT_DIR)/$${OS}/$${ARCH}/hcp ./product-cli \
			|| exit 1; \
		for PLUGIN in $(PRODUCT_CLI_PLUGINS); do \
			echo "# Building $${OS}/$${ARCH}/$${PLUGIN}"; \
			GOOS=$${OS} GOARCH=$${ARCH} $(GO_CLI_RECIPE) -o $(OUT_DIR)/$${OS}/$${ARCH}/$${PLUGIN} ./contrib/hcp-plugins/$${PLUGIN} \
				|| exit 1; \
		done; \
		done; \
	done
	@for OS in darwin windows; do for ARCH in amd64 arm64; do \
		echo "# Building $${OS}/$${ARCH}/hcp"; \
		GOOS=$${OS} GOARCH=$${ARCH} $(GO_CLI_RECIPE) -o $(OUT_DIR)/$${OS}/$${ARCH}/hcp ./product-cli \
			|| exit 1; \
		EXT=; if [ "$${OS}" = windows ]; then EXT=.exe; fi; \
		for PLUGIN in $(PRODUCT_CLI_PLUGINS); do \
			echo "# Building $${OS}/$${ARCH}/$${PLUGIN}$${EXT}"; \
			GOOS=$${OS} GOARCH=$${ARCH} $(GO_CLI_RECIPE) -o $(OUT_DIR)/$${OS}/$${ARCH}/$${PLUGIN}$${EXT} ./contrib/hcp-plugins/$${PLUGIN} \
				|| exit 1; \
		done; \
		done; \
	done

# Types copied from the openshift/api vendored by the api module. hack/ocp-api-gen/types.yaml lists them and
# hack/ocp-api-gen/main.go documents the tool. hypershift-api also regenerates them.
.PHONY: ocp-api-types
ocp-api-types: ## Regenerate the types copied from openshift/api, with their HyperShift patches applied.
	$(GO) run ./hack/ocp-api-gen

.PHONY: ocp-api-types-patches
ocp-api-types-patches: ## Record hand edits to the types copied from openshift/api as their HyperShift patches.
	$(GO) run ./hack/ocp-api-gen --update-patches

.PHONY: ocp-api-types-upstream
ocp-api-types-upstream: ## Write the types copied from openshift/api without their HyperShift patches.
	$(GO) run ./hack/ocp-api-gen --write-upstream

# Run this when updating any of the types in the api package to regenerate the
# deepcopy code and CRD manifest files.
.PHONY: api
api: hypershift-api cluster-api cluster-api-provider-aws cluster-api-provider-gcp cluster-api-provider-ibmcloud cluster-api-provider-kubevirt cluster-api-provider-agent cluster-api-provider-azure cluster-api-provider-openstack karpenter-api api-docs

.PHONY: hypershift-api
hypershift-api: workspace-sync $(CONTROLLER_GEN) $(CODE_GEN)
	# Clean up autogenerated files.
	rm -rf ./api/hypershift/v1beta1/zz_generated.featuregated-crd-manifests
	rm -rf ./api/hypershift/v1beta1/zz_generated.featuregated-crd-manifests.yaml
	# Clean generated assets but preserve tests/ (envtest suites).
	find cmd/install/assets/crds/hypershift-operator/ -maxdepth 1 -not -name 'hypershift-operator' -not -name 'tests' -not -name 'doc.go' | xargs rm -rf

	# Refresh the types copied from the vendored openshift/api, before generating from them.
	$(GO) run ./hack/ocp-api-gen

	$(CONTROLLER_GEN) object:headerFile="hack/boilerplate.go.txt" paths="./api/..."

	# These consolidate with the 3 steps used to generate CRDs by openshift/api.
	(cd ./api && $(CODE_GEN) empty-partial-schemas)
	(cd ./api && $(CODE_GEN) schemapatch)
	(cd ./api && $(CODE_GEN) crd-manifest-merge --manifest-merge:payload-manifest-path ./hypershift/v1beta1/featuregates)

	# Move final CRDs to the install folder.
	mv ./api/hypershift/v1beta1/zz_generated.crd-manifests cmd/install/assets/crds/hypershift-operator/

	# Copy featuregate manifests alongside CRDs for envtest.
	mkdir -p cmd/install/assets/crds/hypershift-operator/payload-manifests/featuregates
	cp ./api/hypershift/v1beta1/featuregates/*.yaml cmd/install/assets/crds/hypershift-operator/payload-manifests/featuregates/

	# Remove SelfManagedHA CRDs
	rm -rf cmd/install/assets/crds/hypershift-operator/zz_generated.crd-manifests/hostedclusters-SelfManagedHA-*.yaml
	rm -rf cmd/install/assets/crds/hypershift-operator/zz_generated.crd-manifests/hostedcontrolplanes-SelfManagedHA-*.yaml
	
	# HyperShift doesn't have a notion of CustomNoUpgrade, so remove any CustomNoUpgrade CRDs.
	rm -rf cmd/install/assets/crds/hypershift-operator/zz_generated.crd-manifests/*-CustomNoUpgrade.crd.yaml

	# Generate additional CRDs.
	$(CONTROLLER_GEN) $(CRD_OPTIONS) paths="./api/scheduling/..." output:crd:artifacts:config=cmd/install/assets/crds/hypershift-operator
	$(CONTROLLER_GEN) $(CRD_OPTIONS) paths="./api/certificates/..." output:crd:artifacts:config=cmd/install/assets/crds/hypershift-operator
	$(CONTROLLER_GEN) $(CRD_OPTIONS) paths="./api/auditlogpersistence/..." output:crd:artifacts:config=cmd/install/assets/crds/hypershift-operator

# CRD targets stage output in a temp dir and only swap it into place on
# success, so a failed generation cannot leave shipped manifests deleted.
CAPI_CRD_GEN = $(DIR)/hack/capi-crd-gen.sh

.PHONY: cluster-api
cluster-api: $(CONTROLLER_GEN)
	$(CAPI_CRD_GEN) --no-workspace $(DIR)/cmd/install/assets/crds/cluster-api $(CONTROLLER_GEN) $(CRD_OPTIONS) \
		paths="./vendor/sigs.k8s.io/cluster-api/api/core/..." \
		paths="./vendor/sigs.k8s.io/cluster-api/api/ipam/v1beta1" \
		paths="./vendor/sigs.k8s.io/cluster-api/api/ipam/v1beta2" \
		paths="./vendor/sigs.k8s.io/cluster-api/api/addons/..."

# CAPI provider CRD targets run controller-gen inside a temporary Go workspace
# because each pkg/capi/<provider> is a separate Go module with a minimal go.mod.

.PHONY: cluster-api-provider-aws
cluster-api-provider-aws: $(CONTROLLER_GEN)
	$(CAPI_CRD_GEN) $(DIR)/cmd/install/assets/crds/cluster-api-provider-aws $(CONTROLLER_GEN) $(CRD_OPTIONS) paths="sigs.k8s.io/cluster-api-provider-aws/v2/..."
# remove ROSA CRDs
	rm -rf cmd/install/assets/crds/cluster-api-provider-aws/infrastructure.cluster.x-k8s.io_rosa*.yaml
# remove EKS CRDs
	rm -rf cmd/install/assets/crds/cluster-api-provider-aws/infrastructure.cluster.x-k8s.io_awsmanaged*.yaml
	rm -rf cmd/install/assets/crds/cluster-api-provider-aws/infrastructure.cluster.x-k8s.io_awsfargateprofiles.yaml

.PHONY: cluster-api-provider-gcp
cluster-api-provider-gcp: $(CONTROLLER_GEN)
	$(CAPI_CRD_GEN) $(DIR)/cmd/install/assets/crds/cluster-api-provider-gcp $(CONTROLLER_GEN) $(CRD_OPTIONS) paths="sigs.k8s.io/cluster-api-provider-gcp/..."

.PHONY: cluster-api-provider-ibmcloud
cluster-api-provider-ibmcloud: $(CONTROLLER_GEN)
	$(CAPI_CRD_GEN) $(DIR)/cmd/install/assets/crds/cluster-api-provider-ibmcloud $(CONTROLLER_GEN) $(CRD_OPTIONS) paths="sigs.k8s.io/cluster-api-provider-ibmcloud/..."

.PHONY: cluster-api-provider-kubevirt
cluster-api-provider-kubevirt: $(CONTROLLER_GEN)
	$(CAPI_CRD_GEN) $(DIR)/cmd/install/assets/crds/cluster-api-provider-kubevirt $(CONTROLLER_GEN) $(CRD_OPTIONS) paths="sigs.k8s.io/cluster-api-provider-kubevirt/..."

.PHONY: cluster-api-provider-agent
cluster-api-provider-agent: $(CONTROLLER_GEN)
	$(CAPI_CRD_GEN) $(DIR)/cmd/install/assets/crds/cluster-api-provider-agent $(CONTROLLER_GEN) $(CRD_OPTIONS) paths="github.com/openshift/cluster-api-provider-agent/api/..."

.PHONY: cluster-api-provider-azure
cluster-api-provider-azure: $(CONTROLLER_GEN)
	$(CAPI_CRD_GEN) $(DIR)/cmd/install/assets/crds/cluster-api-provider-azure $(CONTROLLER_GEN) $(CRD_OPTIONS) paths="sigs.k8s.io/cluster-api-provider-azure/..."
# remove CAPZ managed CRDS
	rm -rf cmd/install/assets/crds/cluster-api-provider-azure/infrastructure.cluster.x-k8s.io_azuremanaged*.yaml

.PHONY: cluster-api-provider-openstack
cluster-api-provider-openstack: $(CONTROLLER_GEN)
	$(CAPI_CRD_GEN) $(DIR)/cmd/install/assets/crds/cluster-api-provider-openstack $(CONTROLLER_GEN) $(CRD_OPTIONS) \
		paths="sigs.k8s.io/cluster-api-provider-openstack/..." \
		paths="github.com/k-orc/openstack-resource-controller/..."

.PHONY: api-docs
api-docs: workspace-sync $(GENAPIDOCS)
	hack/gen-api-docs.sh $(GENAPIDOCS) $(DIR)

.PHONY: clients
clients: workspace-sync delegating_client
	GOWORK=off GO=GO111MODULE=on GOFLAGS=-mod=readonly hack/update-codegen.sh

.PHONY: release
release:
	go run ./hack/tools/release/notes.go --from=${FROM} --to=${TO} --token=${TOKEN}

.PHONY: docs-aggregate
docs-aggregate:
	$(GO) run ./hack/tools/docs-aggregator/main.go

.PHONY: delegating_client
delegating_client:
	go run ./cmd/infra/aws/delegatingclientgenerator/main.go > ./cmd/infra/aws/delegating_client.txt
	mv ./cmd/infra/aws/delegating_client.txt ./cmd/infra/aws/delegating_client.go
	$(GO) fmt ./cmd/infra/aws/delegating_client.go

# Build setup-envtest from tools folder
$(SETUP_ENVTEST): $(TOOLS_DIR)/go.mod
	cd $(TOOLS_DIR); $(GO) build -tags=tools -o $(SETUP_ENVTEST) sigs.k8s.io/controller-runtime/tools/setup-envtest

.PHONY: setup-envtest
setup-envtest: $(SETUP_ENVTEST) ## Setup envtest binaries (etcd, kube-apiserver)
	$(eval KUBEBUILDER_ASSETS := $(shell $(SETUP_ENVTEST) use --use-env --bin-dir $(ENVTEST_ASSETS_DIR) -p path $(KUBEBUILDER_ENVTEST_KUBERNETES_VERSION)))
	@if [ -z "$(KUBEBUILDER_ASSETS)" ]; then echo "Failed to find kubebuilder assets, see errors above"; exit 1; fi
	@echo "KUBEBUILDER_ASSETS=$(KUBEBUILDER_ASSETS)"

# Run tests
.PHONY: test

# Determine the number of CPU cores
NUM_CORES := $(shell getconf _NPROCESSORS_ONLN || echo 1)
GO_TEST_FLAGS ?= -race

test: generate test-e2ev2-unit test-api
	@echo "Running tests with $(NUM_CORES) parallel jobs..."
	$(GO) test $(GO_TEST_FLAGS) -parallel=$(NUM_CORES) -count=1 -timeout=30m ./... -coverprofile cover.out

# Unit tests of the api module. api/ is a separate Go module, so the plain
# `go test ./...` in `test` does not reach it.
.PHONY: test-api
test-api:
	cd api && $(GO) test $(GO_TEST_FLAGS) -count=1 -timeout=10m ./...

# Unit tests for the v2 e2e framework itself. These packages are entirely
# behind the e2ev2 build tag, so the plain `go test ./...` in `test` skips
# them. Excludes ./test/e2e/v2/backuprestore and all but a handful of
# ./test/e2e/v2/tests, which are the Ginkgo suites that require a live cluster.
.PHONY: test-e2ev2-unit
test-e2ev2-unit:
	$(GO) test $(GO_TEST_FLAGS) -tags=e2ev2 -count=1 -timeout=10m ./test/e2e/v2/internal ./test/e2e/v2/cmd/... ./test/e2e/v2/lifecycle ./test/e2e/v2/tests/azureperformance ./test/e2e/v2/util ./test/e2e/v2/util/deterministiclb
	$(GO) test $(GO_TEST_FLAGS) -tags=e2ev2 -count=1 -timeout=10m -run '^(TestComponentSupportsTLSConfig|TestVerifyIntermediateTLSConnectivityAfterDowngrade|TestImageMirroring.*|TestRequiredGCPFile|TestMatchesRouterForwardingRule|TestEventTTLMatches|TestRegistryOverrides.*|TestEfaDesiredProviderVersion|TestEfaProviderSkipReason|TestBuildEFANodePool|TestDeleteEFAWorkloadObject|TestDeleteEFANodePool)$$' ./test/e2e/v2/tests

# Run tests only for Go packages with changes relative to PULL_BASE_SHA.
# Skips entirely if no .go files changed. No generate dependency (verify-quick handles it).
#
# pkg/capi/ and hack/capi-vendor/ are separate Go modules; go test from the root
# module fails on them with "does not contain package". Correctness of synced
# types is verified by go build ./... on the root module.
.PHONY: test-changed
test-changed:
	@CHANGED_DIRS=$$(git diff --name-only $(PULL_BASE_SHA)...HEAD -- '*.go' | \
		while IFS= read -r file; do dirname "$$file"; done | \
		sort -u | sed 's|^|./|' | grep -v '^\./vendor/' | grep -vE '^\./(api|pkg/capi|hack/capi-vendor)(/|$$)' | grep -vE '^\./hack/tools(/|$$)' | grep -vE '^\./test/e2e(/|$$)'); \
	if [ -z "$$CHANGED_DIRS" ]; then \
		echo "No Go files changed relative to $(PULL_BASE_SHA), skipping tests."; \
	else \
		CHANGED_PKGS=""; \
		for pkg in $$CHANGED_DIRS; do \
			if [ ! -d "$$pkg" ]; then continue; fi; \
			list_out=$$($(GO) list "$$pkg" 2>&1) && { CHANGED_PKGS="$$CHANGED_PKGS $$pkg"; continue; }; \
			case "$$list_out" in \
				*"build constraints exclude"*|*"no Go files"*) ;; \
				*) echo "ERROR: go list $$pkg failed: $$list_out" >&2; exit 1 ;; \
			esac; \
		done; \
		if [ -z "$$CHANGED_PKGS" ]; then \
			echo "Changed packages are removed or excluded by build constraints, skipping tests."; \
		else \
			echo "Running tests for changed packages: $$CHANGED_PKGS"; \
			$(GO) test -parallel=$(NUM_CORES) -count=1 -timeout=30m $$CHANGED_PKGS; \
		fi; \
	fi

# Run a subset of unit tests (used by CI sharding).
# Usage: make test-shard TEST_PACKAGES="./cmd/... ./support/..." COVER_PROFILE="cover-shard.out"
TEST_PACKAGES ?= ./...
COVER_PROFILE ?= cover.out
.PHONY: test-shard
test-shard: generate
	@echo "Running shard tests for packages: $(TEST_PACKAGES)"
	$(GO) test $(GO_TEST_FLAGS) -parallel=$(NUM_CORES) -count=1 -timeout=30m $(TEST_PACKAGES) -coverprofile $(COVER_PROFILE)

# OCP envtest index for downstream kubebuilder assets
ENVTEST_OCP_INDEX := https://raw.githubusercontent.com/openshift/api/master/envtest-releases.yaml
# OCP version to Kubernetes version mapping (OCP 4.x -> K8s 1.(x+13); OCP 5.0 == 4.23)
# OCP 4.17=1.30, 4.18=1.31, 4.19=1.32, 4.20=1.33, 4.21=1.34, 4.22=1.35, 4.23/5.0=1.36
# Also cover OpenShift-built Kubernetes 1.37 from the downstream envtest index.
ENVTEST_OCP_K8S_VERSIONS ?= 1.30.3 1.31.2 1.32.1 1.33.2 1.34.1 1.35.1 1.36.2 1.37.1

# Vanilla Kubernetes versions for envtest (upstream kubebuilder assets)
ENVTEST_KUBE_VERSIONS ?= 1.31.0 1.32.0 1.33.0 1.34.0 1.35.0 1.36.0 1.37.0

# Parallel envtest execution: 0 = sequential (default), N = N parallel jobs, MAX = all versions in parallel.
ENVTEST_JOBS ?= 0

# Internal pattern target for parallel sub-make. Do not call directly.
# Expects ENVTEST_BIN_DIR and optionally ENVTEST_INDEX_FLAG via sub-make variables.
_run-single-envtest-%:
	@log=$$(mktemp); \
	echo "=== Running envtest for K8s $* ===" > "$$log"; \
	KUBEBUILDER_ASSETS="$$($(SETUP_ENVTEST) use --use-env --bin-dir $(ENVTEST_BIN_DIR) -p path $(ENVTEST_INDEX_FLAG) $*)" \
	$(GO) test -tags envtest -race -count=1 -timeout=30m ./test/envtest/... >> "$$log" 2>&1; \
	rc=$$?; \
	cat "$$log"; \
	rm -f "$$log"; \
	exit $$rc

.PHONY: test-envtest-ocp
test-envtest-ocp: generate $(SETUP_ENVTEST) ## Run envtest tests for all supported OCP versions (ENVTEST_JOBS=0|N|MAX)
ifeq ($(ENVTEST_JOBS),0)
	@for k8s_ver in $(ENVTEST_OCP_K8S_VERSIONS); do \
		echo "=== Running envtest for OCP (K8s $$k8s_ver) ==="; \
		KUBEBUILDER_ASSETS="$$($(SETUP_ENVTEST) use --use-env --bin-dir $(ENVTEST_OCP_ASSETS_DIR) -p path --index $(ENVTEST_OCP_INDEX) $$k8s_ver)" \
		$(GO) test -tags envtest -race -count=1 -timeout=30m ./test/envtest/... || exit 1; \
	done
	@echo "=== All OCP envtest versions passed ==="
else
	@echo "=== Pre-fetching OCP envtest assets ==="
	@for k8s_ver in $(ENVTEST_OCP_K8S_VERSIONS); do \
		echo "  Fetching K8s $$k8s_ver..."; \
		$(SETUP_ENVTEST) use --use-env --bin-dir $(ENVTEST_OCP_ASSETS_DIR) -p path --index $(ENVTEST_OCP_INDEX) $$k8s_ver > /dev/null || { echo "Failed to fetch envtest assets for $$k8s_ver"; exit 1; }; \
	done
  ifeq ($(ENVTEST_JOBS),MAX)
	@echo "=== Running OCP envtest in parallel (jobs=$(words $(ENVTEST_OCP_K8S_VERSIONS))) ==="
	@$(MAKE) -j$(words $(ENVTEST_OCP_K8S_VERSIONS)) --no-print-directory \
		ENVTEST_BIN_DIR="$(ENVTEST_OCP_ASSETS_DIR)" \
		ENVTEST_INDEX_FLAG="--index $(ENVTEST_OCP_INDEX)" \
		$(addprefix _run-single-envtest-,$(ENVTEST_OCP_K8S_VERSIONS))
  else
	@echo "=== Running OCP envtest in parallel (jobs=$(ENVTEST_JOBS)) ==="
	@$(MAKE) -j$(ENVTEST_JOBS) --no-print-directory \
		ENVTEST_BIN_DIR="$(ENVTEST_OCP_ASSETS_DIR)" \
		ENVTEST_INDEX_FLAG="--index $(ENVTEST_OCP_INDEX)" \
		$(addprefix _run-single-envtest-,$(ENVTEST_OCP_K8S_VERSIONS))
  endif
	@echo "=== All OCP envtest versions passed ==="
endif

.PHONY: test-envtest-kube
test-envtest-kube: generate $(SETUP_ENVTEST) ## Run envtest tests for all supported Kubernetes versions (ENVTEST_JOBS=0|N|MAX)
ifeq ($(ENVTEST_JOBS),0)
	@for k8s_ver in $(ENVTEST_KUBE_VERSIONS); do \
		echo "=== Running envtest for Kubernetes $$k8s_ver ==="; \
		KUBEBUILDER_ASSETS="$$($(SETUP_ENVTEST) use --use-env --bin-dir $(ENVTEST_KUBE_ASSETS_DIR) -p path $$k8s_ver)" \
		$(GO) test -tags envtest -race -count=1 -timeout=30m ./test/envtest/... || exit 1; \
	done
	@echo "=== All Kubernetes envtest versions passed ==="
else
	@echo "=== Pre-fetching Kubernetes envtest assets ==="
	@for k8s_ver in $(ENVTEST_KUBE_VERSIONS); do \
		echo "  Fetching K8s $$k8s_ver..."; \
		$(SETUP_ENVTEST) use --use-env --bin-dir $(ENVTEST_KUBE_ASSETS_DIR) -p path $$k8s_ver > /dev/null || { echo "Failed to fetch envtest assets for $$k8s_ver"; exit 1; }; \
	done
  ifeq ($(ENVTEST_JOBS),MAX)
	@echo "=== Running Kubernetes envtest in parallel (jobs=$(words $(ENVTEST_KUBE_VERSIONS))) ==="
	@$(MAKE) -j$(words $(ENVTEST_KUBE_VERSIONS)) --no-print-directory \
		ENVTEST_BIN_DIR="$(ENVTEST_KUBE_ASSETS_DIR)" \
		ENVTEST_INDEX_FLAG="" \
		$(addprefix _run-single-envtest-,$(ENVTEST_KUBE_VERSIONS))
  else
	@echo "=== Running Kubernetes envtest in parallel (jobs=$(ENVTEST_JOBS)) ==="
	@$(MAKE) -j$(ENVTEST_JOBS) --no-print-directory \
		ENVTEST_BIN_DIR="$(ENVTEST_KUBE_ASSETS_DIR)" \
		ENVTEST_INDEX_FLAG="" \
		$(addprefix _run-single-envtest-,$(ENVTEST_KUBE_VERSIONS))
  endif
	@echo "=== All Kubernetes envtest versions passed ==="
endif

.PHONY: test-envtest-api-all
test-envtest-api-all: test-envtest-ocp test-envtest-kube ## Run all envtest API tests (ENVTEST_JOBS=0|N|MAX)

.PHONY: e2e
e2e: reqserving-e2e e2ev2 e2ev2-create-guests e2ev2-run-tests e2ev2-destroy-guests e2ev2-dump-guests backuprestore-e2e
	$(GO_E2E_RECIPE) -o bin/test-e2e ./test/e2e
	$(GO_BUILD_RECIPE) -o bin/test-setup ./test/setup
	cd $(TOOLS_DIR); GO111MODULE=on GOFLAGS=-mod=vendor GOWORK=off go build -tags=tools -o ../../bin/gotestsum gotest.tools/gotestsum

# Build request serving e2e tests
.PHONY: reqserving-e2e
reqserving-e2e:
	CGO_ENABLED=1 $(GO) test $(GO_GCFLAGS) -tags reqserving -c -o bin/test-reqserving ./test/reqserving-e2e

# Build e2e v2 tests
.PHONY: e2ev2
e2ev2:
	$(GO_E2EV2_RECIPE) -o bin/test-e2e-v2 ./test/e2e/v2/tests

.PHONY: e2ev2-create-guests
e2ev2-create-guests:
	$(GO_BUILD_RECIPE) -tags e2ev2 -o bin/create-guests ./test/e2e/v2/cmd/create-guests

.PHONY: e2ev2-run-tests
e2ev2-run-tests:
	$(GO_BUILD_RECIPE) -tags e2ev2 -o bin/run-tests ./test/e2e/v2/cmd/run-tests

.PHONY: e2ev2-destroy-guests
e2ev2-destroy-guests:
	$(GO_BUILD_RECIPE) -tags e2ev2 -o bin/destroy-guests ./test/e2e/v2/cmd/destroy-guests

.PHONY: e2ev2-dump-guests
e2ev2-dump-guests:
	$(GO_BUILD_RECIPE) -tags e2ev2 -o bin/dump-guests ./test/e2e/v2/cmd/dump-guests

.PHONY: backuprestore-e2e
backuprestore-e2e:
	$(GO_BACKUPRESTORE_E2E_RECIPE) -o bin/test-backuprestore ./test/e2e/v2/tests

.PHONY: test-backup-restore
test-backup-restore: backuprestore-e2e
	mkdir -p $(ARTIFACT_DIR)
	ARTIFACT_DIR=$(ARTIFACT_DIR) bin/test-backuprestore \
	  --ginkgo.v \
	  --ginkgo.no-color=$(OPENSHIFT_CI) \
	  --e2e.junit-report="$(ARTIFACT_DIR)/junit.xml" \
	  --ginkgo.label-filter="backup-restore" \
	  --ginkgo.fail-fast=$(FAIL_FAST) \
	  --ginkgo.timeout=2h

.PHONY: test-cross-cluster-restore
test-cross-cluster-restore: backuprestore-e2e
	mkdir -p $(ARTIFACT_DIR)
	ARTIFACT_DIR=$(ARTIFACT_DIR) bin/test-backuprestore \
	  --ginkgo.v \
	  --ginkgo.no-color=$(OPENSHIFT_CI) \
	  --e2e.junit-report="$(ARTIFACT_DIR)/junit.xml" \
	  --ginkgo.label-filter="cross-cluster-restore" \
	  --ginkgo.fail-fast=$(FAIL_FAST) \
	  --ginkgo.timeout=2h

# Run go fmt against code
.PHONY: fmt
fmt:
	$(GO) fmt ./...

# Run go vet against code
.PHONY: vet
vet:
	$(GO) vet -tags integration,e2e,reqserving,e2ev2,backuprestore,envtest ./...

# jparrill: The RHTAP tool is breaking the RHTAP builds from Feb 27th, so we're stop using it for now
# more info here https://redhat-internal.slack.com/archives/C031USXS2FJ/p1710177462151639
#.PHONY: build-promtool
#build-promtool:
#	cd $(TOOLS_DIR); $(GO) build -o $(PROMTOOL) github.com/prometheus/prometheus/cmd/promtool
#
#.PHONY: promtool
#promtool: build-promtool
#	cd $(TOOLS_DIR); $(PROMTOOL) check rules ../../cmd/install/assets/slos/*.yaml ../../cmd/install/assets/recordingrules/*.yaml ../../control-plane-operator/controllers/hostedcontrolplane/kas/assets/*.yaml

# Updates Go modules
.PHONY: deps
deps: workspace-sync
	$(GO) mod tidy
	$(GO) mod vendor
	$(GO) mod verify
	$(GO) list -m -mod=readonly -json all > /dev/null
	(cd hack/tools && $(GO) mod tidy && $(GO) mod vendor && $(GO) mod verify && $(GO) list -m -mod=readonly -json all > /dev/null)

.PHONY: api-deps
api-deps:
	cd api && \
	  $(GO) mod tidy && \
	  $(GO) mod vendor && \
	  $(GO) mod verify && \
	  $(GO) list -m -mod=readonly -json all > /dev/null

CAPI_SYNC_STAMPS := $(foreach p,$(CAPI_PROVIDERS),$(DIR)/pkg/capi/$(p)/.synced)

# Per-provider sync: re-run when any sync input changes.
$(DIR)/pkg/capi/%/.synced: \
	$(DIR)/hack/capi-vendor/%/go.mod \
	$(DIR)/hack/capi-vendor/%/vendor_imports.go \
	$(DIR)/hack/capi-sync-provider.sh \
	$(DIR)/hack/copy-capi-types/main.go \
	$(CONTROLLER_GEN)
	@echo "Resolving CAPI provider deps: $*"
	cd $(DIR)/hack/capi-vendor/$* && $(GO) mod tidy && $(GO) mod download
	@echo "Syncing CAPI provider: $*"
	CONTROLLER_GEN=$(CONTROLLER_GEN) $(DIR)/hack/capi-sync-provider.sh $*
	@touch $@

.PHONY: capi-deps
capi-deps:
	@for p in $(CAPI_PROVIDERS); do \
	  echo "Resolving CAPI provider deps: $$p"; \
	  (cd $(DIR)/hack/capi-vendor/$$p && $(GO) mod tidy && $(GO) mod download) || exit 1; \
	done

.PHONY: capi-sync
capi-sync: $(CAPI_SYNC_STAMPS)

# Per-provider convenience target: make capi-sync-aws, make capi-sync-azure, etc.
.PHONY: $(foreach p,$(CAPI_PROVIDERS),capi-sync-$(p))
$(foreach p,$(CAPI_PROVIDERS),capi-sync-$(p)): capi-sync-%:
	@rm -f $(DIR)/pkg/capi/$*/.synced
	@$(MAKE) $(DIR)/pkg/capi/$*/.synced

.PHONY: capi-sync-force
capi-sync-force:
	@rm -f $(CAPI_SYNC_STAMPS)
	@$(MAKE) capi-sync

.PHONY: verify-capi-sync
verify-capi-sync: generate
	@rm -f $(CAPI_SYNC_STAMPS)
	@$(MAKE) capi-sync
	@if [ -n "$$(git diff --name-only -- pkg/capi/)" ] || [ -n "$$(git ls-files --others --exclude-standard -- pkg/capi/)" ]; then \
	  echo "ERROR: pkg/capi/ is out of sync with hack/capi-vendor/. Run 'make capi-sync-force' and commit the result." >&2; \
	  git diff --stat -- pkg/capi/; \
	  git ls-files --others --exclude-standard -- pkg/capi/; \
	  exit 1; \
	fi

# Guards the invariants of the localized provider modules: that they stay free
# of upstream CAPI, that all of their subpackages build (the root module only
# compiles the ones it imports), and that packages consuming the localized
# types still compile. Faster than staticcheck and points at the cause.
.PHONY: verify-capi-decoupling
verify-capi-decoupling: verify-capi-sync
	@CAPI_PROVIDERS="$(CAPI_PROVIDERS)" $(DIR)/hack/verify-capi-decoupling.sh

# go work sync loads packages with errors allowed and silenced, then rewrites the
# workspace modules' go.mod files from what it loaded, so a module it fails to
# download is dropped from go.mod without an error. Download the workspace build
# list first so that a failed download stops here with Go's error, making up to
# three attempts to ride out transient module proxy failures. go work use (no
# arguments) first raises the go line in go.work to the modules' go lines, as go
# work sync does afterwards, because go mod download rejects an older go.work.
.PHONY: workspace-sync
workspace-sync: api-deps
	cd hack/workspace || exit 1; \
	  $(GOWS) work use || exit 1; \
	  attempt=1; \
	  until $(GOWS) mod download; do \
	    if [ "$$attempt" -ge 3 ]; then \
	      echo "workspace-sync: go mod download failed after $$attempt attempts" >&2; \
	      exit 1; \
	    fi; \
	    echo "workspace-sync: go mod download failed (attempt $$attempt of 3), retrying in $$((attempt * 5))s" >&2; \
	    sleep $$((attempt * 5)); \
	    attempt=$$((attempt + 1)); \
	  done
	cd hack/workspace && \
	  $(GOWS) work sync
	cd api && $(GO) mod download all && $(GO) mod vendor

# Run staticcheck
# How to ignore failures https://staticcheck.io/docs/configuration#line-based-linter-directives
.PHONY: staticcheck
staticcheck: $(STATICCHECK)
	$(STATICCHECK) \
		./control-plane-operator/... \
		./control-plane-pki-operator/... \
		./hypershift-operator/controllers/... \
		./ignition-server/... \
		./cmd/... \
		./support/certs/... \
		./support/releaseinfo/... \
		./support/upsert/... \
		./konnectivity-socks5-proxy/... \
		./contrib/... \
		./availability-prober/... \
		./test/integration/... \

# Build the docker image with official golang image
.PHONY: docker-build
docker-build:
	${RUNTIME} build --build-arg COMMIT_HASH=$(COMMIT_HASH) . -t ${IMG}

# Push the docker image
.PHONY: docker-push
docker-push:
	${RUNTIME} push ${IMG}

.PHONY: regenerate-pki
regenerate-pki:
	REGENERATE_PKI=1 $(GO) test ./control-plane-pki-operator/...
	REGENERATE_PKI=1 $(GO) test ./test/e2e/... -run TestRegeneratePKI

.PHONY: hypershift-install-aws-dev
hypershift-install-aws-dev:
	@$(HYPERSHIFT_INSTALL_AWS)

.PHONY: run-operator-locally-aws-dev
run-operator-locally-aws-dev:
	@$(RUN_OPERATOR_LOCALLY_AWS)

.PHONY: verify-docs-nav
verify-docs-nav: $(PYTHON_VENV_STAMP) ## Verify docs nav entries are sorted alphabetically.
	@if [ -x $(PYTHON_VENV)/bin/python3 ]; then \
		$(PYTHON_VENV)/bin/python3 hack/verify-docs-nav-order.py; \
	else \
		PYTHONPATH=$(PYTHON_VENV) python3 hack/verify-docs-nav-order.py; \
	fi

.PHONY: verify-tekton-pipeline-pairs
verify-tekton-pipeline-pairs: $(PYTHON_VENV_STAMP) ## Verify paired Tekton PipelineRun files (PR-branch vs main-branch pipeline) stay in sync.
	@if [ -x $(PYTHON_VENV)/bin/python3 ]; then \
		$(PYTHON_VENV)/bin/python3 -m pytest -q hack/verify-tekton-pipeline-pairs_test.py && \
		$(PYTHON_VENV)/bin/python3 hack/verify-tekton-pipeline-pairs.py; \
	else \
		PYTHONPATH=$(PYTHON_VENV) python3 -m pytest -q hack/verify-tekton-pipeline-pairs_test.py && \
		PYTHONPATH=$(PYTHON_VENV) python3 hack/verify-tekton-pipeline-pairs.py; \
	fi

COMMIT_LAYOUT := skills/restructure-commits/commit_layout.py

.PHONY: verify-commit-layout
verify-commit-layout: ## Verify component commit layout of BASE..HEAD_REF (restructure-commits gate). Set BASE; optional HEAD_REF, EXPECT_TREE.
	@test -n "$(BASE)" || { echo "BASE must be set to the merge base with the PR target branch" >&2; exit 2; }
	@python3 $(COMMIT_LAYOUT) verify --base "$(BASE)" --head "$(or $(HEAD_REF),HEAD)" $(if $(EXPECT_TREE),--expect-tree "$(EXPECT_TREE)")

.PHONY: ownership-rules
ownership-rules: ## Regenerate the restructure-commits ownership.json and SKILL.md table from repository facts.
	python3 skills/restructure-commits/generate_ownership.py

.PHONY: test-commit-layout
test-commit-layout: $(PYTHON_VENV_STAMP) ## Test the restructure-commits layout tool and ownership generator.
	@if [ -x $(PYTHON_VENV)/bin/python3 ]; then \
		$(PYTHON_VENV)/bin/python3 -m pytest -q -p no:cacheprovider skills/restructure-commits; \
	else \
		PYTHONPATH=$(PYTHON_VENV) python3 -m pytest -q -p no:cacheprovider skills/restructure-commits; \
	fi

.PHONY: verify-codespell
verify-codespell: codespell ## Verify codespell.
	@$(CODESPELL) --count --ignore-words=./.codespellignore --skip="./hack/tools/bin/codespell_dist,./docs/site/*,./support/gmpmonitoring/testdata/*,./vendor/*,./api/vendor/*,./hack/tools/vendor/*,./api/hypershift/v1alpha1/*,./support/thirdparty/*,./docs/content/reference/*,./hack/tools/bin/*,./cmd/install/assets/*,./go.sum,./api/go.sum,./hack/workspace/go.work.sum,./api/hypershift/v1beta1/zz_generated.featuregated-crd-manifests,./hack/tools/go.mod,./hack/tools/go.sum,./karpenter-operator/controllers/karpenter/assets/*.yaml,./dev/*,./pkg/capi/*,./hack/capi-vendor/*"

.PHONY: verify-api-deps
verify-api-deps: $(VERIFY_API_DEPS) ## Verify API dependency allowlist and shared requirements/replacements.
	cd $(TOOLS_DIR) && $(GO) test ./verify-api-deps -count=1
	@$(VERIFY_API_DEPS)

.PHONY: run-gitlint
run-gitlint: $(GITLINT)
ifdef PULL_BASE_SHA
	@echo "Linting commits from $(PULL_BASE_SHA) to $(PULL_PULL_SHA) (CI: PR targeting $(PULL_BASE_SHA))"
	@$(GITLINT) --commits $(PULL_BASE_SHA)..$(PULL_PULL_SHA)
else
	$(eval MERGE_BASE := $(shell \
		git merge-base HEAD origin/HEAD 2>/dev/null || \
		git merge-base HEAD origin/main 2>/dev/null || \
		git merge-base HEAD origin/master 2>/dev/null || \
		echo "HEAD~1" \
	))
	@echo "Linting commits from $(MERGE_BASE) to HEAD (local development)"
	@$(GITLINT) --commits $(MERGE_BASE)..HEAD
endif

.PHONY: run-gitlint-commit-msg
run-gitlint-commit-msg: $(GITLINT)
	@test -n "$(COMMIT_MSG_FILE)" || { echo "COMMIT_MSG_FILE must be set" >&2; exit 1; }
	@echo "Linting pending commit message from $(COMMIT_MSG_FILE)"
	@$(GITLINT) --msg-filename "$(COMMIT_MSG_FILE)"

.PHONY: cpo-container-sync
cpo-container-sync:
	@echo "Syncing CPO container images"
	./hack/tools/git-hooks/cpo-containerfiles-in-sync.sh ./Containerfile.control-plane ./Dockerfile.control-plane

## Run Karpenter upstream e2e tests. Requires:
# - KARPENTER_CORE_DIR to be set to the path of the karpenter-core repository
# - current context to be set to a hosted cluster with AutoNode enabled.
# - an annotation to be applied to the HCP to stop reconcillation (hypershift.openshift.io/karpenter-core-e2e-override=true)
.PHONY: karpenter-upstream-e2e
karpenter-upstream-e2e: $(YQ)
	./karpenter-operator/e2e/upstream-e2e.sh

## --------------------------------------
## Tooling Binaries
## --------------------------------------

##@ Python tooling (codespell, gitlint, pyyaml)
$(PYTHON_VENV_STAMP):
	rm -rf $(PYTHON_VENV) && \
	if command -v uv >/dev/null 2>&1; then \
		uv venv $(PYTHON_VENV) && \
		uv pip install --python=$(PYTHON_VENV)/bin/python \
			codespell==$(CODESPELL_VER) \
			gitlint==$(GITLINT_VER) \
			pyyaml==$(PYYAML_VER) \
			pytest==$(PYTEST_VER); \
	else \
		mkdir -p $(PYTHON_VENV) && \
		python3 -m pip install --target=$(PYTHON_VENV) \
			codespell==$(CODESPELL_VER) \
			gitlint==$(GITLINT_VER) \
			pyyaml==$(PYYAML_VER) \
			pytest==$(PYTEST_VER) --upgrade && \
		for cmd in $(CODESPELL_BIN) $(GITLINT_BIN); do \
			mv $(PYTHON_VENV)/bin/$$cmd $(PYTHON_VENV)/$$cmd.py && \
			printf '#!/bin/sh\nexport PYTHONPATH="%s$${PYTHONPATH:+:$$PYTHONPATH}"\nexec python3 "%s/%s.py" "$$@"\n' \
				$(abspath $(PYTHON_VENV)) $(abspath $(PYTHON_VENV)) "$$cmd" \
				> $(PYTHON_VENV)/bin/$$cmd && \
			chmod +x $(PYTHON_VENV)/bin/$$cmd; \
		done; \
	fi && \
	touch $@

codespell: $(CODESPELL) ## Build a local copy of codespell.
$(CODESPELL): $(PYTHON_VENV_STAMP)

gitlint: $(GITLINT) ## Install local copy of gitlint.
$(GITLINT): $(PYTHON_VENV_STAMP)

.PHONY: verify-hypershift-ci-daily-health
verify-hypershift-ci-daily-health: $(PYTHON_VENV_STAMP) ## Verify the offline HyperShift CI daily health companion.
	@if [ -x $(PYTHON_VENV)/bin/python3 ]; then \
		$(PYTHON_VENV)/bin/python3 -m pytest -q .chai-bot/hypershift-ci-daily-health/scripts/test_hypershift_ci_daily_health.py; \
	else \
		PYTHONPATH=$(PYTHON_VENV) python3 -m pytest -q .chai-bot/hypershift-ci-daily-health/scripts/test_hypershift_ci_daily_health.py; \
	fi
