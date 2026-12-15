FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
ARG COMMIT=none
ARG DATE=unknown
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build \
      -ldflags "-s -w \
        -X github.com/mstrugarevic1/eks-upgrade-check/cmd.buildVersion=${VERSION} \
        -X github.com/mstrugarevic1/eks-upgrade-check/cmd.commit=${COMMIT} \
        -X github.com/mstrugarevic1/eks-upgrade-check/cmd.date=${DATE}" \
      -o /out/eks-upgrade-check .

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/eks-upgrade-check /usr/local/bin/eks-upgrade-check
ENTRYPOINT ["/usr/local/bin/eks-upgrade-check"]
