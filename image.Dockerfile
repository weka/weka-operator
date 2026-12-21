FROM --platform=$BUILDPLATFORM docker.io/library/golang:1.27.5@sha256:69a66737734b5ce5a8fd0d5f4a6f2cfa052d4c5771d9617947b0603680551deb as builder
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

FROM registry.access.redhat.com/ubi9/ubi:9.8@sha256:16e9e43d99e181463513cc84a514859b1abb9460f1c4d9e208da4b4e51cd5cc3 as final
COPY --from=builder /dist/weka-operator /weka-operator
COPY --from=builder /dist/weka-capacity /weka-capacity
COPY LICENSE /licenses/LICENSE
# The UBI base sets Red Hat's name/vendor/maintainer; certification rejects an image that keeps them.
ARG VERSION=dev
ARG RELEASE=1
LABEL name="weka-operator" \
      vendor="WEKA" \
      maintainer="WEKA" \
      version="${VERSION}" \
      release="${RELEASE}" \
      summary="WEKA Operator for Kubernetes" \
      description="Deploys and manages WEKA clusters, clients and the WEKA CSI driver on Kubernetes and OpenShift." \
      io.k8s.display-name="WEKA Operator" \
      io.k8s.description="Deploys and manages WEKA clusters, clients and the WEKA CSI driver on Kubernetes and OpenShift." \
      url="https://www.weka.io"
ENTRYPOINT ["/weka-operator"]
