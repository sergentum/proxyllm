# Build natively on the build machine for the target platform (no emulation).
FROM --platform=$BUILDPLATFORM golang:1.27 AS build
ARG TARGETOS TARGETARCH VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w -X proxyllm/internal/app.Version=$VERSION" -o /out/proxyllm ./cmd/proxyllm

FROM alpine:3.22
# su-exec: the entrypoint starts as root only to hand /data to the app user, then drops to it.
# uid 65532 is the one earlier (distroless) images used, so existing data keeps working.
RUN apk add --no-cache su-exec \
 && addgroup -S -g 65532 app \
 && adduser -S -D -H -u 65532 -G app app \
 && mkdir /data && chown app:app /data
COPY --from=build /out/proxyllm /proxyllm
COPY entrypoint.sh /entrypoint.sh
RUN chmod 0755 /entrypoint.sh
ENV PROXYLLM_DATA_DIR=/data PROXYLLM_LISTEN=:4000
EXPOSE 4000
HEALTHCHECK --interval=30s --timeout=6s --retries=3 CMD ["/proxyllm", "health"]
ENTRYPOINT ["/entrypoint.sh", "/proxyllm"]
