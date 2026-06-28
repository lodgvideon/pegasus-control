# pegasus-control developer tasks.
BINARY    := pegasus-ctl
PKG       := ./cmd/pegasus-ctl
IMAGE     := pegasus-control:dev
TOKEN     ?= dev-secret-token

.PHONY: build test vet tidy run docker clean

## build: compile a static binary into ./bin
build:
	CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o bin/$(BINARY) $(PKG)

## test: run the full test suite
test:
	go test ./...

## vet: run go vet across all packages
vet:
	go vet ./...

## tidy: sync go.mod / go.sum
tidy:
	go mod tidy

## run: build and start the server locally (override TOKEN=...)
run: build
	./bin/$(BINARY) -token=$(TOKEN)

## docker: build the container image
docker:
	docker build -t $(IMAGE) .

## clean: remove build artifacts
clean:
	rm -rf bin
