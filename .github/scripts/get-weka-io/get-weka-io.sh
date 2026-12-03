#!/usr/bin/env bash
# Used by offline-package.yaml and release-notes.yaml. Manages one operator release on get.weka.io
# (API /dist/v1/operator/<VERSION>, account role operator_manager):
#   ensure-release VERSION                  - creates the draft release if it is missing, then
#                                             prints has_notes=, package_exists= and
#                                             package_sha256= lines for $GITHUB_OUTPUT.
#   upload-package VERSION FILE [--replace] - uploads FILE as the release's offline package (the
#                                             release itself stays a draft): gets a presigned S3
#                                             URL for FILE's sha256, PUTs the file, then polls
#                                             every 10 s (up to 10 min) until get.weka.io reports
#                                             that sha256. Does nothing when a package exists;
#                                             --replace deletes it first, so the download is gone
#                                             until the upload finishes.
#   set-notes VERSION FILE                  - writes FILE (Markdown) as the release notes, only
#                                             when the release has none. Checked right before the
#                                             write, so notes a person added meanwhile are kept.
# Env: GET_WEKA_IO_TOKEN (sent to curl on stdin, never in argv or logs); optional GET_WEKA_IO_URL
# (default https://get.weka.io; the dev and rnd hosts for testing).
set -euo pipefail

readonly USAGE="usage: get-weka-io.sh ensure-release VERSION
       | upload-package VERSION FILE [--replace] | set-notes VERSION FILE"
readonly DEFAULT_URL=https://get.weka.io
readonly VERSION_RE='^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$'
readonly POLL_INTERVAL_SECS=10
readonly POLL_TIMEOUT_SECS=600
readonly API_MAX_SECS=60
readonly UPLOAD_MAX_SECS=1800
readonly CURL_RETRIES=3
readonly EXISTS_JQ='.offline_package.exists // false'
readonly SHA_JQ='.offline_package.sha256 // ""'
readonly HAS_NOTES_JQ='(.notes // "") != ""'

check_version() {
  local version="$1"

  if [[ ! "$version" =~ $VERSION_RE ]]; then
    printf 'invalid version %q: expected X.Y.Z or X.Y.Z-suffix without a leading v\n' \
      "$version" >&2
    return 1
  fi
}

# checksum_header SHA256_HEX: the x-amz-checksum-sha256 value S3 expects (base64 of the raw bytes).
checksum_header() {
  printf '%s' "$1" | xxd -r -p | base64
}

# sha256_file FILE: hex digest; sha256sum on Linux, shasum on macOS.
sha256_file() {
  if command -v sha256sum >/dev/null; then
    sha256sum "$1" | cut -d' ' -f1
  else
    shasum -a 256 "$1" | cut -d' ' -f1
  fi
}

release_path() {
  printf '/dist/v1/operator/%s' "$1"
}

# gw_request METHOD PATH OUT_FILE [DATA_FILE]: one API call; prints the HTTP status and leaves the
# body in OUT_FILE. Basic auth with the token as the user and an empty password; the token goes
# to curl on stdin (-K -) so it never shows up in argv.
gw_request() {
  local method="$1" path="$2" out="$3" data="${4:-}"
  local url="${GET_WEKA_IO_URL:-$DEFAULT_URL}$path"

  if [[ -z "${GET_WEKA_IO_TOKEN:-}" ]]; then
    printf 'GET_WEKA_IO_TOKEN is not set\n' >&2
    return 1
  fi

  # Retries cover dropped connections and 5xx; without --fail a 4xx (404, 409) is returned as is.
  local args=(-sS -K - --retry "$CURL_RETRIES" --retry-all-errors --max-time "$API_MAX_SECS"
    -X "$method" -o "$out" -w '%{http_code}')
  if [[ -n "$data" ]]; then
    args+=(-H 'Content-Type: application/json' --data-binary "@$data")
  fi

  printf 'user = "%s:"\n' "$GET_WEKA_IO_TOKEN" | curl "${args[@]}" "$url"
}

report_failure() {
  local what="$1" status="$2" body_file="$3" body
  body="$(<"$body_file")"

  printf '%s: HTTP %s: %s\n' "$what" "$status" "$body" >&2
}

# gw_call METHOD PATH [DATA_FILE]: response body to stdout; fails on a non-2xx status.
gw_call() {
  local method="$1" path="$2" data="${3:-}"
  local out="$WORK/response" status

  if ! status="$(gw_request "$method" "$path" "$out" ${data:+"$data"})"; then
    return 1
  fi

  if [[ ! "$status" =~ ^2 ]]; then
    report_failure "$method $path" "$status" "$out"
    return 1
  fi

  cat "$out"
}

# s3_put URL FILE SHA256_HEX: uploads FILE to the presigned URL; S3 rejects it if the checksum
# header does not match the bytes.
s3_put() {
  local url="$1" file="$2" sha="$3" checksum
  checksum="$(checksum_header "$sha")"

  curl --fail-with-body -sS --retry "$CURL_RETRIES" --max-time "$UPLOAD_MAX_SECS" \
    -X PUT --upload-file "$file" -H "x-amz-checksum-sha256: $checksum" "$url"
}

# Prints the POST status; the response body is left in $WORK/create.out.
post_release() {
  local version="$1" body="$WORK/create.json"
  jq -nc --arg id "$version" '{id: $id}' >"$body"

  gw_request POST /dist/v1/operator "$WORK/create.out" "$body"
}

# release_json VERSION: prints the release JSON, creating the release first if it does not exist.
release_json() {
  local version="$1" path status post_status=""
  local out="$WORK/release"
  path="$(release_path "$version")"

  if ! status="$(gw_request GET "$path" "$out")"; then
    return 1
  fi

  if [[ "$status" == 404 ]]; then
    # Both CI jobs may create it at once; the losing POST fails, the GET after it finds the release.
    if ! post_status="$(post_release "$version")"; then
      return 1
    fi

    if ! status="$(gw_request GET "$path" "$out")"; then
      return 1
    fi
  fi

  if [[ "$status" == 200 ]]; then
    cat "$out"
  elif [[ -n "$post_status" && ! "$post_status" =~ ^2 ]]; then
    report_failure "creating release $version failed" "$post_status" "$WORK/create.out"
    return 1
  else
    report_failure "GET $path" "$status" "$out"
    return 1
  fi
}

# ensure_release VERSION: the ensure-release command (see the header).
ensure_release() {
  local json has_notes exists sha

  if ! json="$(release_json "$1")"; then
    return 1
  fi

  has_notes="$(jq -r "$HAS_NOTES_JQ" <<<"$json")"
  printf 'has_notes=%s\n' "$has_notes"

  exists="$(jq -r "$EXISTS_JQ" <<<"$json")"
  if [[ "$exists" != true ]]; then
    printf 'package_exists=false\n'
    return 0
  fi

  sha="$(jq -r "$SHA_JQ" <<<"$json")"
  printf 'package_exists=true\npackage_sha256=%s\n' "$sha"
}

# set_notes VERSION FILE: the set-notes command. Reads the release itself instead of trusting an
# earlier ensure-release, so notes written since then are never overwritten.
set_notes() {
  local version="$1" file="$2"
  local path json has_notes body="$WORK/notes.json"
  path="$(release_path "$version")"

  if [[ ! -s "$file" ]]; then
    printf 'notes file %s is missing or empty\n' "$file" >&2
    return 1
  fi

  if ! json="$(gw_call GET "$path")"; then
    return 1
  fi

  has_notes="$(jq -r "$HAS_NOTES_JQ" <<<"$json")"
  if [[ "$has_notes" == true ]]; then
    printf 'release %s already has notes; not overwriting\n' "$version" >&2
    return 0
  fi

  jq -cRs '{notes: .}' <"$file" >"$body"
  gw_call PUT "$path" "$body" >/dev/null
}

# wait_for_package VERSION SHA256_HEX: get.weka.io processes the upload asynchronously; returns
# once the release shows a package with this sha256, fails on an API error or after the timeout.
wait_for_package() {
  local version="$1" sha="$2"
  local path body exists got deadline=$((SECONDS + POLL_TIMEOUT_SECS))
  path="$(release_path "$version")"

  # Wall-clock deadline: with curl retries one poll can take minutes, not just the sleep.
  while ((SECONDS < deadline)); do
    if ! body="$(gw_call GET "$path")"; then
      return 1
    fi

    exists="$(jq -r "$EXISTS_JQ" <<<"$body")"
    got="$(jq -r "$SHA_JQ" <<<"$body")"
    if [[ "$exists" == true && "$got" == "$sha" ]]; then
      return 0
    fi

    sleep "$POLL_INTERVAL_SECS"
  done

  printf 'timed out after %ss waiting for the offline package of %s on get.weka.io\n' \
    "$POLL_TIMEOUT_SECS" "$version" >&2
  return 1
}

# upload_package VERSION FILE [--replace]: the upload-package command (see the header). The file
# is hashed before anything is deleted, and the old package must be deleted before an upload link
# is issued.
upload_package() {
  local version="$1" file="$2" replace="${3:-}"
  local path json exists existing sha link
  path="$(release_path "$version")"

  if ! json="$(release_json "$version")"; then
    return 1
  fi

  exists="$(jq -r "$EXISTS_JQ" <<<"$json")"
  if [[ "$exists" == true && "$replace" != --replace ]]; then
    existing="$(jq -r "$SHA_JQ" <<<"$json")"
    printf 'package already on get.weka.io, sha256 %s; run with replace to rebuild\n' \
      "$existing" >&2
    return 0
  fi

  if ! sha="$(sha256_file "$file")"; then
    return 1
  fi

  if [[ "$exists" == true ]] && ! gw_call DELETE "$path/offline-package" >/dev/null; then
    return 1
  fi

  if ! link="$(gw_call GET "$path/offline-package/upload-link?sha256=$sha")"; then
    return 1
  fi

  if ! s3_put "$link" "$file" "$sha"; then
    return 1
  fi

  wait_for_package "$version" "$sha"
}

is_upload_args() {
  case $# in
    2) return 0 ;;
    3) [[ "$3" == --replace ]] ;;
    *) return 1 ;;
  esac
}

main() {
  local cmd="${1:-}"
  WORK="$(mktemp -d)"
  trap 'rm -rf "$WORK"' EXIT

  if [[ "$cmd" == ensure-release ]] && (($# == 2)); then
    local version="$2"
    check_version "$version"
    ensure_release "$version"
  elif [[ "$cmd" == upload-package ]] && is_upload_args "${@:2}"; then
    local version="$2" package_file="$3" replace="${4:-}"
    check_version "$version"
    upload_package "$version" "$package_file" "$replace"
  elif [[ "$cmd" == set-notes ]] && (($# == 3)); then
    local version="$2" notes_file="$3"
    check_version "$version"
    set_notes "$version" "$notes_file"
  else
    printf '%s\n' "$USAGE" >&2
    return 1
  fi
}

if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then main "$@"; fi
