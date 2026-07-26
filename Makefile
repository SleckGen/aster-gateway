.PHONY: check test vet build fmt frontend-install frontend-typecheck frontend-build run

check: test vet build frontend-typecheck frontend-build

test:
	go test ./...

vet:
	go vet ./...

build:
	go build ./...

fmt:
	gofmt -w ./cmd ./internal

frontend-install:
	npm --prefix frontend install

frontend-typecheck:
	npm --prefix frontend run typecheck

frontend-build:
	npm --prefix frontend run build

run:
	go run ./cmd/server
