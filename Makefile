
.PHONY: build lint clean test help all images images-all push manifest manifest-build


ARCH ?= $(shell uname -m | sed s/aarch64/arm64/ | sed s/x86_64/amd64/)
BIN_NAME = kube-burner-ocp
BIN_DIR = bin
BIN_PATH = $(BIN_DIR)/$(ARCH)/$(BIN_NAME)
CGO = 0
TEST_BINARY ?= $(CURDIR)/$(BIN_PATH)

GIT_COMMIT = $(shell git rev-parse HEAD)
VERSION ?= $(shell hack/tag_name.sh)

# Bats test filter tags computed from the changed workload code paths. Set to an
# empty value (e.g. FILTER_TAGS=) to force running the whole suite.
FILTER_TAGS ?= $(shell hack/get_changed_labels.py hack/bats_test_mappings.yml)
SOURCES := $(shell find . -type f -name "*.go")
SOURCES += $(shell find cmd/config/)
BUILD_DATE = $(shell date '+%Y-%m-%d-%H:%M:%S')
VERSION_PKG=github.com/cloud-bulldozer/go-commons/v2/version

all: lint build

help:
	@echo "Commands for $(BIN_PATH):"
	@echo
	@echo 'Usage:'
	@echo '    make lint                     Install and execute pre-commit'
	@echo '    make clean                    Clean the compiled binaries'
	@echo '    [ARCH=arch] make build        Compile the project for arch, default amd64'
	@echo '    [ARCH=arch] make install      Installs kube-burner binary in the system, default amd64'
	@echo '    [ARCH=arch] make images       Build the runner image for arch, default host arch'
	@echo '    make images-all               Build the runner image for every arch in MANIFEST_ARCHS'
	@echo '    [ARCH=arch] make push         Push the per-arch image'
	@echo '    make manifest                 Create and push the multi-arch manifest'
	@echo '    make help                     Show this message'

build: $(BIN_PATH)

$(BIN_PATH): go.sum $(SOURCES)
	@echo -e "\033[2mBuilding $(BIN_PATH)\033[0m"
	@echo "GOPATH=$(GOPATH)"
	GOARCH=$(ARCH) CGO_ENABLED=$(CGO) go build -v -ldflags "-X $(VERSION_PKG).GitCommit=$(GIT_COMMIT) -X $(VERSION_PKG).BuildDate=$(BUILD_DATE) -X $(VERSION_PKG).Version=$(VERSION)" -o $(BIN_PATH) ./cmd/

lint:
	@echo "Executing pre-commit for all files"
	pre-commit run --all-files
	@echo "pre-commit executed."

clean:
	test ! -e $(BIN_DIR) || rm -Rf $(BIN_PATH)

install:
	cp $(BIN_PATH) /usr/bin/$(BIN_NAME)

test: test-ocp

test-ocp:
	cd test && KUBE_BURNER_OCP=$(TEST_BINARY) bats $(if $(TEST_FILTER),--filter "$(value TEST_FILTER)",) -F pretty -T --print-output-on-failure test-ocp.bats $(FILTER_TAGS)

ENGINE         ?= podman
REGISTRY       ?= quay.io
ORG            ?= kube-burner
MANIFEST_ARCHS ?= amd64 arm64

# Which published release goes into the image; see Containerfile.
RELEASE_REPO    ?= kube-burner/kube-burner-ocp
RELEASE_VERSION ?= latest

# Override whole to publish elsewhere: make manifest IMAGE=quay.io/<you>/x:dev
IMAGE      ?= $(REGISTRY)/$(ORG)/$(BIN_NAME):$(VERSION)
IMAGE_ARCH  = $(IMAGE)-$(ARCH)

images:
	@echo -e "\n\033[2mBuilding container $(IMAGE_ARCH)\033[0m"
	$(ENGINE) build --platform linux/$(ARCH) -f Containerfile -t $(IMAGE_ARCH) \
	  --build-arg RELEASE_REPO=$(RELEASE_REPO) --build-arg RELEASE_VERSION=$(RELEASE_VERSION) .

images-all:
	for arch in $(MANIFEST_ARCHS); do $(MAKE) images ARCH=$${arch}; done

push:
	@echo -e "\033[2mPushing container $(IMAGE_ARCH)\033[0m"
	$(ENGINE) push $(IMAGE_ARCH)

manifest: manifest-build
	@echo -e "\033[2mPushing container manifest $(IMAGE)\033[0m"
	$(ENGINE) manifest push --all $(IMAGE) docker://$(IMAGE)

manifest-build:
	@echo -e "\033[2mCreating container manifest $(IMAGE)\033[0m"
	-$(ENGINE) manifest rm $(IMAGE) 2>/dev/null
	$(ENGINE) manifest create $(IMAGE)
	for arch in $(MANIFEST_ARCHS); do \
	  $(ENGINE) manifest add $(IMAGE) $(IMAGE)-$${arch}; done
