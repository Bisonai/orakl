FROM golang:1.26.12-bookworm as builder

RUN apt-get update && apt-get install -y curl g++-x86-64-linux-gnu libc6-dev-amd64-cross && rm -rf /var/lib/apt/lists/*

WORKDIR /app

COPY go.mod go.sum ./
COPY cmd cmd
COPY pkg pkg

# build info (see pkg/utils/buildinfo); empty or unset falls back to dev/unknown
ARG VERSION
ARG COMMIT
ARG BUILD_TIME

RUN CGO_ENABLED=1 CGO_CFLAGS="-O -D__BLST_PORTABLE__" CGO_CFLAGS_ALLOW="-O -D__BLST_PORTABLE__" CC=x86_64-linux-gnu-gcc GOOS=linux GOARCH=amd64 go build -o nodebin -ldflags="-w -s -X bisonai.com/orakl/pkg/utils/buildinfo.Version=${VERSION:-dev} -X bisonai.com/orakl/pkg/utils/buildinfo.Commit=${COMMIT:-unknown} -X bisonai.com/orakl/pkg/utils/buildinfo.BuildTime=${BUILD_TIME:-unknown}" ./cmd/node

# debian:bookworm-slim
FROM debian:bookworm-slim

RUN apt-get update && apt-get install -y curl jq libcap2-bin && rm -rf /var/lib/apt/lists/*

WORKDIR /app

COPY --from=builder /app/nodebin /usr/bin

# Grant the binary the capability to use raw sockets (required for ping).
RUN setcap cap_net_raw=+ep /usr/bin/nodebin

# signer keyring + rounds live in the SQLite file at $NODE_SQLITE_PATH (mount a volume)
CMD ["nodebin"]
