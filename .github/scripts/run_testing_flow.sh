#!/usr/bin/env bash
# Used by drive_sharing.yaml and ci_gate.yaml. Subcommands against the testing service:
#   create  - POST $BODY as a new execution. Writes step output execution_id. Prints the service's
#             reply on failure, so a caller can react to its code (e.g. 409 CONTEXT_IN_USE). While
#             another VM cluster is being requested (409 VM_REQUEST_PENDING: one at a time), posts
#             again every 2 min for up to $VM_WAIT_MINUTES (default 45, 0 = no retry).
#   wait    - poll $EXECUTION_ID every 60 s until it succeeds; fails on any other final status,
#             after 5 consecutive unreadable polls, or after 200 minutes (on kubeContext "vm" the VM
#             claim, up to 20 min when the pool is busy, and the cluster bring-up are part of the
#             execution, on top of the test's 2 h).
#   stop    - best-effort stop of $EXECUTION_ID, or, when it is empty (create's reply was lost or the
#             job was cancelled first), of every running/pending execution whose comment carries
#             [$CI_RUN_TAG] in flow $TEST_NAME; never fails.
#   vm-request - claim a cluster of $VM_COUNT backend VMs, outside any execution, for $VM_TTL_HOURS
#             (Port frees them then, whatever happens to this job). Prints the cluster's name, or the
#             service's reply on failure (e.g. 409 VM_REQUEST_PENDING; HTTP 000 when the reply was
#             lost, and the claim may exist all the same).
#   vm-release - best-effort release of $VM_CLUSTER, a pending claim included; never fails. Nobody
#             else frees a ready cluster claimed by vm-request before its TTL.
# Env: WEKA_TESTING_SERVICE_URL, BODY, VM_WAIT_MINUTES, EXECUTION_ID, CI_RUN_TAG, TEST_NAME (default
#      drive-sharing-regression), VM_COUNT, VM_TTL_HOURS, VM_OWNER (optional), VM_CLUSTER.
set -euo pipefail

create() {
  local resp code
  # Posts again only on 409 VM_REQUEST_PENDING, which created nothing. Any other failure, a lost
  # reply included, is never retried: on "vm" a POST the service already accepted would start a
  # second execution and claim a second set of VMs; on a fixed context it would come back 409 and
  # lose the execution's id.
  local deadline=$((SECONDS + ${VM_WAIT_MINUTES:-45} * 60))
  while true; do
    resp=$(curl -sS -w "\n%{http_code}" \
      -X POST "$WEKA_TESTING_SERVICE_URL/api/executions" -H "Content-Type: application/json" -d "$BODY")
    code=$(tail -n1 <<< "$resp")
    resp=$(sed '$d' <<< "$resp")
    [[ "$code" == 409 ]] && grep -q VM_REQUEST_PENDING <<< "$resp" && (( SECONDS + 120 <= deadline )) || break
    echo "[$(date -u '+%H:%M:%S')] another VM cluster is being requested, posting again in 2 min: $resp"
    sleep 120
  done
  if [[ "$code" -lt 200 || "$code" -ge 300 ]]; then
    echo "::error::testing service POST /api/executions returned HTTP $code. Response: $resp"
    exit 1
  fi
  local id
  id=$(jq -r '.execution_id // empty' <<< "$resp")
  if [[ -z "$id" ]]; then
    echo "::error::testing service did not return execution_id. Response: $resp"
    exit 1
  fi
  echo "::notice::Execution: $WEKA_TESTING_SERVICE_URL/execution/$id"
  echo "execution_id=$id" >> "$GITHUB_OUTPUT"
}

wait_for() {
  local max_polls=200 max_empty=5 empty=0 status code rc i name=${TEST_NAME:-drive-sharing-regression}
  local curl_err resp_body
  curl_err=$(mktemp); resp_body=$(mktemp)
  for ((i=1; i<=max_polls; i++)); do
    rc=0
    code=$(curl --max-time 30 --retry 3 --retry-delay 5 --retry-connrefused -sS -o "$resp_body" -w '%{http_code}' \
      "$WEKA_TESTING_SERVICE_URL/api/executions/$EXECUTION_ID" -H "Content-Type: application/json" 2>"$curl_err") || rc=$?
    # resp_body is reused across polls: a failed poll would otherwise re-read the last "running".
    # `// empty` so a missing/null .status yields "" instead of the string "null"
    status=""
    if [[ $rc -eq 0 && $code == 2?? ]]; then
      status=$(jq -r '.status // empty' < "$resp_body" 2>/dev/null || true)
    fi
    echo "[$(date -u '+%Y-%m-%dT%H:%M:%SZ')] [$i/$max_polls] Status: ${status:-<unreachable>}"
    case "$status" in
      succeeded) return 0 ;;
      running|pending) empty=0 ;;
      "")
        # a failed poll (network blip, bad gateway) is not a bad test state: tolerate a few in a row
        empty=$((empty + 1))
        echo "::warning::could not read execution status (attempt $empty/$max_empty) - retrying"
        echo "  curl exit=$rc http_code=${code:-none}"
        [[ -s "$curl_err" ]] && echo "  curl error: $(cat "$curl_err")"
        [[ -s "$resp_body" ]] && echo "  response body (truncated): $(head -c 300 "$resp_body")"
        if [[ $empty -ge $max_empty ]]; then
          echo "::error::testing service unreachable for $max_empty consecutive polls"
          exit 1
        fi ;;
      *) echo "::error::$name test failed with status: $status"; exit 1 ;;
    esac
    if [[ $i -eq $max_polls ]]; then
      echo "::error::$name test timed out after $max_polls minutes"
      exit 1
    fi
    sleep 60
  done
}

stop() {
  local ids="${EXECUTION_ID:-}" id
  if [[ -z "$ids" && -n "${CI_RUN_TAG:-}" ]]; then
    # The tag is unique to this run, so an execution carrying it is ours.
    ids=$(curl --fail --max-time 20 -sS "$WEKA_TESTING_SERVICE_URL/api/executions?flowName=${TEST_NAME:-drive-sharing-regression}" \
      | jq -r --arg tag "[$CI_RUN_TAG]" '(.executions // [])[]
          | select((.status == "running" or .status == "pending") and ((.comment // "") | contains($tag)))|.id') \
      || { echo "::warning::could not list executions tagged $CI_RUN_TAG"; return 0; }
  fi
  if [[ -z "$ids" ]]; then echo "no execution to stop"; return 0; fi
  for id in $ids; do
    # Bounded: on cancel, GitHub's short cleanup window must still fit the Slack report after this.
    curl --fail --max-time 20 --retry 2 --retry-delay 5 -sS -X POST \
      "$WEKA_TESTING_SERVICE_URL/api/executions/$id/stop" \
      -H "Content-Type: application/json" \
      && echo "stopped execution $id" || echo "::warning::could not stop execution $id"
  done
}

vm_request() {
  local resp code name rc=0
  resp=$(curl --max-time 30 -sS -w "\n%{http_code}" -X POST "$WEKA_TESTING_SERVICE_URL/api/vm-clusters" \
    -H "Content-Type: application/json" \
    -d "$(jq -n --argjson count "$VM_COUNT" --argjson ttl "$VM_TTL_HOURS" --arg owner "${VM_OWNER:-}" \
      '{count: $count, ttlHours: $ttl, owner: $owner}')") || rc=$?
  code=$(tail -n1 <<< "$resp")
  resp=$(sed '$d' <<< "$resp")
  (( rc == 0 )) || code=000  # a reply cut off after its headers still has a status code
  name=$(jq -r '.name // empty' <<< "$resp" 2>/dev/null || true)
  if [[ "$code" != 2?? || -z "$name" ]]; then
    echo "::error::testing service POST /api/vm-clusters returned HTTP $code. Response: $resp"
    exit 1
  fi
  echo "$name"
}

vm_release() {
  if [[ -z "${VM_CLUSTER:-}" ]]; then echo "no VM cluster to release"; return 0; fi
  local code i
  # 409 VM_CLUSTER_IN_USE while a just-stopped execution winds down. Bounded: on cancel, GitHub's
  # short cleanup window must still fit the Slack report after this.
  for ((i=0; i<9; i++)); do
    code=$(curl --max-time 20 --retry 2 --retry-delay 5 -sS -o /dev/null -w '%{http_code}' -X POST \
      "$WEKA_TESTING_SERVICE_URL/api/vm-clusters/$VM_CLUSTER/release" || true)
    [[ "$code" == 409 ]] || break
    sleep 10
  done
  if [[ "$code" == 2?? ]]; then
    echo "released VM cluster $VM_CLUSTER"
  else
    echo "::warning::could not release VM cluster $VM_CLUSTER (HTTP ${code:-none}): Port frees it when its TTL runs out"
  fi
}

case "${1:-}" in
  create) create ;;
  wait) wait_for ;;
  stop) stop ;;
  vm-request) vm_request ;;
  vm-release) vm_release ;;
  *) echo "usage: $0 create|wait|stop|vm-request|vm-release" >&2; exit 2 ;;
esac
