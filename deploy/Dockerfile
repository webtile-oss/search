# syntax=docker/dockerfile:1

ARG GO_VERSION=1.27
ARG DEBIAN_IMAGE=debian:bookworm-slim

FROM golang:${GO_VERSION}-bookworm AS builder

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .

ARG VERSION=dev
ARG COMMIT=unknown
ARG DATE=unknown

RUN CGO_ENABLED=0 go build -trimpath \
    -ldflags "-s -w -X github.com/webtile-oss/search/internal/version.Version=${VERSION} -X github.com/webtile-oss/search/internal/version.Commit=${COMMIT} -X github.com/webtile-oss/search/internal/version.Date=${DATE}" \
    -o /out/webtile-search ./cmd/webtile-search

FROM ${DEBIAN_IMAGE}

RUN apt-get update && \
    apt-get install -y --no-install-recommends \
      ca-certificates \
      curl && \
    rm -rf /var/lib/apt/lists/*

COPY --from=builder /out/webtile-search /usr/local/bin/webtile-search

RUN groupadd --system --gid 10001 webtile && \
    useradd --system --uid 10001 --gid webtile --create-home --home-dir /home/webtile webtile && \
    mkdir -p /home/webtile/.cache/webtile/search /home/webtile/.config/webtile/search && \
    chown -R webtile:webtile /home/webtile

USER webtile
WORKDIR /home/webtile

ENV HOME=/home/webtile

EXPOSE 4244

# Non-loopback binding (0.0.0.0:4244) requires WEBTILE_SEARCH_AUTH_TOKEN (or --auth-token);
# otherwise webtile-search serve exits with code 2. GET /health/liveness does not require Bearer auth.
HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 \
    CMD ["curl", "-fsS", "http://127.0.0.1:4244/health/liveness"]

ENTRYPOINT ["/usr/local/bin/webtile-search"]
CMD ["serve", "--listen", "0.0.0.0:4244", "--daemon-idle", "0"]
