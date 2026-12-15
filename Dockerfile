FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -ldflags "-s -w" -o /out/eks-upgrade-check .

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/eks-upgrade-check /usr/local/bin/eks-upgrade-check
ENTRYPOINT ["/usr/local/bin/eks-upgrade-check"]
