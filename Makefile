SHELL := /bin/bash
ENV := source scripts/env.sh

.PHONY: deps build test race vet fmt e2e clean clean-cache

deps:
	$(ENV) && go mod download

build: deps
	$(ENV) && go build -o kfs .

test: deps
	$(ENV) && go test ./...

race: deps
	$(ENV) && go test -race ./...

vet: deps
	$(ENV) && go vet ./...

fmt:
	$(ENV) && gofmt -l -w main.go internal

e2e: deps
	$(ENV) && go test -run 'TestE2E' -v ./...

clean:
	rm -f kfs

clean-cache:
	rm -rf .cache
