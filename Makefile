BINARY := bin/ipam-server
IMAGE  ?= atlas-ipam:dev

.PHONY: build test vet fmt lint image kind-deploy run clean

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

# Verify the vendored contract is untouched.
contract-check:
	diff -q api/openapi.yaml /tmp/okep-6831-contract/openapi.yaml

run: build
	$(BINARY) -listen :9500 -db /tmp/ipam.db

image:
	docker build -t $(IMAGE) .

kind-deploy: image
	kind load docker-image $(IMAGE)
	kubectl apply -k deploy/kind

clean:
	rm -rf bin
