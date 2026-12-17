#!/usr/bin/env bash
# Builds and publishes the operator, bundle and cumulative catalog images to the private dev repo.
# Env (set by `make build-olm-dev`): DEV_REPO VERSION BUNDLE_VERSION OPM OPM_VERSION OLM_DEV_PLATFORMS OLM_DEV_PULL_SECRET
#   [OLM_DEV_FRESH=1]  start a new catalog instead of extending $DEV_REPO:catalog-dev
set -euo pipefail

: "${DEV_REPO:?}" "${VERSION:?}" "${BUNDLE_VERSION:?}" "${OPM:?}" "${OPM_VERSION:?}" "${OLM_DEV_PLATFORMS:?}" "${OLM_DEV_PULL_SECRET:?}"
OLM_DEV_FRESH=${OLM_DEV_FRESH:-0}
CHANNEL=stable
PACKAGE=weka-operator

ROOT=$(cd "$(dirname "$0")/../.." && pwd)
cd "$ROOT"

fail() { echo "error: $*" >&2; exit 1; }

CSV_NAME=$PACKAGE.v$BUNDLE_VERSION
OPERATOR_IMG=$DEV_REPO:$VERSION
BUNDLE_IMG=$DEV_REPO:bundle-$VERSION
CATALOG_IMG=$DEV_REPO:catalog-$VERSION
CATALOG_DEV_IMG=$DEV_REPO:catalog-dev

docker buildx version >/dev/null 2>&1 || fail "docker buildx is not available; install Docker Desktop or the buildx plugin"
for tool in yq helm skopeo; do
  command -v "$tool" >/dev/null || fail "missing '$tool'; install it with: brew install $tool"
done
[[ -x $OPM ]] || fail "opm not found at $OPM; run: make opm"
[[ -f $HOME/.config/containers/policy.json ]] || fail "missing ~/.config/containers/policy.json; create it: mkdir -p ~/.config/containers && echo '{\"default\":[{\"type\":\"insecureAcceptAnything\"}]}' > ~/.config/containers/policy.json"
GH_TOKEN_VALUE=${GITHUB_TOKEN:-$(gh auth token 2>/dev/null || true)}
[[ -n $GH_TOKEN_VALUE ]] || fail "no GitHub token; set GITHUB_TOKEN or run: gh auth login"
grep -qs 'quay.io' "$HOME/.docker/config.json" "$HOME/.config/containers/auth.json" || fail "no quay.io credentials found; run: docker login quay.io"

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

echo "== building operator image $OPERATOR_IMG"
netrc=$work/netrc
(umask 077 && printf 'machine github.com login x-access-token password %s\n' "$GH_TOKEN_VALUE" >"$netrc")
docker buildx build -f image.Dockerfile --target final --platform "$OLM_DEV_PLATFORMS" \
  --secret "id=netrc,src=$netrc" --build-arg VERSION="$VERSION" -t "$OPERATOR_IMG" --push .

echo "== building bundle $BUNDLE_IMG"
make bundle VERSION="$VERSION" BUNDLE_VERSION="$BUNDLE_VERSION" REPO="$DEV_REPO" HELM_ARGS="--set imagePullSecret=$OLM_DEV_PULL_SECRET"
docker buildx build --provenance=false --sbom=false --platform "$OLM_DEV_PLATFORMS" -f bundle.Dockerfile -t "$BUNDLE_IMG" --push .

echo "== building catalog $CATALOG_IMG"
catdir=$work/catalog/$PACKAGE
mkdir -p "$catdir"
index=$catdir/index.yaml

# --raw reads the image index itself; without it skopeo looks for a darwin variant of the multi-arch catalog and fails.
# Only a missing tag starts a new catalog: any other error (auth, network) would otherwise overwrite catalog-dev's history.
extend=0
if [[ $OLM_DEV_FRESH != 1 ]]; then
  if inspect_err=$(skopeo inspect --raw "docker://$CATALOG_DEV_IMG" 2>&1 >/dev/null); then
    extend=1
  elif ! grep -qiE "manifest unknown|not found|name unknown" <<<"$inspect_err"; then
    fail "cannot read $CATALOG_DEV_IMG (set OLM_DEV_FRESH=1 to start a new catalog): $inspect_err"
  fi
fi
if [[ $extend == 1 ]]; then
  echo "extending $CATALOG_DEV_IMG"
  "$OPM" render "$CATALOG_DEV_IMG" -o yaml >"$index"
else
  echo "starting a new catalog"
  "$OPM" init "$PACKAGE" --default-channel="$CHANNEL" -o yaml >"$index"
  printf -- '---\nschema: olm.channel\npackage: %s\nname: %s\nentries: []\n' "$PACKAGE" "$CHANNEL" >>"$index"
fi

channel='select(.schema == "olm.channel" and .name == strenv(CHANNEL))'
export CSV_NAME CHANNEL BUNDLE_IMG
# Re-adding a CSV that is not the head would point it at the head while its successor still replaces it: a cycle.
current_head=$(yq "$channel | (.entries | map(.name) | reverse | .[0]) // \"\"" "$index")
if [[ -n $current_head && $current_head != "$CSV_NAME" ]] && yq -e "$channel | .entries[] | select(.name == strenv(CSV_NAME))" "$index" >/dev/null 2>&1; then
  fail "$CSV_NAME is already in $CATALOG_DEV_IMG and is not its head ($current_head); publish a new VERSION or set OLM_DEV_FRESH=1"
fi
yq -i "select(.schema != \"olm.bundle\" or .name != strenv(CSV_NAME)) | ($channel | .entries) |= map(select(.name != strenv(CSV_NAME)))" "$index"
HEAD=$(yq "$channel | (.entries | map(.name) | reverse | .[0]) // \"\"" "$index")
export HEAD

"$OPM" render bundle -o yaml | yq '.image = strenv(BUNDLE_IMG)' >>"$index"
yq -i "($channel | .entries) += [{\"name\": strenv(CSV_NAME), \"replaces\": strenv(HEAD)} | del(select(.replaces == \"\").replaces)]" "$index"

"$OPM" validate "$work/catalog"
(cd "$work" && "$OPM" generate dockerfile -i "quay.io/operator-framework/opm:$OPM_VERSION" catalog)
# The catalog image runs opm, so every node architecture in the cluster needs a variant.
docker buildx build --provenance=false --sbom=false --platform "$OLM_DEV_PLATFORMS" -f "$work/catalog.Dockerfile" \
  -t "$CATALOG_IMG" -t "$CATALOG_DEV_IMG" --push "$work"

echo
echo "operator: $OPERATOR_IMG"
echo "bundle:   $BUNDLE_IMG"
echo "catalog:  $CATALOG_IMG (also $CATALOG_DEV_IMG)"
echo "channel $CHANNEL entries (name -> replaces):"
yq "$channel | .entries[] | .name + \" -> \" + (.replaces // \"-\")" "$index"
echo
echo "A CatalogSource using $CATALOG_DEV_IMG with spec.updateStrategy.registryPoll.interval picks up new pushes automatically."
