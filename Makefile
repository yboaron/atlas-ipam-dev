BINARY := bin/ipam-server
IMAGE  ?= atlas-ipam:dev

# Pinned ovn-kubernetes commit that owns the OpenAPI contract. Must match the
# commit recorded in CONTRACT.md and asserted by TestContractDocRecordsPin.
CONTRACT_COMMIT := eff49d1be800fad372dade3d290255a4fe35a665
CONTRACT_URL    := https://raw.githubusercontent.com/ovn-kubernetes/ovn-kubernetes/$(CONTRACT_COMMIT)/docs/okeps/okep-6831-external-ipam-plugin/openapi.yaml

PG_CONTAINER ?= atlas-pg-test
PG_IMAGE     ?= postgres:17-alpine
PG_PORT      ?= 55432
PG_DSN       ?= postgres://atlas:test@127.0.0.1:$(PG_PORT)/atlas?sslmode=disable

.PHONY: build test test-postgres vet fmt lint contract-check contract-check-upstream image kind-deploy run clean pg-up pg-down

build:
	CGO_ENABLED=0 go build -o $(BINARY) ./cmd/ipam-server

# Note: the PostgreSQL store and the leader election are SKIPPED here,
# because they need a server and ATLAS_TEST_POSTGRES_DSN is unset. Use
# `make test-postgres` to run them -- which is the whole HA story, so it is
# worth running before trusting a green `make test`.
test:
	go test -race ./...

# Everything, including the PostgreSQL and leader-election suites, against a
# throwaway server. Needs Docker.
test-postgres: pg-up
	ATLAS_TEST_POSTGRES_DSN='$(PG_DSN)' go test -race -count=1 ./...
	@$(MAKE) --no-print-directory pg-down

pg-up:
	@if ! docker ps --format '{{.Names}}' | grep -qx '$(PG_CONTAINER)'; then \
		docker rm -f '$(PG_CONTAINER)' >/dev/null 2>&1 || true; \
		echo "Starting $(PG_CONTAINER) on :$(PG_PORT)..."; \
		docker run -d --name '$(PG_CONTAINER)' \
			-e POSTGRES_USER=atlas -e POSTGRES_PASSWORD=test -e POSTGRES_DB=atlas \
			-p '127.0.0.1:$(PG_PORT):5432' '$(PG_IMAGE)' >/dev/null; \
		for i in $$(seq 1 60); do \
			docker exec '$(PG_CONTAINER)' pg_isready -U atlas -d atlas >/dev/null 2>&1 && break; \
			sleep 1; \
		done; \
	fi
	@docker exec '$(PG_CONTAINER)' pg_isready -U atlas -d atlas >/dev/null \
		|| (echo "$(PG_CONTAINER) did not become ready" >&2; exit 1)

pg-down:
	@docker rm -f '$(PG_CONTAINER)' >/dev/null 2>&1 || true

vet:
	go vet ./...

fmt:
	gofmt -l -w cmd internal

lint: vet
	@test -z "$$(gofmt -l cmd internal)" || (echo "gofmt needed"; gofmt -l cmd internal; exit 1)

# Verify the vendored contract is untouched. Offline and hermetic: checks
# api/openapi.yaml against the SHA-256 pinned in contract_test.go, and checks
# that CONTRACT.md still records the pinned commit. Safe for CI.
contract-check:
	go test -count=1 -run 'TestOpenAPIIsThePinnedUpstreamFile|TestContractDocRecordsPin' .

# Verify the pin itself by re-fetching the upstream file. Needs network access,
# so it is not part of `make test`; run it when bumping CONTRACT_COMMIT.
contract-check-upstream:
	@tmp=$$(mktemp -d) || exit 1; \
	trap 'rm -rf "$$tmp"' EXIT; \
	curl -fsSL -o "$$tmp/openapi.yaml" '$(CONTRACT_URL)' || exit 1; \
	if diff -u "$$tmp/openapi.yaml" api/openapi.yaml; then \
		echo "api/openapi.yaml matches upstream @ $(CONTRACT_COMMIT)"; \
	else \
		echo "api/openapi.yaml DIFFERS from upstream @ $(CONTRACT_COMMIT)" >&2; \
		exit 1; \
	fi

run: build
	$(BINARY) -listen :9500 -db /tmp/ipam.db

image:
	docker build -t $(IMAGE) .

kind-deploy: image
	kind load docker-image $(IMAGE)
	kubectl apply -k deploy/kind

clean:
	rm -rf bin
