.PHONY: check test vet fmt frontend-install frontend-typecheck frontend-build run

check: test vet frontend-typecheck frontend-build

test:
	go test ./...

vet:
	go vet ./...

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
