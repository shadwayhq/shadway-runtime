# syntax=docker/dockerfile:1
FROM golang:1.26.9-bookworm AS build

WORKDIR /src
COPY . .
# A static binary runs on distroless/static, which has no libc or OpenSSL for
# the image scanner to flag. Go never used the system OpenSSL, but its CVEs
# still blocked deploys until distroless shipped each fix.
RUN cd shadwayd && CGO_ENABLED=0 GOWORK=off go build -trimpath -ldflags="-s -w" -o /out/shadwayd ./cmd/shadwayd

FROM busybox:1.37.0-musl AS operator-shell

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=operator-shell /bin/busybox /bin/sh
COPY --from=build /out/shadwayd /shadwayd
USER nonroot:nonroot
ENTRYPOINT ["/shadwayd"]
CMD ["serve"]
