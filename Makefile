GOARCH ?= $(shell go env GOARCH)
IMAGE ?= franshub/fastcluster:dev
CONSOLE_IMAGE ?= franshub/fastcluster-console:dev
ENVTEST_VERSION ?= 1.37.0
ENVTEST_DIR ?= $(CURDIR)/bin/envtest

.PHONY: generate build image console-image vet test race envtest-assets load vulncheck lint-chart e2e-upgrade

generate:
	go tool controller-gen object:headerFile=hack/boilerplate.go.txt paths=./api/... crd output:crd:dir=charts/fastcluster/templates

build:
	CGO_ENABLED=0 GOOS=linux GOARCH=$(GOARCH) go build -trimpath -ldflags="-s -w" -o bin/operator-linux-$(GOARCH) ./cmd/operator
	CGO_ENABLED=0 GOOS=linux GOARCH=$(GOARCH) go build -trimpath -ldflags="-s -w" -o bin/syncer-linux-$(GOARCH) ./cmd/syncer

image: build
	docker build --build-arg TARGETARCH=$(GOARCH) -t $(IMAGE) .

console-image:
	docker build -t $(CONSOLE_IMAGE) console

vet:
	test -z "$$(gofmt -l api cmd internal test)"
	go vet ./...

envtest-assets:
	go run sigs.k8s.io/controller-runtime/tools/setup-envtest@release-0.25 use $(ENVTEST_VERSION) --bin-dir $(ENVTEST_DIR) -p path

test:
	KUBEBUILDER_ASSETS="$$(go run sigs.k8s.io/controller-runtime/tools/setup-envtest@release-0.25 use $(ENVTEST_VERSION) --bin-dir $(ENVTEST_DIR) -p path)" go test -count=1 -timeout 10m ./...

race:
	KUBEBUILDER_ASSETS="$$($(MAKE) -s envtest-assets)" CGO_ENABLED=1 go test -race -count=1 -timeout 20m ./...

load:
	FASTCLUSTER_LOAD=1 KUBEBUILDER_ASSETS="$$($(MAKE) -s envtest-assets)" go test -count=1 -timeout 10m -v -run '^TestOperatorMemory$$' ./internal/controller/

lint-chart:
	helm lint --strict charts/fastcluster

vulncheck:
	go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 ./...

e2e-upgrade: image console-image
	test/e2e/upgrade.sh
	kind delete cluster --name $${CLUSTER:-fastcluster-dev}
