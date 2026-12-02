#!/usr/bin/env bash
set -euo pipefail

# This workflow owns a fresh, disposable kind cluster.
cluster="authz-smoke-$$"
context="kind-$cluster"
work=$(mktemp -d)
created=false
forward_pid=''
k() { kubectl --context "$context" "$@"; }
cleanup() {
  if [[ -n "$forward_pid" ]]; then kill "$forward_pid" 2>/dev/null || true; fi
  if [[ "$created" == true ]]; then kind delete cluster --name "$cluster" || true; fi
  rm -rf -- "$work"
}
trap cleanup EXIT

kind create cluster --name "$cluster" --wait 120s
created=true
docker build -t auth-go-envoy-labs:local .
kind load docker-image auth-go-envoy-labs:local --name "$cluster"

# Reuse the Compose Envoy configuration with one headless DNS endpoint.
sed -e 's/address: decision-a, port_value: 9090/address: decision, port_value: 9090/' \
  -e 's/address: 0.0.0.0, port_value: 9901/address: 127.0.0.1, port_value: 9901/' deploy/envoy.yaml |
  awk '/socket_address: \{address: decision, port_value: 9090\}/{print; exit} {print}' >"$work/envoy.yaml"
k create configmap envoy-config --from-file=envoy.yaml="$work/envoy.yaml"
k create configmap postgres-schema --from-file=001-policies.sql=deploy/schema.sql
k create secret generic lab-database --from-literal=POSTGRES_USER=lab \
  --from-literal=POSTGRES_PASSWORD=lab --from-literal=POSTGRES_DB=authz \
  '--from-literal=DATABASE_URL=postgres://lab:lab@postgres:5432/authz?sslmode=disable'
k apply --dry-run=server -f deploy/kubernetes/
k apply -f deploy/kubernetes/postgres.yaml
k rollout status statefulset/postgres --timeout=120s
k apply -f deploy/kubernetes/apps.yaml -f deploy/kubernetes/envoy.yaml
for deployment in control decision jobs envoy; do
  k rollout status "deployment/$deployment" --timeout=120s
done
k port-forward --address 127.0.0.1 svc/envoy :8080 >"$work/forward.log" 2>&1 &
forward_pid=$!
local_port=''
for _ in {1..30}; do
  if ! kill -0 "$forward_pid" 2>/dev/null; then cat "$work/forward.log" >&2; exit 1; fi
  local_port=$(sed -n 's/^Forwarding from 127\.0\.0\.1:\([0-9][0-9]*\) -> 8080$/\1/p' "$work/forward.log")
  if [[ "$local_port" =~ ^[0-9]+$ ]]; then break; fi
  sleep 1
done
if [[ ! "$local_port" =~ ^[0-9]+$ ]]; then cat "$work/forward.log" >&2; exit 1; fi
base="http://127.0.0.1:$local_port"
for _ in {1..30}; do
  if ! kill -0 "$forward_pid" 2>/dev/null; then cat "$work/forward.log" >&2; exit 1; fi
  if curl -fsS --max-time 2 "$base/healthz" >/dev/null 2>&1; then break; fi
  sleep 1
done
curl -fsS --max-time 2 "$base/healthz" >/dev/null

request() {
  local expected=$1 status
  shift
  status=$(curl -sS --max-time 5 -o "$work/body" -w '%{http_code}' "$@")
  if [[ "$status" != "$expected" ]]; then
    cat "$work/body" >&2
    echo "Expected HTTP $expected, got $status" >&2
    return 1
  fi
}
header='Content-Type: application/json'
input='{"subject":"kubernetes-smoke","action":"read","resource":"document:7"}'
rule=$(jq -c '. + {effect:"allow"}' <<<"$input")
request 201 -H "$header" -d "$rule" "$base/policies"
id=$(jq -er '.id' "$work/body")
request 200 "$base/policies/$id"
jq -e '.effect == "allow"' "$work/body" >/dev/null
request 200 "$base/policies"
jq -e --argjson id "$id" 'any(.[]; .id == $id)' "$work/body" >/dev/null
deny=$(jq -c '.effect = "deny"' <<<"$rule")
request 200 -X PUT -H "$header" -d "$deny" "$base/policies/$id"
request 200 "$base/policies/$id"
jq -e '.effect == "deny"' "$work/body" >/dev/null
request 200 -X PUT -H "$header" -d "$rule" "$base/policies/$id"
request 200 "$base/policies/$id"
jq -e '.effect == "allow"' "$work/body" >/dev/null

# Restart the decision pods so the startup snapshots include the smoke policy.
k rollout restart deployment/decision
k rollout status deployment/decision --timeout=120s
seen=''
for _ in {1..30}; do
  if request 200 -H "$header" -d "$input" "$base/authorize" &&
     jq -e '.allowed == true and .reason == "explicit_allow"' "$work/body" >/dev/null; then
    seen=$(printf '%s\n%s\n' "$seen" "$(jq -er '.replica' "$work/body")" | sed '/^$/d' | sort -u)
    if [[ $(printf '%s\n' "$seen" | wc -l) -ge 2 ]]; then break; fi
  fi
  sleep 1
done
[[ $(printf '%s\n' "$seen" | wc -l) -ge 2 ]]

request 202 -H "$header" -d "$input" "$base/jobs"
job=$(jq -er '.id' "$work/body")
for _ in {1..20}; do
  request 200 "$base/jobs/$job"
  if jq -e '.status == "succeeded" and .result.allowed == true' "$work/body" >/dev/null; then break; fi
  sleep 1
done
jq -e '.status == "succeeded" and .result.allowed == true' "$work/body" >/dev/null
request 204 -X DELETE "$base/policies/$id"
request 404 "$base/policies/$id"
echo 'Passed Kubernetes CRUD, two-replica authorization, and jobs smoke checks'
