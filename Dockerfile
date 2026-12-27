FROM golang:1.24-alpine AS build
WORKDIR /src
COPY go.mod ./
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/btc-lottery-miner ./cmd/miner

FROM alpine:3.21
RUN apk add --no-cache ca-certificates && adduser -D -u 10001 miner
WORKDIR /data
COPY --from=build /out/btc-lottery-miner /usr/local/bin/btc-lottery-miner
USER miner
ENV STATE_FILE=/data/miner_state.json
ENTRYPOINT ["/usr/local/bin/btc-lottery-miner"]
CMD ["-env", "/data/.env"]
