# syntax=docker/dockerfile:1

FROM ghcr.io/yanet-platform/yanet2-ci@sha256:76666050878acd610e80b3f1357288db0968372277448532badbc973c24b2f0c AS build

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .

RUN make proto-go flatbuffers-go \
    && CGO_ENABLED=0 go build -trimpath -o /yanet-neighbour-sidecar \
        ./operators/neighbour-sidecar/cmd/yanet-neighbour-sidecar

FROM alpine:3.23

RUN apk add --no-cache ca-certificates

COPY --from=build /yanet-neighbour-sidecar /usr/local/bin/yanet-neighbour-sidecar
COPY operators/neighbour-sidecar/etc/yanet2/yanet-neighbour-sidecar-default.yaml /etc/yanet2/yanet-neighbour-sidecar-default.yaml

EXPOSE 9903

ENTRYPOINT ["/usr/local/bin/yanet-neighbour-sidecar"]
CMD ["-c", "/etc/yanet2/yanet-neighbour-sidecar.yaml"]
