FROM golang:1.22-alpine AS builder

RUN apk add --no-cache git curl ca-certificates

WORKDIR /app

COPY go.mod go.sum ./
RUN go mod download

COPY . .

RUN mkdir -p bin && \
    curl -L https://github.com/yt-dlp/yt-dlp/releases/latest/download/yt-dlp_linux -o bin/yt-dlp && \
    chmod +x bin/yt-dlp

RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags="-s -w" -o /shadowcat ./main.go

FROM alpine:latest

RUN apk add --no-cache ca-certificates ffmpeg

WORKDIR /app

COPY --from=builder /shadowcat /app/shadowcat
COPY --from=builder /app/bin/yt-dlp /usr/local/bin/yt-dlp
COPY --from=builder /app/static /app/static

RUN chmod +x /app/shadowcat

EXPOSE 8443

ENV YTDLP_PATH=/usr/local/bin/yt-dlp

CMD ["/app/shadowcat"]
