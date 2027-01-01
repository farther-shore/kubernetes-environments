# Environments operator. Run `make help` for the targets.
IMG ?= kubernetes-environments:dev
FAKEGIT_IMG ?= environments-fakegit:dev
KIND_CLUSTER ?= envop-core
LOCALBIN := $(CURDIR)/bin
CONTROLLER_GEN_VERSION ?= v0.23.0
ENVTEST_VERSION ?= release-0.25
ENVTEST_K8S_VERSION ?= 1.37.x
CONTROLLER_GEN := go run sigs.k8s.io/controller-tools/cmd/controller-gen@$(CONTROLLER_GEN_VERSION)
SETUP_ENVTEST := go run sigs.k8s.io/controller-runtime/tools/setup-envtest@$(ENVTEST_VERSION)

.PHONY: help
help: ## Show this help.
	@awk 'BEGIN {FS = ":.*##"} /^[a-zA-Z_-]+:.*##/ {printf "  %-14s %s\n", $$1, $$2}' $(MAKEFILE_LIST)

.PHONY: generate
generate: ## Regenerate deepcopy code.
	$(CONTROLLER_GEN) object paths=./api/...

.PHONY: manifests
manifests: ## Regenerate the CRDs into chart/crds.
	$(CONTROLLER_GEN) crd paths=./api/... output:crd:artifacts:config=chart/crds

.PHONY: envtest
envtest: ## Download the control-plane binaries the integration tests need into ./bin.
	@mkdir -p $(LOCALBIN)
	@$(SETUP_ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path > $(LOCALBIN)/.envtest-path

# The controller tests take about 11 minutes, and Go stops a package after 10
# unless told otherwise.
.PHONY: test
test: envtest ## Unit and integration tests.
	KUBEBUILDER_ASSETS="$$(cat $(LOCALBIN)/.envtest-path)" go test ./... -race -timeout 30m

.PHONY: lint
lint: ## go vet and gofmt.
	go vet ./...
	go vet -tags e2e ./test/e2e/...
	@test -z "$$(gofmt -l .)" || (echo "gofmt needed:"; gofmt -l .; exit 1)

.PHONY: build
build: ## Build the manager binary into ./bin.
	go build -o $(LOCALBIN)/manager ./cmd/manager

.PHONY: docker-build
docker-build: ## Build the operator image.
	docker build -t $(IMG) .

.PHONY: docker-build-fakegit
docker-build-fakegit: ## Build the fake Git host image used by the end-to-end test.
	docker build -t $(FAKEGIT_IMG) --build-arg TARGET=./test/fakegit/cmd .

.PHONY: docker-build-fakes
docker-build-fakes: ## Build the other fakes the end-to-end test uses (databases, platform, connector).
	docker build -t environments-fakes:dev --build-arg TARGET=./test/fakes/cmd .
	docker build -t environments-fakeconnector:dev --build-arg TARGET=./test/fakeconnector/cmd .

.PHONY: kind-load
kind-load: ## Load the operator image into the kind cluster.
	kind load docker-image $(IMG) --name $(KIND_CLUSTER)

.PHONY: e2e
e2e: ## Full end-to-end test on a throwaway kind cluster.
	./hack/e2e.sh
