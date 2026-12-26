FROM golang:1.27-alpine AS builder

RUN apk add --no-cache ca-certificates

WORKDIR /src
COPY go.mod *.go ./
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/pr-review-bot .

FROM alpine:3.21

RUN apk add --no-cache ca-certificates git ripgrep bash \
    && adduser -D -u 10001 -s /bin/sh bot \
    && mkdir -p /data \
    && chown bot:bot /data

COPY --from=builder /out/pr-review-bot /pr-review-bot
# 需在构建上下文放置静态版 fx 二进制（来自 https://github.com/vercel-labs/fx/releases）
COPY fx /usr/local/bin/fx
# 需在构建上下文放置 Open Code Review 原生静态二进制（来自 @alibaba-group/ocr-linux-x64）
COPY ocr /usr/local/bin/ocr

USER 10001:10001
ENV STATE_PATH=/data/state.json \
    REVIEW_ENGINE=fx \
    FX_BINARY=/usr/local/bin/fx \
    OCR_BINARY=/usr/local/bin/ocr \
    SHELL=/bin/sh

ENTRYPOINT ["/pr-review-bot"]
