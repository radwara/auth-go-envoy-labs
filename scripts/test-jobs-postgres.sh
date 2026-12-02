#!/usr/bin/env bash
set -euo pipefail

db=$(docker run -d --rm -e POSTGRES_USER=lab -e POSTGRES_PASSWORD=lab \
  -e POSTGRES_DB=authz -p 127.0.0.1::5432 postgres:17-alpine)
trap 'docker rm -f "$db" >/dev/null' EXIT
for _ in {1..30}; do
  if docker exec "$db" pg_isready -h 127.0.0.1 -U lab -d authz >/dev/null; then break; fi
  sleep 1
done
docker exec "$db" pg_isready -h 127.0.0.1 -U lab -d authz >/dev/null
address=$(docker port "$db" 5432/tcp)
export JOBS_TEST_DATABASE_URL="postgres://lab:lab@$address/authz?sslmode=disable"
# Both tests use the same disposable database and run sequentially.
go test -p 1 -race -count=1 -run TestPostgres ./internal/worker ./cmd/jobs
