#!/usr/bin/env bash
# Used by offline-package-check.yaml (PRs) and offline-package.yaml (before a build). Unit tests for
# offline-package.sh: sources it and runs every test_* function in a subshell against the fixtures
# in testdata/ (values.yaml, image indexes, rendered charts). No network, no skopeo.
# Prints PASS/FAIL per test; exits non-zero if any fails.
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
readonly HERE
readonly TD="$HERE/testdata"
# shellcheck source-path=SCRIPTDIR source=offline-package.sh
source "$HERE/offline-package.sh"

SCRATCH="$(mktemp -d)"
readonly SCRATCH
trap 'rm -rf "$SCRATCH"' EXIT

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

test_check_version() {
  check_version 1.17.3
  check_version 1.17.3-dev.4
  assert_fails check_version v1.17.3
  assert_fails check_version ""
}

test_image_refs() {
  local want
  want="$(printf '%s\n' \
    quay.io/weka.io/weka-operator:v1.17.3 \
    quay.io/weka.io/weka-cosi:v1.17.3 \
    quay.io/brancz/kube-rbac-proxy:v0.21.0 \
    quay.io/weka.io/weka-drivers-build-images:builder-nixos-gcc15-v2 \
    registry.k8s.io/sig-storage/csi-provisioner:v5.3.0 \
    quay.io/weka.io/busybox:1.37.0)"

  assert_out "$want" image_refs "$TD/values.yaml" 1.17.3
}

test_image_refs_dedup() {
  local n
  n="$(image_refs "$TD/values.yaml" 1.17.3 | grep -cFx quay.io/weka.io/busybox:1.37.0)"

  assert_eq 1 "$n"
}

test_target_path() {
  local ref=registry.k8s.io/sig-storage/csi-provisioner:v5.3.0

  assert_out sig-storage/csi-provisioner:v5.3.0 target_path "$ref"
  assert_out a/b:1 target_path localhost:5000/a/b:1
}

test_images_txt() {
  local want="quay.io/weka.io/weka-operator:v1.17.3 weka.io/weka-operator:v1.17.3"
  local lines first
  lines="$(images_txt "$TD/values.yaml" 1.17.3)"
  first="${lines%%$'\n'*}"

  assert_eq "$want" "$first"
}

test_values_offline() {
  local out="$SCRATCH/values-offline.yaml"
  local builder=__REGISTRY__/weka.io/weka-drivers-build-images:builder-nixos-gcc15-v2
  values_offline "$TD/values.yaml" >"$out"

  assert_out __REGISTRY__/weka.io/weka-operator yq '.image.repository' "$out"
  assert_out __REGISTRY__/weka.io/weka-cosi yq '.cosi.image.repository' "$out"
  assert_out "$builder" yq '.builderImages.nixos.gcc15' "$out"
  assert_out null yq '.ocpCompatibility' "$out"
  assert_out null yq '.note' "$out"
  assert_out null yq '.image.tag' "$out"
  assert_out null yq '.digested' "$out"
}

test_select_platforms() {
  assert_out linux/amd64,linux/arm64 select_platforms "$TD/index-multi.json"
  assert_out linux/amd64 select_platforms "$TD/index-amd64.json"
  assert_out "" select_platforms "$TD/manifest-single.json"
}

test_select_platforms_none() {
  assert_fails select_platforms "$TD/index-s390x.json"
}

test_find_leaks_ok() {
  assert_out "" find_leaks "$TD/rendered-ok.yaml"
}

test_find_leaks_flags_unserved() {
  local digest want
  digest="$(yq '.digested' "$TD/values.yaml")"
  want="$(printf '%s\n' \
    busybox:1.36 \
    "$digest" \
    ghcr.io/a/b:1 \
    mcr.microsoft.com/x:1 \
    quay.io/weka.io/other:1 \
    quay.io/x/y:1 \
    registry.redhat.io/ubi9/ubi-minimal:9.4)"

  assert_out "$want" find_leaks "$TD/rendered-leak.yaml"
}

test_leak_hint_digest() {
  local out ref
  ref="$(yq '.digested' "$TD/values.yaml")"
  out="$(leak_hint "$ref" "$TD/values.yaml")"

  [[ "$out" == *"pinned by digest"* ]]
}

test_leak_hint_bare_image() {
  local out
  out="$(leak_hint busybox:1.36 "$TD/values.yaml")"

  [[ "$out" == *docker.io/library/busybox:1.36* ]]
}

test_leak_hint_org_image() {
  assert_out docker.io/org/app:2 docker_hub_form org/app:2
}

test_leak_hint_hardcoded() {
  local out
  out="$(leak_hint registry.redhat.io/ubi9/ubi-minimal:9.4 "$TD/values.yaml")"

  [[ "$out" == *hard-coded* ]]
}

test_leak_hint_rendered_elsewhere() {
  local out
  out="$(leak_hint quay.io/weka.io/busybox:1.37.0 "$TD/values.yaml")"

  [[ "$out" == *"renders it from elsewhere"* ]]
}

test_leak_hint_unrecognized() {
  local out
  out="$(leak_hint quay.io/openshift-release-dev/ocp-v4.0-art-dev "$TD/values.yaml")"

  [[ "$out" == *"not in the <registry host>/<path>:<tag> form"* ]]
}

test_print_leaks() {
  local out
  out="$(print_leaks busybox:1.36 "$TD/values.yaml")"

  [[ "$out" == *"  busybox:1.36"* && "$out" == *"Every image must come from a values.yaml value"* ]]
}

test_copy_image_tag() {
  local log="$SCRATCH/skopeo-tag.log" ref=quay.io/a/b:1
  skopeo_run() { printf '%s\n' "$*" >>"$log"; }

  copy_image "$ref" /layout linux/amd64,linux/arm64

  local want="copy --remove-signatures --multi-arch linux/amd64,linux/arm64 --strip-removed-platforms"
  assert_out "$want docker://$ref oci:/layout:$ref" cat "$log"
}

test_check_size() {
  local f="$SCRATCH/ten"
  printf '0123456789' >"$f"

  assert_fails check_size "$f" 10
  check_size "$f" 11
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
