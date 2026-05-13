# Multi-stage Dockerfile for the WhatsApp bridge (Go + CGO + SQLite).
#
# Builds a small Alpine-based runtime image that ships the bridge binary
# plus ca-certificates (for outbound HTTPS to Graph API). FFmpeg is included
# so that audio messages can be transcoded inside the container.

FROM golang:1.24-alpine AS builder

# CGO required by go-sqlite3.
ENV CGO_ENABLED=1 \
    GOOS=linux

RUN apk add --no-cache build-base sqlite-dev

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN go build -trimpath -ldflags="-s -w" -o /out/whatsapp-bridge .

FROM alpine:3.21

RUN apk add --no-cache \
    ca-certificates \
    sqlite-libs \
    ffmpeg \
    tzdata \
  && addgroup -S app && adduser -S app -G app -h /home/app

WORKDIR /home/app
COPY --from=builder /out/whatsapp-bridge /usr/local/bin/whatsapp-bridge

# Persistent state lives here — mount a volume.
RUN mkdir -p /home/app/store && chown -R app:app /home/app
USER app

ENV WHATSAPP_BRIDGE_PORT=8080

EXPOSE 8080

HEALTHCHECK --interval=30s --timeout=5s --start-period=15s --retries=3 \
  CMD wget -q --spider http://127.0.0.1:8080/api/calls || exit 1

ENTRYPOINT ["/usr/local/bin/whatsapp-bridge"]
