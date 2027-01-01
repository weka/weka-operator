#!/usr/bin/env bash
# Used by offline-package.yaml (build: stable releases from release/v1, or a manual run) and
# offline-package-check.yaml (check: PRs that touch the chart or these scripts). The air-gapped
# install package of one operator release:
#   build VERSION OUT_DIR - pulls chart v<VERSION> from quay and lists every image its values.yaml
#                           references. Runs the image check (below), then copies the images into
#                           an OCI layout, keeping linux/amd64 and linux/arm64 (whichever each
#                           image has). Writes OUT_DIR/weka-operator-offline-<VERSION>.tar.gz
#                           (must stay under 5 GB) with the images, the chart, values-offline.yaml
#                           (image registries replaced by __REGISTRY__), images.txt, README.md and
#                           SHA256SUMS. Prints file= and sha256= for $GITHUB_OUTPUT; progress goes
#                           to stderr.
#   check CHART_DIR       - the image check alone, network-free. Rule: every image must come from a
#                           values.yaml value written as <registry host>/<path>:<tag>, the only
#                           way the package can point it at the customer's registry. Renders
#                           CHART_DIR with values-offline.yaml applied and fails, with a fix per
#                           image, for any image that is still not served from the package.
# Env (build): optional SKOPEO_IMAGE runs skopeo in that container (CI pins one; the runner's apt
# skopeo is too old); AUTH_FILE is its registry login, default ~/.docker/config.json.
# Needs helm, yq, jq, and skopeo or docker.
# shellcheck disable=SC2016  # $names inside single-quoted jq programs are jq variables
set -euo pipefail

readonly USAGE="usage: offline-package.sh build VERSION OUT_DIR | check CHART_DIR"
readonly CHART_REF=oci://quay.io/weka.io/helm/weka-operator
readonly MAX_PACKAGE_BYTES=5000000000
readonly REGISTRY_PLACEHOLDER=__REGISTRY__
readonly VERSION_RE='^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$'
readonly IMAGE_HOST_RE='^[A-Za-z0-9-]+(\.[A-Za-z0-9-]+)+(:[0-9]+)?/'
readonly IMAGE_TAG_RE=':[^/:@\s]+$'
# No `@` in the path: digest pins are not packaged (trimming platforms changes the digest),
# so they stay external and check_no_leaks reports them.
readonly IMAGE_RE="${IMAGE_HOST_RE}[^@\\s]+${IMAGE_TAG_RE}"
readonly EXTERNAL_ALLOWLIST='quay.io/openshift-release-dev/ocp-v4.0-art-dev'
readonly PACKAGE_HOST=registry.invalid
readonly HOSTED_HOST_RE='[A-Za-z0-9][A-Za-z0-9-]*(?:\.[A-Za-z0-9-]+)+(?::[0-9]+)?'
readonly HOSTED_TAG_RE=':[A-Za-z0-9._-]+|@sha256:[0-9a-f]{64}'
readonly HOSTED_REF_RE="(?<![A-Za-z0-9._/])($HOSTED_HOST_RE/[A-Za-z0-9._/-]+(?:$HOSTED_TAG_RE))"

# Output: only the image values, with the registry host replaced, e.g.
#   {"kubeProxyImage": "__REGISTRY__/brancz/kube-rbac-proxy:v0.21.0",
#    "image": {"repository": "__REGISTRY__/weka.io/weka-operator"}}
# The operator and COSI driver repositories have no tag in values.yaml, so they are added by path.
readonly VALUES_OFFLINE_JQ='
. as $d
| reduce (paths(type == "string" and test($re)),
    (["image", "repository"], ["cosi", "image", "repository"]
      | select(. as $p | $d | getpath($p) | type == "string"))) as $p
    ({}; setpath($p; $d | getpath($p) | sub("^[^/]+"; $placeholder)))
'

# Output: "linux/amd64,linux/arm64", only the arches the index has, or "" for neither.
readonly PLATFORMS_JQ='
[.manifests[].platform | select(.os == "linux") | .architecture] as $have
| ["amd64", "arm64"]
| map(select(. as $arch | $have | index($arch)) | "linux/" + .)
| join(",")
'

# Input: the rendered chart as a stream of JSON documents (run with jq -n).
# Output: one image reference per line that the package does not serve, e.g.
#   busybox:1.36
#   quay.io/x/y:1
# Images without a registry host (busybox:1.36) are only detected in `image:` fields and
# `*IMAGE*` env vars; elsewhere they look the same as host:port values (127.0.0.1:8080).
readonly LEAKS_JQ='
def served: startswith($package_host + "/") or . == $allowlist;
def has_text(re): type == "string" and test(re);
def image_env: select((.name | has_text("IMAGE")) and (.value | has_text("[/:]")));

[
  inputs
  | (.. | objects | .image? | select(type == "string" and . != "")),
    (.. | objects | select(has("name") and has("value")) | image_env | .value),
    (.. | strings | scan($hosted_re) | .[0])
]
| map(select(served | not))
| unique
| .[]
'

check_version() {
  local version="$1"

  if [[ ! "$version" =~ $VERSION_RE ]]; then
    printf 'invalid version %q: expected X.Y.Z or X.Y.Z-suffix without a leading v\n' \
      "$version" >&2
    return 1
  fi
}

# image_refs VALUES_FILE VERSION: every image the chart uses, once: the operator image
# and the COSI driver image (image.repository / cosi.image.repository + v<VERSION>; their tags are
# empty in values.yaml) and every value shaped like
# <registry host>/<path>:<tag>.
image_refs() {
  local values_file="$1" version="$2" repo cosi_repo
  repo="$(yq '.image.repository' "$values_file")"
  cosi_repo="$(yq '.cosi.image.repository // ""' "$values_file")"

  {
    printf '%s:v%s\n' "$repo" "$version"
    [[ -z "$cosi_repo" ]] || printf '%s:v%s\n' "$cosi_repo" "$version"
    yq -o=json '.' "$values_file" \
      | jq -r --arg re "$IMAGE_RE" '.. | select(type == "string" and test($re))'
  } | awk '!seen[$0]++'
}

# target_path REF: REF without its registry host, the path the image gets in the customer's
# registry.
target_path() {
  printf '%s\n' "${1#*/}"
}

# images_txt VALUES_FILE VERSION: "SOURCE TARGET" per image, the images.txt that the README push
# loop reads.
images_txt() {
  local refs ref target

  if ! refs="$(image_refs "$@")"; then
    return 1
  fi

  while IFS= read -r ref; do
    target="$(target_path "$ref")"
    printf '%s %s\n' "$ref" "$target"
  done <<<"$refs"
}

# values_offline VALUES_FILE: values-offline.yaml, only the image values, each with its registry
# host replaced by __REGISTRY__ (the customer substitutes their registry).
values_offline() {
  local values_file="$1"

  yq -o=json '.' "$values_file" \
    | jq --arg re "$IMAGE_RE" --arg placeholder "$REGISTRY_PLACEHOLDER" "$VALUES_OFFLINE_JQ" \
    | yq -P '.'
}

# select_platforms RAW_MANIFEST_FILE: the --multi-arch list for one image, the linux/amd64 and
# linux/arm64 entries its index has. Empty for a single-arch manifest; fails if the index has
# neither.
select_platforms() {
  local raw_file="$1" platforms

  if ! jq -e 'has("manifests")' "$raw_file" >/dev/null; then
    return 0
  fi

  platforms="$(jq -r "$PLATFORMS_JQ" "$raw_file")"

  if [[ -z "$platforms" ]]; then
    printf '%s: no linux/amd64 or linux/arm64 manifest\n' "$raw_file" >&2
    return 1
  fi

  printf '%s\n' "$platforms"
}

# find_leaks RENDERED_FILE: images the rendered chart would pull from outside the package (rules
# in LEAKS_JQ), one per line.
find_leaks() {
  local rendered_file="$1"

  yq -o=json '.' "$rendered_file" \
    | jq -n -r --arg package_host "$PACKAGE_HOST" --arg allowlist "$EXTERNAL_ALLOWLIST" \
      --arg hosted_re "$HOSTED_REF_RE" "$LEAKS_JQ"
}

# is_image_ref REF: true if REF has the shape image_refs packages.
is_image_ref() {
  jq -en --arg ref "$1" --arg re "$IMAGE_RE" '$ref | test($re)' >/dev/null
}

# has_registry_host REF: true if REF's first path part is a registry host the way Docker reads it
# (contains . or :, or is localhost); otherwise Docker pulls REF from Docker Hub.
has_registry_host() {
  local ref="$1" first="${1%%/*}"

  if [[ "$first" == "$ref" ]]; then
    return 1
  fi

  [[ "$first" == localhost || "$first" == *[.:]* ]]
}

# docker_hub_form REF: the full Docker Hub reference of a host-less REF (busybox:1.36 →
# docker.io/library/busybox:1.36).
docker_hub_form() {
  local ref="$1"

  if [[ "$ref" == */* ]]; then
    printf 'docker.io/%s\n' "$ref"
  else
    printf 'docker.io/library/%s\n' "$ref"
  fi
}

# leak_hint REF VALUES_FILE: how REF breaks the rule and how to fix the chart, judged by whether
# and how REF appears in values.yaml.
leak_hint() {
  local ref="$1" values_file="$2" full

  if [[ "$ref" == *@sha256:* ]]; then
    printf '    pinned by digest; the offline package trims platforms, which changes the digest\n'
    printf '    fix: pin it by tag: <registry host>/<path>:<tag>\n'
  elif ! grep -qF -- "$ref" "$values_file"; then
    printf "    not set by a value in the chart's values.yaml (hard-coded in a template?)\n"
    printf '    fix: add it to values.yaml as a full reference and use that value in the template\n'
  elif is_image_ref "$ref"; then
    printf "    in the chart's values.yaml, but a template renders it from elsewhere\n"
    printf '    fix: use the values.yaml value in the template instead of a hard-coded default\n'
  elif has_registry_host "$ref"; then
    printf "    in the chart's values.yaml, but not in the <registry host>/<path>:<tag> form\n"
    printf '    fix: write it as <registry host>/<path>:<tag>\n'
  else
    full="$(docker_hub_form "$ref")"
    printf "    in the chart's values.yaml, but without a registry host\n"
    printf '    fix: write the full reference: %s\n' "$full"
  fi
}

# print_leaks LEAKS VALUES_FILE: the report, the rule and then each image with its hint.
print_leaks() {
  local leaks="$1" values_file="$2" ref

  printf 'Every image must come from a values.yaml value written as <registry host>/<path>:<tag>;\n'
  printf "that is how the offline package points it at the customer's registry. These images\n"
  printf "don't, so the air-gapped install would pull them from the internet:\n\n"

  while IFS= read -r ref; do
    printf '  %s\n' "$ref"
    leak_hint "$ref" "$values_file"
    printf '\n'
  done <<<"$leaks"
}

# check_size FILE MAX_BYTES: get.weka.io takes the package in one presigned S3 PUT, which is
# limited to 5 GB.
check_size() {
  local file="$1" max_bytes="$2" size
  size="$(wc -c <"$file")"

  if ((size >= max_bytes)); then
    printf '%s is %d bytes, limit is %d\n' "$file" "$size" "$max_bytes" >&2
    return 1
  fi
}

# skopeo_run ARGS...: skopeo on this machine, or in the $SKOPEO_IMAGE container as the current
# user, with the current directory and the registry login mounted.
skopeo_run() {
  if [[ -z "${SKOPEO_IMAGE:-}" ]]; then
    skopeo "$@"
    return
  fi

  local auth_file="${AUTH_FILE:-$HOME/.docker/config.json}" user
  user="$(id -u):$(id -g)"

  docker run --rm --user "$user" \
    -v "$PWD:$PWD" -w "$PWD" \
    -v "$auth_file:/auth.json:ro" -e REGISTRY_AUTH_FILE=/auth.json \
    "$SKOPEO_IMAGE" "$@"
}

# check_no_leaks CHART VALUES_OFFLINE VALUES_FILE: renders CHART the way the customer installs it,
# with registry.invalid standing in for their registry. Every image the package serves is then
# under registry.invalid/; anything else is reported, with hints from VALUES_FILE.
check_no_leaks() {
  local chart="$1" values_offline="$2" values_file="$3" leaks
  local values_check="$WORK/values-check.yaml" rendered="$WORK/rendered.yaml"
  sed "s|$REGISTRY_PLACEHOLDER|$PACKAGE_HOST|g" "$values_offline" >"$values_check"

  # deployCapacityPlanner is the only default-off value that hides an image from the render.
  helm template weka-operator "$chart" \
    --set deployCapacityPlanner=true \
    -f "$values_check" >"$rendered"

  if ! leaks="$(find_leaks "$rendered")"; then
    return 1
  fi

  if [[ -n "$leaks" ]]; then
    print_leaks "$leaks" "$values_file" >&2
    return 1
  fi
}

# copy_image REF LAYOUT PLATFORMS: copies REF into the OCI layout under its source name, trimmed to
# PLATFORMS when it is multi-arch.
copy_image() {
  local ref="$1" layout="$2" platforms="$3"
  local src="docker://$ref" dst="oci:$layout:$ref"

  # An oci: layout cannot store signatures; skopeo fails on signed sources such as Red Hat images.
  if [[ -n "$platforms" ]]; then
    skopeo_run copy --remove-signatures --multi-arch "$platforms" --strip-removed-platforms "$src" "$dst" >&2
  else
    skopeo_run copy --remove-signatures "$src" "$dst" >&2
  fi
}

# copy_images IMAGES_TXT LAYOUT: copies every image in images.txt, reading each one's index first
# to pick its platforms. Runs from $WORK: in CI skopeo is a container that only sees the current
# directory.
copy_images() {
  local images_txt="$1" layout="$2" ref platforms
  local raw="$WORK/raw.json"

  while read -r ref _; do
    printf 'copying %s\n' "$ref" >&2
    skopeo_run inspect --raw "docker://$ref" >"$raw"
    platforms="$(select_platforms "$raw")"
    copy_image "$ref" "$layout" "$platforms"
  done <"$images_txt"
}

# Paths are relative to the package folder, so `sha256sum -c SHA256SUMS` works from inside it.
write_checksums() {
  local pkg="$1" out="$2"

  (
    cd "$pkg"
    find . -type f \
      | sed 's|^\./||' \
      | LC_ALL=C sort \
      | xargs sha256sum >"$out"
  )
}

# build VERSION OUT_DIR: the build command (see the header). The work dir is inside OUT_DIR, so the
# finished archive is moved into place with a rename and a failed build leaves no partial file.
build() {
  local version="$1" out_dir="$2"
  check_version "$version"

  mkdir -p "$out_dir"
  out_dir="$(cd "$out_dir" && pwd)"
  WORK="$(mktemp -d "$out_dir/.work.XXXXXX")"
  trap 'rm -rf "$WORK"' EXIT

  local name="weka-operator-offline-$version" script_dir
  local pkg="$WORK/$name"
  local chart="$WORK/weka-operator-v$version.tgz"
  local values="$WORK/weka-operator/values.yaml"
  script_dir="$(dirname "${BASH_SOURCE[0]}")"
  mkdir -p "$pkg/images"

  helm pull "$CHART_REF" --version "v$version" --destination "$WORK" >/dev/null
  tar -xzf "$chart" -C "$WORK" weka-operator/values.yaml

  images_txt "$values" "$version" >"$pkg/images.txt"
  values_offline "$values" >"$pkg/values-offline.yaml"
  check_no_leaks "$chart" "$pkg/values-offline.yaml" "$values"

  (
    cd "$WORK"
    copy_images "$pkg/images.txt" "$name/images"
  )

  sed "s|@VERSION@|$version|g" "$script_dir/README.md.tmpl" >"$pkg/README.md"
  cp "$chart" "$pkg/"
  write_checksums "$pkg" "$WORK/SHA256SUMS"
  mv "$WORK/SHA256SUMS" "$pkg/SHA256SUMS"

  local file="$out_dir/$name.tar.gz" archive="$WORK/$name.tar.gz" sha
  COPYFILE_DISABLE=1 tar -czf "$archive" -C "$WORK" "$name"
  check_size "$archive" "$MAX_PACKAGE_BYTES"
  mv "$archive" "$file"

  sha="$(sha256sum "$file" | awk '{print $1}')"
  printf 'file=%s\nsha256=%s\n' "$file" "$sha"
}

# check CHART_DIR: the check command (see the header); the same image check build runs.
check() {
  local chart_dir="$1"

  WORK="$(mktemp -d)"
  trap 'rm -rf "$WORK"' EXIT

  values_offline "$chart_dir/values.yaml" >"$WORK/values-offline.yaml"
  check_no_leaks "$chart_dir" "$WORK/values-offline.yaml" "$chart_dir/values.yaml"
}

main() {
  local cmd="${1:-}"

  if [[ "$cmd" == build ]] && (($# == 3)); then
    local version="$2" out_dir="$3"
    build "$version" "$out_dir"
  elif [[ "$cmd" == check ]] && (($# == 2)); then
    local chart_dir="$2"
    check "$chart_dir"
  else
    printf '%s\n' "$USAGE" >&2
    return 1
  fi
}

if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then main "$@"; fi
