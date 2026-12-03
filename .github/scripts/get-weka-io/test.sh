#!/usr/bin/env bash
# Used by offline-package-check.yaml (PRs) and offline-package.yaml (before a build). Unit tests for
# get-weka-io.sh: sources it and replaces the network calls (gw_request, s3_put, sleep) with stubs.
# Each test queues canned "STATUS:BODY" responses and checks the calls in the order they were
# made. No network, no token. Prints PASS/FAIL per test; exits non-zero if any fails.
# shellcheck disable=SC2329  # stubs are invoked by the sourced script
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
readonly HERE
# shellcheck source-path=SCRIPTDIR source=get-weka-io.sh
source "$HERE/get-weka-io.sh"
unset GET_WEKA_IO_URL

SCRATCH="$(mktemp -d)"
readonly SCRATCH
trap 'rm -rf "$SCRATCH"' EXIT

readonly VER=0.0.0-offline-test.1
readonly REL="/dist/v1/operator/$VER"
readonly SHA=5891b5b522d5df086d0ff0b110fbd9d21bb4fc7163af34d08286a2e846f6be03
readonly PKG="$SCRATCH/pkg.tar.gz"
readonly LOG="$SCRATCH/calls.log"
readonly QUEUE="$SCRATCH/queue"
readonly EXISTING='200:{"offline_package":{"exists":true,"sha256":"ab12"}}'
UPLOADED="$(printf '200:{"offline_package":{"exists":true,"sha256":"%s"}}' "$SHA")"
readonly UPLOADED

assert_fails() {
  if "$@" 2>/dev/null; then
    printf '  expected failure: %s\n' "$*" >&2
    return 1
  fi
}

assert_eq() {
  local want="$1" got="$2"

  if [[ "$want" != "$got" ]]; then
    printf '  want: %s\n  got:  %s\n' "$want" "$got" >&2
    return 1
  fi
}

# assert_out WANT CMD...: CMD's stdout equals WANT.
assert_out() {
  local want="$1" got
  shift

  got="$("$@")"
  assert_eq "$want" "$got"
}

assert_line() {
  local line="$1" text="$2"

  if ! grep -qxF -- "$line" <<<"$text"; then
    printf '  missing line: %s\n  in:\n%s\n' "$line" "$text" >&2
    return 1
  fi
}

assert_no_match() {
  local re="$1" file="$2"

  if grep -q -- "$re" "$file"; then
    printf '  unexpected match for %s in %s\n' "$re" "$file" >&2
    return 1
  fi
}

# fail_stderr CMD...: CMD must fail; prints what it wrote to stderr.
fail_stderr() {
  local err

  if err="$("$@" 2>&1 >/dev/null)"; then
    printf '  expected failure: %s\n' "$*" >&2
    return 1
  fi

  printf '%s\n' "$err"
}

# Each queued response is "STATUS:BODY"; the gw_request stub answers with the first one.
queue() {
  local r
  : >"$QUEUE"

  for r in "$@"; do
    printf '%s\t%s\n' "${r%%:*}" "${r#*:}" >>"$QUEUE"
  done
}

reset_stubs() {
  WORK="$SCRATCH/work"
  rm -rf "$WORK"
  mkdir -p "$WORK"

  : >"$LOG"
  : >"$QUEUE"
  printf 'hello\n' >"$PKG"
  export GET_WEKA_IO_TOKEN=tok

  gw_request() {
    local method="$1" path="$2" out="$3" data="${4:-}"
    local line payload

    if [[ -n "$data" ]]; then
      payload="$(<"$data")"
      printf '%s %s %s\n' "$method" "$path" "$payload" >>"$LOG"
    else
      printf '%s %s\n' "$method" "$path" >>"$LOG"
    fi

    line="$(head -n1 "$QUEUE")"
    sed -i.bak 1d "$QUEUE"
    # An exhausted queue keeps answering an empty release.
    if [[ -z "$line" ]]; then
      line=$'200\t{}'
    fi

    printf '%s' "${line#*$'\t'}" >"$out"
    printf '%s' "${line%%$'\t'*}"
  }
  s3_put() { printf 'S3PUT %s %s %s\n' "$1" "$2" "$3" >>"$LOG"; }
  # Advances the clock wait_for_package's deadline reads, without waiting.
  sleep() {
    printf 'SLEEP %s\n' "$1" >>"$LOG"
    SECONDS=$((SECONDS + $1))
  }
}

test_check_version() {
  check_version 1.17.3
  check_version 1.17.3-dev.4
  assert_fails check_version v1.17.3
  assert_fails check_version ""
}

test_checksum_header() {
  assert_out WJG1tSLV3whtD/CxEPvZ0hu0/HFjrzTQgoai6Eb2vgM= checksum_header "$SHA"
}

test_gw_request_requires_token() {
  : >"$LOG"
  curl() { printf 'curl\n' >>"$LOG"; }

  GET_WEKA_IO_TOKEN='' assert_fails gw_request GET /x "$SCRATCH/out"
  assert_out "" cat "$LOG"
}

test_gw_request_token_not_in_argv() {
  local argv="$SCRATCH/argv" stdin="$SCRATCH/stdin" args
  curl() {
    printf '%s\n' "$@" >"$argv"
    cat >"$stdin"
    printf 200
  }

  GET_WEKA_IO_TOKEN=secret-xyz \
    gw_request POST /dist/v1/operator "$SCRATCH/out" "$SCRATCH/out" >/dev/null

  assert_no_match secret-xyz "$argv"
  assert_out 'user = "secret-xyz:"' cat "$stdin"
  args="$(<"$argv")"
  assert_line -K "$args"
  assert_line --retry-all-errors "$args"
  assert_line --max-time "$args"
  assert_line https://get.weka.io/dist/v1/operator "$args"
}

test_ensure_release_found() {
  local out
  reset_stubs
  queue "$EXISTING"

  out="$(ensure_release "$VER")"

  assert_line package_exists=true "$out"
  assert_line package_sha256=ab12 "$out"
  assert_out "GET $REL" cat "$LOG"
}

test_ensure_release_creates() {
  local out want
  reset_stubs
  queue "404:" "201:{}" "200:{}"

  out="$(ensure_release "$VER")"

  assert_line package_exists=false "$out"
  want="$(printf '%s\n' \
    "GET $REL" \
    "POST /dist/v1/operator {\"id\":\"$VER\"}" \
    "GET $REL")"
  assert_out "$want" cat "$LOG"
}

test_ensure_release_race() {
  local out
  reset_stubs
  queue "404:" "409:conflict" "200:{}"

  out="$(ensure_release "$VER")"

  assert_line package_exists=false "$out"
}

test_ensure_release_post_fails() {
  local err
  reset_stubs
  queue "404:" "500:boom" "404:"

  err="$(fail_stderr ensure_release "$VER")"

  grep -q 500 <<<"$err"
  grep -q boom <<<"$err"
}

test_upload_package_skips_existing() {
  local out
  reset_stubs
  queue "$EXISTING"

  out="$(upload_package "$VER" "$PKG" 2>&1)"

  assert_line "package already on get.weka.io, sha256 ab12; run with replace to rebuild" "$out"
  assert_out "GET $REL" cat "$LOG"
}

test_upload_package_replace_order() {
  local want
  reset_stubs
  queue "$EXISTING" "204:" "200:https://s3.example/upload?sig=1" "$UPLOADED"

  upload_package "$VER" "$PKG" --replace >/dev/null

  want="$(printf '%s\n' \
    "GET $REL" \
    "DELETE $REL/offline-package" \
    "GET $REL/offline-package/upload-link?sha256=$SHA" \
    "S3PUT https://s3.example/upload?sig=1 $PKG $SHA" \
    "GET $REL")"
  assert_out "$want" cat "$LOG"
}

test_upload_package_polls_until_sha_matches() {
  local sleeps
  reset_stubs
  queue "200:{}" "200:https://s3.example/u" '200:{"offline_package":{"exists":false}}' "$UPLOADED"

  upload_package "$VER" "$PKG" >/dev/null

  sleeps="$(grep -c '^SLEEP 10$' "$LOG")"
  assert_eq 1 "$sleeps"
  assert_no_match '^DELETE' "$LOG"
}

test_upload_package_poll_times_out() {
  local err
  reset_stubs
  queue "200:{}" "200:https://s3.example/u"

  err="$(fail_stderr upload_package "$VER" "$PKG")"

  grep -q "$VER" <<<"$err"
}

test_upload_package_poll_fails_on_error() {
  local err
  reset_stubs
  queue "200:{}" "200:https://s3.example/u" "401:unauthorized"

  err="$(fail_stderr upload_package "$VER" "$PKG")"

  grep -q 401 <<<"$err"
  assert_no_match '^SLEEP' "$LOG"
}

test_upload_package_upload_link_fails() {
  reset_stubs
  queue "200:{}" "500:boom"

  assert_fails upload_package "$VER" "$PKG"
  assert_no_match '^S3PUT' "$LOG"
}

test_upload_package_delete_fails() {
  reset_stubs
  queue "$EXISTING" "500:boom"

  assert_fails upload_package "$VER" "$PKG" --replace
  assert_no_match upload-link "$LOG"
}

test_upload_package_replace_missing_file() {
  reset_stubs
  queue "$EXISTING"

  assert_fails upload_package "$VER" "$SCRATCH/missing.tar.gz" --replace
  assert_no_match '^DELETE' "$LOG"
}

test_ensure_release_has_notes() {
  local out
  reset_stubs

  queue '200:{"notes":""}'
  out="$(ensure_release "$VER")"
  assert_line has_notes=false "$out"

  queue '200:{"notes":"x"}'
  out="$(ensure_release "$VER")"
  assert_line has_notes=true "$out"

  queue '200:{}'
  out="$(ensure_release "$VER")"
  assert_line has_notes=false "$out"

  queue '200:{"offline_package":{"exists":true,"sha256":"ab12"},"notes":"x"}'
  out="$(ensure_release "$VER")"
  assert_line has_notes=true "$out"
  assert_line package_sha256=ab12 "$out"
}

test_set_notes_writes_when_empty() {
  local notes="$SCRATCH/notes.md" want calls body sent
  printf '## Notes\nCommits: abc1234\nsay "hi"\n' >"$notes"
  reset_stubs
  queue '200:{"notes":""}' "200:{}"

  set_notes "$VER" "$notes"

  want="$(printf '%s\n' "GET $REL" "PUT $REL")"
  calls="$(cut -d' ' -f1-2 "$LOG")"
  assert_eq "$want" "$calls"

  want="$(<"$notes")"
  body="$(sed -n 2p "$LOG" | cut -d' ' -f3-)"
  sent="$(jq -r .notes <<<"$body")"
  assert_eq "$want" "$sent"
}

test_set_notes_skips_when_present() {
  local notes="$SCRATCH/notes.md"
  printf 'generated\n' >"$notes"
  reset_stubs
  queue '200:{"notes":"hand-written"}'

  set_notes "$VER" "$notes" 2>/dev/null

  assert_no_match '^PUT' "$LOG"
}

test_set_notes_empty_file() {
  local notes="$SCRATCH/empty.md"
  : >"$notes"
  reset_stubs

  assert_fails set_notes "$VER" "$notes"
  assert_out "" cat "$LOG"
}

run_tests() {
  local fail=0 t rc

  while IFS= read -r t; do
    # set -e is ignored inside an `if` condition, so capture the status outside one
    set +e
    (
      set -e
      "$t" </dev/null
    )
    rc=$?
    set -e

    if ((rc == 0)); then
      printf 'PASS %s\n' "$t"
    else
      printf 'FAIL %s\n' "$t"
      fail=1
    fi
  done < <(declare -F | awk '$3 ~ /^test_/ {print $3}')

  return "$fail"
}

run_tests
