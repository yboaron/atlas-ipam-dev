BINARY := bin/ipam-server
IMAGE  ?= atlas-ipam:dev

# Pinned ovn-kubernetes commit that owns the OpenAPI contract. Must match the
# commit recorded in CONTRACT.md and asserted by TestContractDocRecordsPin.
CONTRACT_COMMIT := eff49d1be800fad372dade3d290255a4fe35a665
CONTRACT_URL    := https://raw.githubusercontent.com/ovn-kubernetes/ovn-kubernetes/$(CONTRACT_COMMIT)/docs/okeps/okep-6831-external-ipam-plugin/openapi.yaml

.PHONY: build test vet fmt lint contract-check contract-check-upstream image kind-deploy run clean

build:
	CGO_ENABLED=0 go build -o $(BINARY) ./cmd/ipam-server

test:
	go test -race ./...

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
