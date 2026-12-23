FROM --platform=$BUILDPLATFORM docker.io/library/golang:1.27.5@sha256:69a66737734b5ce5a8fd0d5f4a6f2cfa052d4c5771d9617947b0603680551deb as src
ARG TARGETOS
ARG TARGETARCH

# git is required to fetch go dependencies
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates git openssh-client
ENV GOPRIVATE=github.com/weka

# Credentials for private module fetch are mounted as build secrets on the go steps
# below. Secrets live in a tmpfs for the duration of a RUN, so unlike a copied file they
# never enter an image layer and are never published by --cache-to type=gha,mode=max.
RUN mkdir -p -m 0700 ~/.ssh && ssh-keyscan github.com >> ~/.ssh/known_hosts

WORKDIR /workspace
# Copy the Go Modules manifests
COPY go.mod go.mod
COPY go.sum go.sum
COPY pkg/weka-k8s-api/go.mod pkg/weka-k8s-api/go.mod
COPY pkg/weka-k8s-api/go.sum pkg/weka-k8s-api/go.sum
COPY pkg/go-steps-engine/go.mod pkg/go-steps-engine/go.mod
COPY pkg/go-steps-engine/go.sum pkg/go-steps-engine/go.sum
# cache deps before building and copying source so that we don't need to re-download as much
# and so that source changes don't invalidate our downloaded layer
RUN --mount=type=secret,id=gitconfig,target=/root/.gitconfig,required=false \
  --mount=type=secret,id=netrc,target=/root/.netrc,required=false \
  --mount=type=ssh --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
  go mod download

COPY ./ /workspace

# Operator binaries; cosi-builder below starts from src too, so neither image builds the other's binaries.
FROM src as builder
ARG TARGETOS
ARG TARGETARCH

RUN --mount=type=secret,id=gitconfig,target=/root/.gitconfig,required=false \
    --mount=type=secret,id=netrc,target=/root/.netrc,required=false \
    --mount=type=ssh \
    --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build,id=gobuild-$TARGETARCH \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -o /dist/weka-operator cmd/manager/main.go

# weka-capacity is the capacity-planner dry-run CLI. Built by package path (multi-file main) and shipped
# alongside the operator so it can be invoked via `kubectl exec ... -- /weka-capacity ...`.
# Stripped (-s -w) and trimmed (-trimpath): this binary ships only to be exec'd for a dry-run
# preview, so debug symbols and build paths aren't needed and dropping them shrinks the image.
RUN --mount=type=secret,id=gitconfig,target=/root/.gitconfig,required=false \
    --mount=type=secret,id=netrc,target=/root/.netrc,required=false \
    --mount=type=ssh \
    --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build,id=gobuild-$TARGETARCH \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -ldflags "-s -w" -trimpath -o /dist/weka-capacity ./cmd/weka-capacity

# weka-cosi is the COSI driver, released as its own image (quay.io/weka.io/weka-cosi) with the operator's
# version.
FROM src as cosi-builder
ARG TARGETOS
ARG TARGETARCH
RUN --mount=type=secret,id=gitconfig,target=/root/.gitconfig,required=false \
    --mount=type=secret,id=netrc,target=/root/.netrc,required=false \
    --mount=type=ssh \
    --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build,id=gobuild-$TARGETARCH \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -ldflags "-s -w" -trimpath -o /dist/weka-cosi ./cmd/weka-cosi

FROM registry.access.redhat.com/ubi9/ubi-micro:9.8@sha256:d3499a0896e2d6a1642f922615831bc5c2fd513bbb34f3446cabba530d9d54a2 as weka-cosi
ARG VERSION=dev
LABEL name="weka-cosi" \
      vendor="WEKA" \
      maintainer="WEKA <kubernetes@weka.io>" \
      version="${VERSION}" \
      release="${VERSION}" \
      summary="WEKA COSI driver" \
      description="COSI driver for WEKA S3 buckets and access keys, deployed by the WEKA Operator" \
      url="https://www.weka.io"
COPY LICENSE /licenses/LICENSE
# ubi-micro ships no CA bundle; Go reads this path for public roots (WEKA API with enforceTrustedHttps)
COPY --from=src /etc/ssl/certs/ca-certificates.crt /etc/pki/tls/certs/ca-bundle.crt
COPY --from=cosi-builder /dist/weka-cosi /weka-cosi
USER 65532:65532
ENTRYPOINT ["/weka-cosi"]

FROM registry.access.redhat.com/ubi9/ubi:9.8@sha256:16e9e43d99e181463513cc84a514859b1abb9460f1c4d9e208da4b4e51cd5cc3 as final
ARG VERSION=dev
LABEL name="weka-operator" \
      vendor="WEKA" \
      maintainer="WEKA <kubernetes@weka.io>" \
      version="${VERSION}" \
      release="${VERSION}" \
      summary="WEKA Operator for Kubernetes" \
      description="Deploys and manages WEKA clusters, clients and CSI on Kubernetes" \
      url="https://www.weka.io"
COPY LICENSE /licenses/LICENSE
COPY --from=builder /dist/weka-operator /weka-operator
COPY --from=builder /dist/weka-capacity /weka-capacity
USER 65532:65532
ENTRYPOINT ["/weka-operator"]
