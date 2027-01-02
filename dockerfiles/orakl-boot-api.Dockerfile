FROM golang:1.26.12-bookworm as builder

RUN apt-get update && apt-get install -y curl && rm -rf /var/lib/apt/lists/*

WORKDIR /app

COPY go.mod go.sum ./
COPY cmd cmd
COPY pkg pkg

# build info (see pkg/utils/buildinfo); empty or unset falls back to dev/unknown
ARG VERSION
ARG COMMIT
ARG BUILD_TIME

RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o bootbin -ldflags="-w -s -X bisonai.com/orakl/pkg/utils/buildinfo.Version=${VERSION:-dev} -X bisonai.com/orakl/pkg/utils/buildinfo.Commit=${COMMIT:-unknown} -X bisonai.com/orakl/pkg/utils/buildinfo.BuildTime=${BUILD_TIME:-unknown}" ./cmd/boot_api/main.go

# debian:bookworm-slim
FROM debian:bookworm-slim

RUN apt-get update && apt-get install -y curl && rm -rf /var/lib/apt/lists/*

WORKDIR /app

COPY --from=builder /app/bootbin /usr/bin

# peers live in the SQLite file at $BOOT_SQLITE_PATH (mount a volume)
CMD ["bootbin"]
