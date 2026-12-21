#!/usr/bin/env bash
# Used by ci_gate.yaml and drive_sharing.yaml. Writes step output `mention`: the PR author as a Slack
# mention, or their plain GitHub login when no Slack account matches, and `email`: the address that
# matched Slack (the author's WEKA email; empty without a match). Never fails.
# Env: GH_TOKEN, SLACK_BOT_TOKEN, LOGIN, HEAD_SHA, REPO.
mention="$LOGIN"
matched=""

# A public profile email that is personal rather than corporate shadows the commit
# author email, which is the one that actually matches Slack, so try both.
candidates=(
  "$(gh api "users/$LOGIN" --jq '.email // empty' 2>/dev/null || true)"
  "$(gh api "repos/$REPO/commits/$HEAD_SHA" --jq '.commit.author.email // empty' 2>/dev/null || true)"
)

tried=""
for email in "${candidates[@]}"; do
  [[ -z "$email" || "$email" == *@users.noreply.github.com ]] && continue
  [[ "$tried" == *"<$email>"* ]] && continue
  [[ -z "$SLACK_BOT_TOKEN" ]] && break
  tried="$tried<$email>"

  response=$(curl -sS --get "https://slack.com/api/users.lookupByEmail" \
    --connect-timeout 10 --max-time 30 \
    --data-urlencode "email=$email" \
    -H "Authorization: Bearer $SLACK_BOT_TOKEN")
  id=$(echo "$response" | jq -r 'if .ok then .user.id // empty else empty end')
  if [[ -n "$id" ]]; then
    mention="<@${id}>"
    matched=$email
    break
  fi
  error=$(echo "$response" | jq -r '.error // "no match"')
  # `missing_scope` here means the app lacks `users:read.email`; see doc/dev/ci-gate.md.
  echo "::notice::Slack lookup for $LOGIN via $email: $error"
  [[ "$error" == "missing_scope" ]] && break
done

if [[ "$mention" == "$LOGIN" ]]; then
  echo "::notice::No Slack match for $LOGIN, naming them without a mention"
fi

echo "mention=$mention" >> "$GITHUB_OUTPUT"
echo "email=$matched" >> "$GITHUB_OUTPUT"
