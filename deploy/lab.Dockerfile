# syntax=docker/dockerfile:1

FROM golang:1.24-bookworm AS builder

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o /out/yanet-lab ./cmd/yanet-lab

FROM golang:1.24-bookworm

ENV DEBIAN_FRONTEND=noninteractive \
    HOME=/tmp \
    TMPDIR=/tmp \
    YANET_LAB_REQUIRE_KVM=1 \
    YANET_QEMU_IMAGE=/tmp/yanet2/tests/functional/yanet-test.qcow2

ADD --checksum=sha256:b9af7890d3a5a9ae2db5780861412d42de96b9e69f9d047631eb81f0d48582a2 \
    https://github.com/yanet-platform/bird/releases/download/v2.15.1-yanet.1/ubuntu-24.04-packages.tar.gz \
    /opt/yanet2/bird.tar.gz

RUN apt-get update \
    && apt-get install -y --no-install-recommends \
        ca-certificates \
        iproute2 \
        just \
        openssh-client \
        procps \
        qemu-system-x86 \
        qemu-utils \
    && rm -rf /var/lib/apt/lists/* \
    && groupadd --gid 10000 yanet \
    && useradd --uid 10000 --gid 10000 --create-home --shell /bin/bash yanet

WORKDIR /opt/yanet2

COPY --from=builder /out/yanet-lab /usr/local/bin/yanet-lab
COPY go.mod ./go.mod
COPY lab ./lab
COPY build ./build
COPY target/release ./target/release
COPY --chmod=0444 tests/functional/*.qcow2 ./tests/functional/
COPY subprojects/dpdk/usertools/dpdk-devbind.py ./subprojects/dpdk/usertools/dpdk-devbind.py
COPY deploy/lab-entrypoint.sh /usr/local/bin/lab-entrypoint

RUN chmod 0644 /opt/yanet2/bird.tar.gz \
    && chmod 0755 /usr/local/bin/yanet-lab /usr/local/bin/lab-entrypoint

USER 10000:10000
ENTRYPOINT ["/usr/local/bin/lab-entrypoint"]
CMD ["/usr/local/bin/yanet-lab", "serve"]
