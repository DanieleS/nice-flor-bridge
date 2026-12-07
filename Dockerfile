# Cross-compiles on the build host: no emulation needed for arm64.
FROM --platform=$BUILDPLATFORM golang:1.24 AS build
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY go.mod *.go tables.bin ./
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -o /nice-flor-bridge .
FROM alpine:3.21
# Fixed UID so a bind-mounted state directory can be chowned to it in advance.
RUN addgroup -S -g 10001 bridge && adduser -S -u 10001 -G bridge bridge
USER 10001:10001
COPY --from=build /nice-flor-bridge /usr/local/bin/nice-flor-bridge
ENTRYPOINT ["nice-flor-bridge"]
CMD ["serve", "/config/config.json"]
