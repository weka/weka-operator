# Offline package: air-gapped install of the operator

Every stable operator release gets an offline package on get.weka.io: one `.tar.gz` holding every
container image the chart uses (linux/amd64 and linux/arm64), the Helm chart, and a values file
that points the chart at the customer's own registry. A customer whose cluster has no internet
access downloads it, pushes the images to a registry inside their network, and installs the chart
from the package.

Part 1 is how CI builds and uploads the package. Part 2 is what the customer gets and does.

## 1. How CI builds and uploads the package

### When it runs

| Trigger | What runs |
|---|---|
| Push to `release/v1` that releases a version | `package.yaml`: `Helm-Release` builds and releases `v<ver>`, then the `Offline-Package` job calls `offline-package.yaml` with that version |
| Manual run of **Offline Package** from `release/v1` | `offline-package.yaml` with a `version` (no `v`, e.g. `1.17.3`) and an optional `replace` |
| PR that touches `charts/weka-operator/**` or the scripts | `offline-package-check.yaml`: script unit tests and the image check on the chart in the PR, no downloads |

Nothing runs for `main` or other release branches, or when `Helm-Release` released nothing.

### Steps of the `Offline-Package` job

| # | Step | Fails or stops when |
|---|---|---|
| 1 | Check that tag `v<ver>` exists on GitHub | the version was not released (or is mistyped). Nothing is created on get.weka.io |
| 2 | Log in to quay.io (read-only robot `QUAY_USERNAME_RO`) for skopeo and Helm | |
| 3 | Unit tests of both scripts | a test fails |
| 4 | `get-weka-io.sh ensure-release <ver>`: create the draft release on get.weka.io if missing | API error |
| 5 | Skip if get.weka.io already has a package (unless `replace`) | stops green with a notice |
| 6 | `offline-package.sh build <ver> <dir>` | see below |
| 7 | `get-weka-io.sh upload-package <ver> <file> [--replace]` | upload or processing fails, or 10 min pass |

The scripts are in `.github/scripts/offline-package/` and `.github/scripts/get-weka-io/`; each has
a header that lists its commands.

### How the build collects the images

1. **Pull the released chart**, not the files in the checkout:
   `helm pull oci://quay.io/weka.io/helm/weka-operator --version v1.17.3`. The checked-in chart has
   version `0.0.0`, and the release sets the version (which is the operator image tag), the image
   repository and the CRDs. A manual run for an older version also gets the right chart this way.
2. **List the images** from that chart's `values.yaml`:
   - the operator image: `image.repository` + `:v<ver>` (its `image.tag` is empty; the chart falls
     back to its version);
   - every value shaped like `<registry host>/<path>:<tag>`, once each.

   Not picked up: values without a tag (the OpenShift toolkit base URL, taint names), commented-out
   examples, and images pinned by digest (see the image check).

   This becomes `images.txt`: the source reference and the path the image gets in the customer's
   registry (the source without its registry host). For 1.17.3, 17 images:

   ```
   quay.io/weka.io/weka-operator:v1.17.3 weka.io/weka-operator:v1.17.3
   quay.io/brancz/kube-rbac-proxy:v0.21.0 brancz/kube-rbac-proxy:v0.21.0
   quay.io/weka.io/weka-drivers-build-images:builder-ubuntu22-v1 weka.io/weka-drivers-build-images:builder-ubuntu22-v1
   docker.io/envoyproxy/envoy:v1.31-latest envoyproxy/envoy:v1.31-latest
   quay.io/weka.io/taskmon:6445ca71…_x86_64 weka.io/taskmon:6445ca71…_x86_64
   docker.io/library/nginx:1.27.3 library/nginx:1.27.3
   registry.k8s.io/sig-storage/csi-provisioner:v5.3.0 sig-storage/csi-provisioner:v5.3.0
   …
   ```
3. **Write `values-offline.yaml`**: only the image values, each with its registry host replaced
   by `__REGISTRY__`:

   ```yaml
   kubeProxyImage: __REGISTRY__/brancz/kube-rbac-proxy:v0.21.0
   envoyImage: __REGISTRY__/envoyproxy/envoy:v1.31-latest
   csi:
     image: __REGISTRY__/weka.io/csi-wekafs:v2.9.7
     provisionerImage: __REGISTRY__/sig-storage/csi-provisioner:v5.3.0
   image:
     repository: __REGISTRY__/weka.io/weka-operator
   ```

### The image check: every image must come from a value

**The rule.** Every image the chart uses must be set by a `values.yaml` value written as a full
reference, `<registry host>/<path>:<tag>`.

**Why.** The customer cannot edit the chart; they install it as is and only supply values. A value
is therefore the only way to make the chart pull an image from the customer's registry: the build
copies the image into the package and rewrites that value in `values-offline.yaml`. An image that
no value controls would still be pulled from the internet, even if the build copied it, because the
chart keeps pointing at the original host.

**The check.** The build renders the chart with `values-offline.yaml`, using the placeholder
registry `registry.invalid`, and looks at every image in the result:

- starts with `registry.invalid/`: a value set it, the build rewrote it, and it is in the package;
- anything else: the chart breaks the rule. The check fails.

The fix is always a chart change; the build cannot make up for it.

**Two chart changes that break the rule:**

1. A value without a registry host. A developer adds to `values.yaml`:

   ```yaml
   helperImage: busybox:1.36
   ```

   Docker reads `busybox:1.36` as an image on Docker Hub, but the build only treats full references
   (`docker.io/…`, `quay.io/…`) as images; `values.yaml` holds many other strings, and guessing by
   shape would mistake them for images. So this value is not rewritten, and the rendered chart still
   says `busybox:1.36`.
2. An image written straight into a template instead of coming from a value:

   ```yaml
   # templates/helper.yaml
   image: registry.redhat.io/ubi9/ubi-minimal:9.4
   ```

   No value controls it, so nothing can point it at the customer's registry.

**What the developer sees.** The check states the rule, then for each image says how it breaks the
rule and what to change:

```
Every image must come from a values.yaml value written as <registry host>/<path>:<tag>;
that is how the offline package points it at the customer's registry. These images
don't, so the air-gapped install would pull them from the internet:

  busybox:1.36
    in the chart's values.yaml, but without a registry host
    fix: write the full reference: docker.io/library/busybox:1.36

  registry.redhat.io/ubi9/ubi-minimal:9.4
    not set by a value in the chart's values.yaml (hard-coded in a template?)
    fix: add it to values.yaml as a full reference and use that value in the template
```

For the first, `helperImage: docker.io/library/busybox:1.36` follows the rule. For the second, the
image moves into `values.yaml` and the template uses the value: `image: {{ .Values.helperImage }}`.

**Where it runs:** on every PR that changes the chart or these scripts
(`offline-package.sh check charts/weka-operator`, about 30 seconds, no downloads), and in the release
build before any image is copied. A chart change that breaks the rule fails its own PR.

**What it cannot catch:**

- *A host-less image outside the usual places.* An image with a registry host (`quay.io/x/y:1`) is
  easy to recognize, so it is checked anywhere in the chart. An image without one (`busybox:1.36`)
  looks exactly like an address such as `my-service:8080` or `127.0.0.1:8080`, and flagging all of
  those would raise false alarms. So host-less images are only checked where an image is expected:
  a container's `image:` field, and env vars with `IMAGE` in the name (the operator gets most of its
  images that way, e.g. `CSI_IMAGE`). A host-less image anywhere else, such as inside a ConfigMap
  script, is not caught.
- *Images that only the Go code knows.* An image whose default lives in `internal/config/env.go`
  and has no chart value never appears in the rendered chart. Today every such default is
  overridden by a chart value, so all of them follow the rule; a new Go-only default would not be
  caught.

### What is filtered out

| What | Why |
|---|---|
| Platforms other than linux/amd64 and linux/arm64 | Not supported, and they only add size (external images such as the CSI sidecars publish more). Each image keeps whichever of the two it has; taskmon is amd64-only |
| Images pinned by digest (`…@sha256:…`) | Trimming platforms changes the digest, and an OCI layout cannot store a Docker manifest list unchanged, so the pinned digest would not exist at the customer. Pin by tag; the image check fails digest pins |
| The `weka-in-container` image | Separate release cycle. get.weka.io adds it to a combined download (below) |
| The OpenShift driver toolkit image | Belongs to the customer's OpenShift version; they mirror it with their OpenShift tooling |

### The copy and the package

Each image is copied with skopeo 1.24 (CI runs the pinned `quay.io/skopeo/stable:v1.24.1` container;
the runner's apt skopeo is too old) into one OCI image layout, under its source reference:

```
skopeo copy --multi-arch linux/amd64,linux/arm64 --strip-removed-platforms \
  docker://registry.k8s.io/sig-storage/csi-provisioner:v5.3.0 \
  oci:images:registry.k8s.io/sig-storage/csi-provisioner:v5.3.0
```

The build then adds the README, the chart and checksums, and archives the folder:

```
weka-operator-offline-1.17.3.tar.gz          3.3 GB for 1.17.3 (17 images); must stay under 5 GB
└── weka-operator-offline-1.17.3/
    ├── README.md                    install steps for the customer
    ├── images/                      OCI layout: oci-layout, index.json, blobs/sha256/…
    ├── images.txt                   <source reference> <path in your registry>
    ├── values-offline.yaml          image values with __REGISTRY__
    ├── weka-operator-v1.17.3.tgz    the released chart, unchanged
    └── SHA256SUMS                   sha256 of every file above
```

The 5 GB limit is get.weka.io's single presigned S3 upload: S3 takes at most 5 GB in one PUT, and a
bigger file would need a multipart upload.

### The upload to get.weka.io

`get-weka-io.sh` talks to the operator release API as the `operator_manager` account, with the
token from the `GET_WEKA_IO_TOKEN` secret of the `get-weka-io` GitHub environment (deployments only
from `release/v1`). The token goes to curl on stdin, never into argv or logs.

| # | Call | Result |
|---|---|---|
| 1 | `GET /dist/v1/operator/1.17.3` (on 404: `POST /dist/v1/operator {"id": "1.17.3"}`) | the draft release exists |
| 2 | with `replace` and an existing package: `DELETE …/1.17.3/offline-package` | the old download is gone until step 5 |
| 3 | `GET …/1.17.3/offline-package/upload-link?sha256=<hex>` | a presigned S3 URL (409 while a package exists) |
| 4 | `PUT <url>` with header `x-amz-checksum-sha256: <base64 of the raw sha256>` | S3 rejects a corrupted upload |
| 5 | poll `GET /dist/v1/operator/1.17.3` every 10 s, up to 10 min | done when `offline_package.exists` is true with our sha256 |

After the upload, get.weka.io builds two combined downloads: our package with
`weka_image/weka-in-container-<weka_ver>.tar` (linux/amd64, `docker load` compatible) added inside
the `weka-operator-offline-<ver>/` folder, for the latest WEKA release of the current line and of
the previous one. The release stays a draft until a person reviews it and presses Publish; the
`Release-Notes` job writes its notes to the same draft (`release-notes.yaml`).

Re-runs are safe: a version that already has a package is skipped, and two jobs creating the same
release at once both succeed. To rebuild a package, run **Offline Package** manually with
`replace`.

A failed `Offline-Package` or `Release-Notes` job turns the whole "Package Operator (HELM)" run
red, although the release itself succeeded. Re-run the **Offline Package** or **Release Notes**
workflow by hand for that version; do not re-run `Helm-Release`.

### Running it locally

```bash
# Image check on the chart in your checkout (no network)
.github/scripts/offline-package/offline-package.sh check charts/weka-operator

# Full build (needs helm, yq, jq, skopeo >= 1.24 and a quay login that can read the images)
.github/scripts/offline-package/offline-package.sh build 1.17.3 /tmp/offline

# Unit tests
.github/scripts/offline-package/test.sh
.github/scripts/get-weka-io/test.sh
```

To try `get-weka-io.sh` against the dev or rnd get.weka.io, set `GET_WEKA_IO_URL` to that host and
`GET_WEKA_IO_TOKEN` to your own API key there, and use a throwaway version such as
`0.0.0-offline-test.1`.

## 2. What the customer gets and does

### The download

On the operator release page of get.weka.io (a published release; the download needs a
get.weka.io login), the customer picks one of:

- `weka-operator-offline-1.17.3.tar.gz`: the operator package alone;
- a combined download: the same folder plus `weka_image/` with the `weka-in-container` image of a
  WEKA release.

Unpacked:

```
weka-operator-offline-1.17.3/
├── README.md
├── images/
├── images.txt
├── values-offline.yaml
├── weka-operator-v1.17.3.tgz
├── SHA256SUMS
└── weka_image/                       combined download only
    └── weka-in-container-4.4.10.tar  (example WEKA version)
```

### Install, end to end

The customer works on a machine that can reach both their registry and the cluster, with `skopeo`,
`helm` and `kubectl`. `README.md` in the package has the same steps; this example uses the registry
`registry.example.com:5000`.

```bash
tar -xzf weka-operator-offline-1.17.3.tar.gz
cd weka-operator-offline-1.17.3

# 1. Verify the package
sha256sum -c SHA256SUMS

# 2. Push the 17 images into the registry
export REGISTRY=registry.example.com:5000
skopeo login "${REGISTRY}"
while read -r src dst; do
  if ! skopeo copy --all "oci:images:${src}" "docker://${REGISTRY}/${dst}"; then
    echo "push failed: ${dst}" >&2
    break
  fi
done < images.txt
# e.g. quay.io/brancz/kube-rbac-proxy:v0.21.0 -> registry.example.com:5000/brancz/kube-rbac-proxy:v0.21.0

# 3. Point the values at the registry
sed "s|__REGISTRY__|${REGISTRY}|g" values-offline.yaml > values-site.yaml
# kubeProxyImage: registry.example.com:5000/brancz/kube-rbac-proxy:v0.21.0

# 4. Install the CRDs and the operator from the package
helm show crds ./weka-operator-v1.17.3.tgz | kubectl apply --server-side -f -
helm upgrade --install weka-operator ./weka-operator-v1.17.3.tgz \
  --namespace weka-operator-system --create-namespace \
  -f values-site.yaml

# 5. Push the WEKA image (combined download; otherwise the image from the WEKA release page)
skopeo copy docker-archive:weka_image/weka-in-container-4.4.10.tar \
  docker://${REGISTRY}/weka.io/weka-in-container:4.4.10
```

Then the WekaCluster and WekaClient use that image:

```yaml
spec:
  image: registry.example.com:5000/weka.io/weka-in-container:4.4.10
```

If the registry needs credentials, the image pull secret is set in `imagePullSecret` and
`maintenanceImagePullSecret` (values) and in `spec.imagePullSecret` of each WekaCluster, WekaClient,
WekaPolicy and WekaManualOperation. Every image from the package is now pulled from
`registry.example.com:5000`; the operator's own pods use `imagePullPolicy: IfNotPresent`.

Not in the package: the OpenShift driver toolkit image, which OpenShift customers mirror from their
OpenShift release with their usual mirroring tools.

## Related

- `.github/workflows/offline-package.yaml`, `offline-package-check.yaml`, `release-notes.yaml`, `package.yaml`
- `.github/scripts/offline-package/README.md.tmpl`: the customer README
- [ci-gate.md](ci-gate.md): the required PR check
