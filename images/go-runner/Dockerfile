# The image the Go job template runs: the Go toolchain and the runner.
# Build from the repository root:
#
#   docker build -f images/go-runner/Dockerfile .

FROM golang:1.26.12-alpine@sha256:4d2cf55d41880773be5cf6ad35fbdd53d3555d44e476a7892594482eac973bbe AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/runner cmd/runner
COPY internal internal
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /runner ./cmd/runner

FROM golang:1.26.12-alpine@sha256:4d2cf55d41880773be5cf6ad35fbdd53d3555d44e476a7892594482eac973bbe
RUN adduser -D -u 10001 runner
COPY --from=build /runner /usr/local/bin/runner
# Caches and downloaded modules live in the home directory of the test user.
ENV GOPATH=/home/runner/go
USER 10001:10001
WORKDIR /home/runner
ENTRYPOINT ["/usr/local/bin/runner"]
