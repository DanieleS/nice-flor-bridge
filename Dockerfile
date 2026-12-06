FROM golang:1.24 AS build
WORKDIR /src
COPY go.mod *.go tables.bin ./
RUN CGO_ENABLED=0 go build -trimpath -o /nice-flor-bridge .
FROM alpine:3.21
RUN addgroup -S bridge && adduser -S -G bridge bridge
USER bridge
COPY --from=build /nice-flor-bridge /usr/local/bin/nice-flor-bridge
ENTRYPOINT ["nice-flor-bridge"]
CMD ["backup-serve", "/config/config.json"]
