FROM golang:1.26.12-bookworm as builder

WORKDIR /app

COPY go.mod go.sum ./
COPY cmd cmd
COPY pkg pkg

# build info (see pkg/utils/buildinfo); empty or unset falls back to dev/unknown
ARG VERSION
ARG COMMIT
ARG BUILD_TIME

RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o dalstreambin -ldflags="-w -s -X bisonai.com/orakl/pkg/utils/buildinfo.Version=${VERSION:-dev} -X bisonai.com/orakl/pkg/utils/buildinfo.Commit=${COMMIT:-unknown} -X bisonai.com/orakl/pkg/utils/buildinfo.BuildTime=${BUILD_TIME:-unknown}" ./cmd/dal_stream

# debian:bookworm-slim
FROM debian:bookworm-slim

# curl for container health checks (GET /health)
RUN apt-get update && apt-get install -y ca-certificates curl && rm -rf /var/lib/apt/lists/*

COPY --from=builder /app/dalstreambin /usr/bin

CMD ["dalstreambin"]
