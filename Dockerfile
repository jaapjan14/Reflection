# Versions are pinned so a rebuild gives the same result. Bump them on purpose.
FROM --platform=$BUILDPLATFORM golang:1.27-alpine3.25 AS builder
ARG TARGETOS TARGETARCH

WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w" -o reflection ./reflection

FROM alpine:3.25
RUN apk --no-cache add ca-certificates

WORKDIR /app
COPY --from=builder /app/reflection .

# No root needed: it only listens on 9091 and talks to qBittorrent.
USER nobody

EXPOSE 9091

ENTRYPOINT ["./reflection"]
CMD ["-r", "http://localhost:8080/", "-p", "9091"]
