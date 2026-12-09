#!/usr/bin/env bash
# Used by ci_gate.yaml and drive_sharing.yaml. Looks at earlier attempts of job $JOB on commit $HEAD_SHA
# (all runs of workflow file ${WORKFLOW:-ci_gate.yaml} and re-run attempts) and writes step outputs
# operator_image and operator_helm_image when an operator was already published for this commit.
set -euo pipefail

# curl, not gh: the self-hosted test runners have no gh.
api() {  # path jq-filter
  curl --fail --retry 3 --retry-delay 5 -sS -H "Authorization: Bearer $GH_TOKEN" \
    -H "Accept: application/vnd.github+json" "$GITHUB_API_URL/repos/$GITHUB_REPOSITORY/$1" | jq -r "$2"
}

# Completed, non-skipped attempts of this job on this commit, newest first.
runs=$(api "actions/workflows/${WORKFLOW:-ci_gate.yaml}/runs?head_sha=$HEAD_SHA&event=pull_request&per_page=100" '.workflow_runs[].id')
jobs=""
for run in $runs; do
  j=$(api "actions/runs/$run/jobs?filter=all&per_page=100" \
    ".jobs[]|select(.name==\"$JOB\" and .status==\"completed\" and .conclusion!=\"skipped\")|\"\(.completed_at) \(.id)\"")
  jobs+="$j"$'\n'
done
jobs=$(sort -r <<< "$jobs")

while read -r _ id; do
  [[ -z "$id" ]] && continue
  m=$(api "check-runs/$id/annotations?per_page=100" 'first(.[]|select(.message|startswith("Operator versions: "))|.message) // empty')
  if [[ -n "$m" ]]; then
    read -r _ _ img helm <<< "$m"
    echo "reusing operator published by job $id: $img $helm"
    echo "operator_image=$img" >> "$GITHUB_OUTPUT"
    echo "operator_helm_image=$helm" >> "$GITHUB_OUTPUT"
    exit 0
  fi
done <<< "$jobs"
