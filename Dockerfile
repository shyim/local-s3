FROM --platform=$BUILDPLATFORM node:26-alpine AS tailwind

WORKDIR /app
COPY package.json package-lock.json ./
RUN npm ci
COPY internal/static/input.css internal/static/input.css
COPY internal/ui/templates.templ internal/ui/templates.templ
RUN npx @tailwindcss/cli -i internal/static/input.css -o internal/static/output.css --minify

FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS builder

ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
ARG COMMIT=none
ARG DATE=unknown

WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
RUN go install github.com/a-h/templ/cmd/templ@$(go list -m -f '{{.Version}}' github.com/a-h/templ)
COPY . .
COPY --from=tailwind /app/internal/static/output.css internal/static/output.css
RUN templ generate
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath \
    -ldflags="-s -w -X main.version=${VERSION} -X main.commit=${COMMIT} -X main.date=${DATE}" \
    -o /local-s3 .

FROM alpine:3.24
RUN apk add --no-cache ca-certificates \
    && addgroup -S local-s3 \
    && adduser -S -D -H -G local-s3 local-s3 \
    && mkdir -p /data \
    && chown local-s3:local-s3 /data
COPY --from=builder /local-s3 /usr/local/bin/local-s3
USER local-s3
EXPOSE 9000
VOLUME /data
ENV S3_DATA_DIR=/data
HEALTHCHECK --interval=30s --timeout=3s --start-period=5s --retries=3 \
    CMD wget -q --spider http://127.0.0.1:9000/_healthz || exit 1
ENTRYPOINT ["local-s3"]
