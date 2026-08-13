FROM golang:1.25-alpine AS build

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/server ./cmd/server && \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/loadgen ./cmd/loadgen

FROM alpine:3.20

RUN apk add --no-cache ca-certificates curl && \
    mkdir -p /var/log/checkout

COPY --from=build /out/server /usr/local/bin/server
COPY --from=build /out/loadgen /usr/local/bin/loadgen

ENV LOG_DIR=/var/log/checkout \
    PORT=8080

EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/server"]
