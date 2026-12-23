FROM golang:1.27-alpine AS builder

RUN apk add --no-cache ca-certificates

WORKDIR /src
COPY go.mod main.go ./
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/pr-review-bot .

FROM scratch

COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder /out/pr-review-bot /pr-review-bot

USER 10001:10001
ENV STATE_PATH=/data/state.json

ENTRYPOINT ["/pr-review-bot"]
