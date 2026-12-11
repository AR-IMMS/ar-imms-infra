ifeq ($(OS),Windows_NT)
PYTHON ?= python
else
PYTHON ?= python3
endif
PROFILE ?= normal

.PHONY: setup up down chaos-validate chaos-test chaos-test-race chaos-demo

setup up down:
	$(PYTHON) scripts/bootstrap.py $@ --profile $(PROFILE)

chaos-validate:
	cd tools/chaos-runner && go run ./cmd/chaos-runner validate --inventory inventory.single-host.yaml --scenarios all

chaos-test:
	cd tools/edge-probe && go vet ./cmd/... ./internal/loadgen ./internal/pool ./internal/chaoshooks && go build ./... && go test -count=1 ./...
	cd tools/chaos-runner && go vet ./... && go build ./... && go test -count=1 ./...

chaos-test-race:
	cd tools/edge-probe && docker run --rm -v "$(CURDIR)/tools/edge-probe:/src" -v arimms-gomodcache:/go/pkg/mod -w /src golang:1.26.11 go test -race -count=1 ./...
	cd tools/chaos-runner && docker run --rm -v "$(CURDIR)/tools/chaos-runner:/src" -v arimms-gomodcache:/go/pkg/mod -w /src golang:1.26.11 go test -race -count=1 ./...

chaos-demo:
	cd tools/chaos-runner && go run ./cmd/chaos-runner run --inventory inventory.single-host.yaml --scenarios all --mode fast-demo --seed 42
