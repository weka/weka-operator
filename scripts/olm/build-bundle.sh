#!/usr/bin/env bash
# Renders the Helm chart with the OLM values profile and turns it into an OLM bundle in ./bundle.
# Inputs (env): OPERATOR_SDK BUNDLE_VERSION IMAGE_REPO IMAGE_TAG PACKAGE CHANNELS DEFAULT_CHANNEL
#               OCP_VERSIONS OPERATOR_SDK_VERSION [PIN_DIGESTS=1] [EXTRA_SERVICE_ACCOUNTS]
#               [HELM_ARGS] extra helm template arguments (word-split), e.g. "--set imagePullSecret=weka-dev-pull"
set -euo pipefail

: "${OPERATOR_SDK:?}" "${OPERATOR_SDK_VERSION:?}" "${BUNDLE_VERSION:?}" "${IMAGE_REPO:?}" "${IMAGE_TAG:?}"
PACKAGE=${PACKAGE:-weka-operator}
CHANNELS=${CHANNELS:-stable}
DEFAULT_CHANNEL=${DEFAULT_CHANNEL:-stable}
OCP_VERSIONS=${OCP_VERSIONS:-v4.14}
PIN_DIGESTS=${PIN_DIGESTS:-0}
EXTRA_SERVICE_ACCOUNTS=${EXTRA_SERVICE_ACCOUNTS:-weka-operator-maintenance,csi-wekafs-controller-sa,csi-wekafs-node-sa}

for tool in helm yq; do
  command -v "$tool" >/dev/null || { echo "missing required tool: $tool" >&2; exit 1; }
done

ROOT=$(cd "$(dirname "$0")/../.." && pwd)
cd "$ROOT"

if ! [[ $BUNDLE_VERSION =~ ^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?(\+[0-9A-Za-z.-]+)?$ ]]; then
  echo "BUNDLE_VERSION '$BUNDLE_VERSION' is not semver; set BUNDLE_VERSION explicitly (e.g. 0.0.0-dev.<sha>)" >&2
  exit 1
fi

# These kinds are documented pre-install steps or not shippable in a bundle; the values profile must not render them.
UNSUPPORTED_KINDS='["SecurityContextConstraints","MachineConfig","MachineConfigPool","PodMonitor","Namespace"]'

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

helm template weka-operator charts/weka-operator --include-crds \
  -f charts/weka-operator/values-olm.yaml \
  --set "image.repository=$IMAGE_REPO,image.tag=$IMAGE_TAG" ${HELM_ARGS:-} |
  yq 'select(. != null)' >"$work/manifests.yaml"

unsupported=$(yq "select(.kind as \$k | $UNSUPPORTED_KINDS | contains([\$k])) | .kind + \"/\" + .metadata.name" "$work/manifests.yaml")
if [[ -n $unsupported ]]; then
  echo "chart rendered kinds an OLM bundle cannot carry; gate them off in values-olm.yaml:" >&2
  echo "$unsupported" >&2
  exit 1
fi

# Every container image of the operator Deployment, plus manager env values that are image references (a name containing
# IMAGE and a value with a tag or digest), become relatedImages; disconnected mirroring copies only listed images.
deployment='select(.kind == "Deployment" and .metadata.labels."control-plane" == "controller-manager") | .spec.template.spec'
manager="$deployment | .containers[] | select(.name == \"manager\")"
image_ref='^[^ /]+/[^ ]+(:[^ /:]+|@sha256:[0-9a-f]+)$'
list_images() {
  IMAGE_REF=$image_ref yq "[$deployment | (.containers[], (.initContainers // [])[]) | .image]
    + [$manager | .env[] | select(.name | test(\"IMAGE\")) | .value | select(. != null and test(strenv(IMAGE_REF)))]
    | .[]" "$work/manifests.yaml" | sort -u
}
read_images() {
  images=()
  while IFS= read -r img; do images+=("$img"); done < <(list_images)
}
read_images

if [[ $PIN_DIGESTS == 1 ]]; then
  command -v skopeo >/dev/null || { echo "PIN_DIGESTS=1 requires skopeo" >&2; exit 1; }
  for img in "${images[@]}"; do
    [[ $img == *@sha256:* ]] && continue
    # --raw keeps the multi-arch index digest instead of the build host's platform manifest
    digest=$(skopeo inspect --raw "docker://$img" | skopeo manifest-digest /dev/stdin)
    ref=${img%@*}
    [[ ${ref##*/} == *:* ]] && ref=${ref%:*}
    IMG=$img PINNED="$ref@$digest" yq -i \
      "($deployment | (.containers[], (.initContainers // [])[]) | select(.image == strenv(IMG)) | .image) = strenv(PINNED)
       | ($manager | .env[] | select(.value == strenv(IMG)) | .value) = strenv(PINNED)" \
      "$work/manifests.yaml"
  done
  read_images
fi

# Red Hat's disconnected guideline: operand images reach the operator as RELATED_IMAGE_* env vars, which
# internal/config reads before the plain names. operator-sdk also lists these in relatedImages, under readable names.
IMAGE_REF=$image_ref yq -i "($manager | .env[] | select(.name | test(\"IMAGE\")) | select(.value != null and (.value | test(strenv(IMAGE_REF)))) | .name) |= \"RELATED_IMAGE_\" + ." \
  "$work/manifests.yaml"

manager_image=$(yq "$manager | .image" "$work/manifests.yaml")

rm -rf bundle
# Namespaces are stripped so the console creates examples in the namespace the user is in.
EXAMPLES=$(yq ea -o=json -I=0 '[.] | del(.[].metadata.namespace)' \
  doc/examples/clusters/minimal.yaml doc/examples/clients/basic.yaml \
  doc/examples/drive-operations/sign-drives-policy.yaml \
  doc/examples/drive-operations/sign-drives-manual.yaml doc/examples/containers/drivers-dist.yaml)

# operator-sdk only reads manifests from a pipe, not from a redirected file.
cat "$work/manifests.yaml" | "$OPERATOR_SDK" generate bundle -q --overwrite \
  --version "$BUNDLE_VERSION" --package "$PACKAGE" \
  --channels "$CHANNELS" --default-channel "$DEFAULT_CHANNEL" \
  --extra-service-accounts "$EXTRA_SERVICE_ACCOUNTS" \
  2> >(grep -v "should have an example annotation" >&2)

csv=bundle/manifests/$PACKAGE.clusterserviceversion.yaml
IMAGES=$(printf '%s\n' "${images[@]}") IMG=$manager_image yq -i '
  .spec.relatedImages += (strenv(IMAGES) | split("\n") | to_entries | map({"name": "image-" + (.key | tostring), "image": .value}))
  | .spec.relatedImages |= unique_by(.image)
  | .metadata.annotations.containerImage = strenv(IMG)' "$csv"
# Disconnected mirroring (oc-mirror, ImageDigestMirrorSet) resolves images by digest, so only a digest-pinned bundle may claim it.
DISCONNECTED=$([[ $PIN_DIGESTS == 1 ]] && echo true || echo false) \
  yq -i '.metadata.annotations."features.operators.openshift.io/disconnected" = strenv(DISCONNECTED)' "$csv"
ICON=$(base64 <config/manifests/weka-operator-icon.svg | tr -d '\n') \
  yq -i '.spec.icon = [{"base64data": strenv(ICON), "mediatype": "image/svg+xml"}]' "$csv"

# operator-sdk drops webhookdefinitions because the chart renders no ValidatingWebhookConfiguration;
# they are generated from the operator's own VWC definition instead.
WEBHOOKS=$(go run ./cmd/olm-webhookdefs) \
  yq -i '.spec.webhookdefinitions = env(WEBHOOKS)' "$csv"

# alm-examples is only known after generation: operator-sdk rebuilds it from config/samples.
EXAMPLES=$EXAMPLES yq -i '.metadata.annotations."alm-examples" = strenv(EXAMPLES)' "$csv"

# generate bundle only emits ServiceAccounts that have RBAC bindings; runtime-created workloads need the rest.
used=$(yq '[.spec.install.spec.permissions[].serviceAccountName, .spec.install.spec.clusterPermissions[].serviceAccountName] | unique | .[]' "$csv")
USED=$used yq -s '"bundle/manifests/" + .metadata.name + "_v1_serviceaccount"' '
  select(.kind == "ServiceAccount") | .metadata.name as $n
  | select(([strenv(USED) | split("\n")[]] | contains([$n])) | not)
  | del(.metadata.namespace)' "$work/manifests.yaml"
# yq -s always appends .yml
for f in bundle/manifests/*_v1_serviceaccount.yml; do
  [[ -e $f ]] && mv "$f" "${f%.yml}.yaml"
done

# operator-sdk emits neither the OpenShift version range nor the scorecard config.
mkdir -p bundle/tests/scorecard
cp config/scorecard/config.yaml bundle/tests/scorecard/config.yaml
IMG_TAG=$OPERATOR_SDK_VERSION yq -i '.stages[].tests[].image |= sub(":[^:]*$", ":" + strenv(IMG_TAG))' bundle/tests/scorecard/config.yaml
OCP_VERSIONS=$OCP_VERSIONS yq -i '
  .annotations."com.redhat.openshift.versions" = strenv(OCP_VERSIONS)
  | .annotations."operators.operatorframework.io.test.mediatype.v1" = "scorecard+v1"
  | .annotations."operators.operatorframework.io.test.config.v1" = "tests/scorecard/"' bundle/metadata/annotations.yaml
cat >>bundle.Dockerfile <<EOF

LABEL com.redhat.openshift.versions="$OCP_VERSIONS"
LABEL operators.operatorframework.io.test.mediatype.v1=scorecard+v1
LABEL operators.operatorframework.io.test.config.v1=tests/scorecard/
COPY bundle/tests/scorecard /tests/scorecard/
EOF

"$OPERATOR_SDK" bundle validate ./bundle --select-optional suite=operatorframework
