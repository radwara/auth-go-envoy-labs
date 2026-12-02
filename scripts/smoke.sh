#!/usr/bin/env bash
set -euo pipefail
base="http://127.0.0.1:8080"
body=$(mktemp)
stopped=''
id=''
job=''
recovery_job=''
exhausted_job=''
jobs_stopped=false
cleanup() {
  if [[ -n "$stopped" ]]; then docker compose start "$stopped" >/dev/null || true; fi
  if [[ "$jobs_stopped" == true ]]; then docker compose start jobs >/dev/null || true; fi
  local job_id
  for job_id in "$job" "$recovery_job" "$exhausted_job"; do
    if [[ "$job_id" =~ ^[0-9]+$ ]]; then
      docker compose exec -T postgres psql -U lab -d authz -q -v ON_ERROR_STOP=1 -v job="$job_id" >/dev/null <<'SQL' || true
DELETE FROM jobs WHERE id = :'job';
SQL
    fi
  done
  if [[ -n "$id" ]]; then curl -fsS --max-time 5 -X DELETE "$base/policies/$id" >/dev/null || true; fi
  rm -f "$body"
}
trap cleanup EXIT

expect() {
  local expected=$1
  shift
  local actual
  actual=$(curl -sS --max-time 5 -o "$body" -w '%{http_code}' "$@")
  if [[ "$actual" != "$expected" ]]; then
    printf 'Expected %s, got %s\n' "$expected" "$actual" >&2
    cat "$body" >&2
    return 1
  fi
}

json() {
  jq -e "$@" "$body" >/dev/null
}

tries=0
until curl -fs --max-time 3 "$base/healthz" >/dev/null; do
  tries=$((tries + 1))
  if (( tries >= 40 )); then echo 'Control plane did not become ready' >&2; exit 1; fi
  sleep 1
done

input=$(jq -nc --arg subject "smoke-$(date +%s)-$$" '{subject:$subject,action:"read",resource:"document:7"}')
rule=$(jq -c '. + {effect:"allow"}' <<<"$input")
deny=$(jq -c '. + {effect:"deny"}' <<<"$input")
header='Content-Type: application/json'

expect 201 -H "$header" -d "$rule" "$base/policies"
id=$(jq -er '.id' "$body")
expect 409 -H "$header" -d "$rule" "$base/policies"
expect 200 "$base/policies/$id"
json '.effect == "allow"'
expect 200 "$base/policies?after=$((id - 1))"
# shellcheck disable=SC2016
json --argjson id "$id" 'any(.[]; .id == $id)'
expect 200 -X PUT -H "$header" -d "$deny" "$base/policies/$id"
json '.effect == "deny"'

replicas=''
for _ in {1..16}; do
  if expect 200 -H "$header" -d "$input" "$base/authorize"; then
    json '.allowed == false and .reason == "explicit_deny"'
    replicas="$replicas $(jq -er '.replica' "$body")"
    if [[ "$replicas" == *decision-a* && "$replicas" == *decision-b* ]]; then break; fi
  fi
  sleep 1
done
[[ "$replicas" == *decision-a* && "$replicas" == *decision-b* ]]
echo "Observed both decision replicas"

expect 200 -X PUT -H "$header" -d "$rule" "$base/policies/$id"
expect 200 -H "$header" -d "$input" "$base/authorize"
json '.allowed == true and .reason == "explicit_allow"'
expect 202 -H "$header" -d "$input" "$base/jobs"
job=$(jq -er '.id' "$body")
json '.status == "queued"'
await_job() {
  local job_id=$1
  for _ in {1..60}; do
    if expect 200 "$base/jobs/$job_id" && json '.status == "succeeded" and .result.allowed == true'; then return 0; fi
    sleep 0.25
  done
  echo "Job $job_id did not succeed" >&2
  return 1
}
await_job "$job"

# Restart re-runs the migration against the existing database and must preserve
# completed status. Seed a previously claimed job with an expired lease.
jobs_stopped=true
docker compose stop jobs
recovery_job=$(docker compose exec -T postgres psql -U lab -d authz -Atq -v ON_ERROR_STOP=1 -v job="$job" <<'SQL'
INSERT INTO jobs (subject, action, resource, status, attempt, lease_until)
SELECT subject, action, resource, 'running', 1, now() - interval '1 second'
FROM jobs WHERE id = :'job' RETURNING id;
SQL
)
[[ "$recovery_job" =~ ^[0-9]+$ ]]
exhausted_job=$(docker compose exec -T postgres psql -U lab -d authz -Atq -v ON_ERROR_STOP=1 -v job="$job" <<'SQL'
INSERT INTO jobs (subject, action, resource, status, attempt, lease_until)
SELECT subject, action, resource, 'running', 3, now() - interval '1 second'
FROM jobs WHERE id = :'job' RETURNING id;
SQL
)
[[ "$exhausted_job" =~ ^[0-9]+$ ]]
docker compose start jobs
jobs_stopped=false
await_job "$job"
await_job "$recovery_job"
attempt=$(docker compose exec -T postgres psql -U lab -d authz -Atq -v ON_ERROR_STOP=1 -v job="$recovery_job" <<'SQL'
SELECT attempt FROM jobs WHERE id = :'job';
SQL
)
[[ "$attempt" == 2 ]]
expect 200 "$base/jobs/$exhausted_job"
json '.status == "failed" and .error == "job attempts exhausted" and (has("result") | not)'

stopped=decision-a
docker compose stop "$stopped"
sleep 5
for _ in {1..4}; do
  expect 200 -H "$header" -d "$input" "$base/authorize"
  json '.allowed == true and .replica == "decision-b"'
done
curl -fsS --max-time 5 http://127.0.0.1:9901/stats/prometheus >"$body"
grep -q '^envoy_cluster_upstream_rq_total.*decision' "$body"

expect 204 -X DELETE "$base/policies/$id"
expect 404 "$base/policies/$id"
expect 200 -H "$header" -d "$input" "$base/authorize"
json '.allowed == false and .reason == "no_matching_policy"'
id=''
echo 'Passed policy CRUD, gRPC, durable jobs and lease recovery, replica failover, and proxy metrics checks'
