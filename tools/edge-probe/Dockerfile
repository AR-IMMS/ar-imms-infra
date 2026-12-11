FROM golang:1.26.11-alpine3.23 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/edge-gateway ./cmd/edge-gateway \
    && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/edge-worker ./cmd/edge-worker \
    && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/edge-loadgen ./cmd/edge-loadgen

FROM alpine:3.22
RUN addgroup -S probe && adduser -S -G probe probe \
    && mkdir -p /var/log/arimms-demo /sandbox /sandbox/quota \
    && chown -R probe:probe /sandbox \
    && chmod 0755 /var/log/arimms-demo /sandbox \
    && chmod 1777 /sandbox/quota
COPY --from=build /out/edge-gateway /usr/local/bin/edge-gateway
COPY --from=build /out/edge-worker /usr/local/bin/edge-worker
COPY --from=build /out/edge-loadgen /usr/local/bin/edge-loadgen
USER probe
