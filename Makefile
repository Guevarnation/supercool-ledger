.DEFAULT_GOAL := test

PG_DSN ?= postgres://ledger:ledger@localhost:5432/ledger_dev?sslmode=disable

.PHONY: test test-integration test-all run run-pg build fmt vet up down

test:
	go test -race -count=1 ./...

test-integration:
	go test -race -count=1 -tags integration ./internal/storage/postgres/...

test-all: test test-integration

run:
	go run ./cmd/api/

run-pg:
	DATABASE_URL="$(PG_DSN)" go run ./cmd/api/

build:
	go build -o bin/api ./cmd/api/

fmt:
	gofmt -w .

vet:
	go vet ./...

up:
	docker compose up --build

down:
	docker compose down -v
