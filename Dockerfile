# --- stage 1: build React/Vite SPA ---
FROM node:22-alpine AS client-build
WORKDIR /app
COPY package.json ./
RUN npm install
COPY client ./client
COPY vite.config.ts postcss.config.js tailwind.config.js tsconfig.client.json ./
RUN npm run build:client

# --- stage 2: build static pure-Go binary (CGO_ENABLED=0) ---
FROM golang:1.22-alpine AS go-build
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /faucet ./cmd/faucet

# --- stage 3: minimal runtime image ---
FROM alpine:3.20
RUN apk add --no-cache ca-certificates tzdata \
  && adduser -D -H -u 10001 faucet \
  && mkdir -p /data /app/static /app/dist/client \
  && chown -R faucet:faucet /data /app

WORKDIR /app
COPY --from=go-build /faucet /app/faucet
COPY --from=client-build /app/dist/client /app/dist/client
COPY static ./static

USER faucet
VOLUME /data
EXPOSE 8097

HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 \
  CMD wget -qO- "http://127.0.0.1:${PORT:-8097}/healthz" >/dev/null 2>&1 || exit 1

ENTRYPOINT ["/app/faucet"]
