BINARY := repo-bot
IMAGE ?= ghcr.io/brokkai/repo-bot

.PHONY: build test check vet image
build:
	go build -o bin/$(BINARY) ./cmd/$(BINARY)
test:
	go test -race ./...
vet:
	go vet ./...
check: test vet
image:
	docker build -t $(IMAGE):latest .
