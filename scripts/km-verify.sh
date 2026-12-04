#!/usr/bin/env bash
# Run after merging upstream: verifies the KM extensions still build and work.
set -euo pipefail
cd "$(dirname "$0")/.."

echo "== build / vet"
go build ./...
go vet ./internal/ext/... ./internal/container/

echo "== tests"
go test -count=1 ./internal/ext/... ./internal/container/ ./internal/datasource/...
go test -count=1 ./internal/application/service/ -run 'DataSource|Stream|Duplicate|Dedupe'

echo "== upstream touchpoints"
fail=0
check() { grep -q "$2" "$1" || { echo "MISSING in $1: $2"; fail=1; }; }
check internal/container/container.go 'km.RegisterConnectors'
check internal/application/service/knowledge_create.go 'km.SourceIdentityDedupe'
check internal/application/service/datasource_service.go 'RecordEmptyPage'
[ "$fail" = 0 ] || exit 1
echo "OK"
