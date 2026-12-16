#!/usr/bin/env bash
# Used by ci_gate.yaml's clients-only job. Waits until no kube context in $LAB_KUBE_CONTEXTS is in
# use on the testing service, whether by another PR's run, an execution started outside CI, or a
# manual block (someone working on the cluster by hand).
# Bounded by $WAIT_MINUTES (default 180): an execution orphaned by a dead runner keeps its context
# in use forever.
set -euo pipefail
WAIT_MINUTES=${WAIT_MINUTES:-180}

# --retry-all-errors: over a wait of hours, one 4xx blip (rate limit) must not fail the job.
svc() {  # path jq-filter
  curl --fail --retry 3 --retry-delay 5 --retry-all-errors -sS "$WEKA_TESTING_SERVICE_URL/api/$1" | jq -r "$2"
}

# A name the service does not report would never read as in use: fail instead of "free".
missing=$(svc kube-contexts '($ENV.LAB_KUBE_CONTEXTS|split(" ")|map(select(. != ""))) - [.contexts[].name]|join(" ")')
if [[ -n "$missing" ]]; then
  echo "::error::$WEKA_TESTING_SERVICE_URL/api/kube-contexts does not report: $missing"
  exit 1
fi

deadline=$((SECONDS + WAIT_MINUTES * 60))
while true; do
  # used_by also names an execution that holds the context as its backend. A blocked context is in
  # use too, and may still be held by an execution that was running when it was blocked: name both.
  busy=$(svc kube-contexts '[.contexts[]|select(.in_use and (.name|IN($ENV.LAB_KUBE_CONTEXTS|split(" ")[])))
    |"\(.name) (\([(.blocked|values|"blocked by \(.by): \(.reason)"), (.used_by|values|"execution \(.)")]|join("; ")))"]|join(", ")')
  if [[ -z "$busy" ]]; then echo "free: $LAB_KUBE_CONTEXTS"; exit 0; fi
  if (( SECONDS >= deadline )); then
    echo "::error::still in use after ${WAIT_MINUTES}m: $busy; stop the execution (POST /api/executions/{id}/stop) or ask whoever blocked it, then re-run"
    exit 1
  fi
  echo "[$(date -u '+%Y-%m-%dT%H:%M:%SZ')] in use: $busy, waiting"
  sleep 30
done
