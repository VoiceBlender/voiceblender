.PHONY: build run openapi asyncapi specs lint-specs clean vet test test-integration test-interop test-benchmark test-all download-greetings gen-human-greetings gen-noisy-greetings docker docker-push moq-web-client build-cuda docker-cuda docker-push-cuda build-all package

BINARY   = voiceblender
ENV_FILE = voiceblender.env
IMAGE    = voiceblender
TAG      = $(shell git describe --tags --always)
REDOCLY_IMAGE ?= redocly/cli:2.2.0
VOXLOCK_DIR ?= ../voxlock-go
VOXLOCK_CTX = --build-context voxlock=$(VOXLOCK_DIR)
PLATFORMS ?= linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64
DIST_DIR  ?= dist
VERSION   ?= $(TAG)
# The CUDA loader is Linux-only; other platforms get the CPU voxlock filter.
DIST_TAGS_LINUX ?= cuda
DIST_TAGS       ?= voxlock

# TAGS=voxlock compiles in the voxlock filter.
build:
	go build -tags "$(TAGS)" -o $(BINARY) ./cmd/voiceblender

# The voxlock filter on an NVIDIA GPU (cuda implies voxlock); the binary is no
# longer static.
build-cuda:
	go build -tags cuda -o $(BINARY) ./cmd/voiceblender

# Mirrors the binaries job in .github/workflows/build.yml, plus voxlock.
build-all:
	@set -e; for p in $(PLATFORMS); do \
		os=$${p%/*}; arch=$${p#*/}; ext=; tags='$(DIST_TAGS)'; \
		if [ "$$os" = windows ]; then ext=.exe; fi; \
		if [ "$$os" = linux ]; then tags='$(DIST_TAGS_LINUX)'; fi; \
		out=$(DIST_DIR)/$${os}_$${arch}/$(BINARY)$$ext; \
		echo "build $$out (tags: $$tags)"; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath -tags "$$tags" \
			-ldflags "-s -w -X main.version=$(VERSION)" -o $$out ./cmd/voiceblender; \
	done

package: build-all
	@set -e; for p in $(PLATFORMS); do \
		os=$${p%/*}; arch=$${p#*/}; dir=$(DIST_DIR)/$${os}_$${arch}; \
		base=$(BINARY)_$(VERSION)_$${os}_$${arch}; \
		cp LICENSE README.md $$dir/; \
		cp $(VOXLOCK_DIR)/LICENSE $$dir/LICENSE.voxlock-go; \
		cp $(VOXLOCK_DIR)/NOTICE $$dir/NOTICE.voxlock-go; \
		docs="LICENSE README.md LICENSE.voxlock-go NOTICE.voxlock-go"; \
		if [ "$$os" = windows ]; then \
			archive=$$base.zip; \
			(cd $$dir && zip -q ../$$archive $(BINARY).exe $$docs); \
		else \
			archive=$$base.tar.gz; \
			tar -C $$dir -czf $(DIST_DIR)/$$archive $(BINARY) $$docs; \
		fi; \
		(cd $(DIST_DIR) && sha256sum $$archive > $$archive.sha256); \
		echo "package $(DIST_DIR)/$$archive"; \
	done

run: build
	env $$(cat $(ENV_FILE) | grep -v '^\s*\#' | xargs) ./$(BINARY)

# Regenerates both openapi.yaml and asyncapi.yaml via the go:generate
# directives in internal/api/server.go. Run after any change to the API
# routes, request/response types, VSI command registry, or event types.
openapi asyncapi specs:
	go generate ./internal/api/

# Lints openapi.yaml with Redocly CLI against the rules in redocly.yaml.
lint-specs:
	docker run --rm -v "$(CURDIR)":/spec:ro -w /spec $(REDOCLY_IMAGE) lint openapi.yaml

vet:
	go vet ./...

test: vet
	go test ./internal/... -count=1 -timeout=60s

test-integration:
	go test -tags integration -v -timeout 10m -skip TestConcurrentRoomsScale ./tests/integration/

# Interop suite: VoiceBlender against third-party SIP endpoints run in docker
# (FreeSWITCH by default; VB_INTEROP_PEERS selects others). Needs docker with
# host networking. See TESTING.md.
test-interop:
	go test ./tests/integration/peers/... -count=1
	go test -tags 'integration interop' -v -count=1 -timeout 30m -run '^TestInterop' ./tests/integration/

test-benchmark:
	go test -tags integration -v -timeout 300s -run TestConcurrentRoomsScale ./tests/integration/

test-all: test test-integration test-benchmark

GREETINGS_DIR = tests/data/greetings

download-greetings:
	@mkdir -p $(GREETINGS_DIR)/frankj-dob $(GREETINGS_DIR)/gavvllaw $(GREETINGS_DIR)/chetaniitbhilai
	$(eval TMP := $(shell mktemp -d))
	git clone --depth 1 https://github.com/frankj-dob/voicemail-greetings.git $(TMP)/frankj-dob
	find $(TMP)/frankj-dob -type f \( -name '*.mp3' -o -name '*.wav' \) -exec cp {} $(GREETINGS_DIR)/frankj-dob/ \;
	git clone --depth 1 https://github.com/GavvlLaw/voicemail-greetings.git $(TMP)/gavvllaw
	find $(TMP)/gavvllaw -type f \( -name '*.mp3' -o -name '*.wav' \) -exec cp {} $(GREETINGS_DIR)/gavvllaw/ \;
	git clone --depth 1 https://github.com/chetaniitbhilai/Streaming-Voicemail-Greeting-to-Message-Detection.git $(TMP)/chetaniitbhilai
	find $(TMP)/chetaniitbhilai/data -type f \( -name '*.mp3' -o -name '*.wav' \) -exec cp {} $(GREETINGS_DIR)/chetaniitbhilai/ \;
	rm -rf $(TMP)
	@echo "Downloaded greetings to $(GREETINGS_DIR):"
	@echo "  frankj-dob:     $$(ls $(GREETINGS_DIR)/frankj-dob | wc -l) files"
	@echo "  gavvllaw:       $$(ls $(GREETINGS_DIR)/gavvllaw | wc -l) files"
	@echo "  chetaniitbhilai: $$(ls $(GREETINGS_DIR)/chetaniitbhilai | wc -l) files"

# gen-noisy-greetings mixes the clean human greetings with real background
# noise, drawing each segment from the middle of a recording so there is
# definitely noise present. NOISE_DIR holds the source recordings (.wav or
# .mp3); anything not already 16 kHz mono is converted on load.
NOISE_DIR ?= tests/data/noise
gen-noisy-greetings:
	@test -d $(NOISE_DIR) || (echo "Error: $(NOISE_DIR) not found; set NOISE_DIR" && exit 1)
	go run ./cmd/gen-noisy-greetings -human $(GREETINGS_DIR)/human -noise $(NOISE_DIR) -out $(GREETINGS_DIR)

gen-human-greetings:
	@test -n "$$ELEVENLABS_API_KEY" || (echo "Error: ELEVENLABS_API_KEY is required" && exit 1)
	go run ./cmd/gen-greetings -out $(GREETINGS_DIR)/human

# Rebuilds examples/moq-web/vendor/moqt.js, the browser MoQ client used by
# the demo, from the TypeScript sources of the pinned moqt release, and
# copies moqt's LICENSE alongside it.
MOQT_VERSION    ?= v0.2.0
ESBUILD_VERSION ?= 0.28.2
moq-web-client:
	@tmp=$$(mktemp -d) && trap 'rm -rf "$$tmp"' EXIT && \
	git clone -q --depth 1 --branch $(MOQT_VERSION) https://github.com/MoQ-it/moqt.git "$$tmp/moqt" && \
	cp "$$tmp/moqt/LICENSE" "$(CURDIR)/examples/moq-web/vendor/LICENSE" && \
	cd "$$tmp/moqt/ts" && npx --yes esbuild@$(ESBUILD_VERSION) src/index.ts --bundle --format=esm --target=es2022 \
		--banner:js="// Generated from github.com/MoQ-it/moqt $(MOQT_VERSION) (ts/src) by 'make moq-web-client'. MIT License, see LICENSE. Do not edit." \
		--outfile="$(CURDIR)/examples/moq-web/vendor/moqt.js"

docker:
	docker build --build-arg TAGS="$(TAGS)" $(if $(findstring voxlock,$(TAGS)),$(VOXLOCK_CTX)) -t vpbx/$(IMAGE):$(TAG) -t vpbx/$(IMAGE):latest .

docker-cuda:
	docker build -f Dockerfile.cuda $(VOXLOCK_CTX) -t vpbx/$(IMAGE):$(TAG)-cuda -t vpbx/$(IMAGE):latest-cuda .

docker-push: docker
	docker push vpbx/$(IMAGE):$(TAG)
	docker push vpbx/$(IMAGE):latest

docker-push-cuda: docker-cuda
	docker push vpbx/$(IMAGE):$(TAG)-cuda
	docker push vpbx/$(IMAGE):latest-cuda

docker-master:
	docker build -t vpbx/$(IMAGE):master -t vpbx/$(IMAGE):master .

docker-push-master: docker
	docker push vpbx/$(IMAGE):master


clean:
	rm -f $(BINARY) openapi-gen
	rm -rf $(DIST_DIR)
