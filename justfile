default:
    @just --list

build:
    go build -o aviator-ci ./cmd/aviator-ci

test:
    go test --vet=all ./...

lint:
    #!/usr/bin/env bash
    set -euo pipefail
    unformatted="$(go tool gofumpt -l . ; go tool goimports -l .)"
    if [ -n "$unformatted" ]; then
        echo "not formatted, run 'just fmt':"
        echo "$unformatted"
        exit 1
    fi
    go tool golangci-lint run

fmt:
    go tool gofumpt -w .
    go tool goimports -w .

# just run -- run --check tests -- make test
run *ARGS:
    go run ./cmd/aviator-ci {{ARGS}}
