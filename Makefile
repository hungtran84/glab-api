.PHONY: test lint build run

test:
	go test -race -v ./...

lint:
	gofmt -l .
	go vet ./...

build:
	CGO_ENABLED=0 go build -o bin/glab-api ./cmd/server

run:
	AUTH_MODE=dev-bypass go run ./cmd/server
