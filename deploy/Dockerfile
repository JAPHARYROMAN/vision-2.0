# VISION crawler and resolver binaries.
# Build from the repository root:
#   docker build -f deploy/Dockerfile -t vision .                            (crawler, verifier, sweeper)
#   docker build -f deploy/Dockerfile --target embedcheck -t vision-embed .  (embed checker, with Chrome)

FROM golang:1.26-alpine AS build
RUN apk add --no-cache ca-certificates
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/crawler ./cmd/crawler \
 && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/resolver ./cmd/resolver

# Embed checker: the crawler binary next to headless Chrome (ADR 0006). Every
# browser request still goes through the in-process gated egress proxy.
FROM chromedp/headless-shell:latest AS embedcheck
# headless-shell ships without a CA bundle; Go's TLS verification needs one.
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/crawler /usr/local/bin/crawler
ENV VISION_CHROME_PATH=/headless-shell/headless-shell
ENTRYPOINT ["/usr/local/bin/crawler"]

# Default: static binaries on a minimal base: CA certificates, no shell, non-root user.
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/crawler /out/resolver /usr/local/bin/
USER nonroot:nonroot
ENTRYPOINT ["/usr/local/bin/crawler"]
