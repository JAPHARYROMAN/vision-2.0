# VISION crawler and resolver binaries.
# Build from the repository root:
#   docker build -f deploy/Dockerfile -t vision .

FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/crawler ./cmd/crawler \
 && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/resolver ./cmd/resolver

# Static binaries on a minimal base: CA certificates, no shell, non-root user.
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/crawler /out/resolver /usr/local/bin/
USER nonroot:nonroot
ENTRYPOINT ["/usr/local/bin/crawler"]
