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

if [ -n "${KM_TEST_BASE_URL:-}" ]; then
  echo "== isolation (live instance: $KM_TEST_BASE_URL)"
  go test -count=1 -v ./internal/ext/km/isolation/
  echo "(test users are named kmiso_*; remove with scripts/km-iso-cleanup.sh)"
else
  echo "== isolation: SKIPPED (set KM_TEST_BASE_URL and KM_TEST_STUB_HOST to run; required before go-live)"
fi

echo "== upstream touchpoints"
fail=0
check() { grep -q "$2" "$1" || { echo "MISSING in $1: $2"; fail=1; }; }
check internal/container/container.go 'km.RegisterConnectors'
check internal/application/service/knowledge_create.go 'km.SourceIdentityDedupe'
check internal/application/service/datasource_service.go 'RecordEmptyPage'
[ "$fail" = 0 ] || exit 1
echo "OK"
