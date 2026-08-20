# syntax=docker/dockerfile:1.4

# ── Stage 1: Build Go binary ──────────────────────────────────
FROM golang:1.22-alpine AS builder
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY main.go ./
RUN CGO_ENABLED=0 GOOS=linux go build -o weather-service .

# ── Stage 2: Runtime ──────────────────────────────────────────
FROM alpine:3.20
RUN apk add --no-cache ca-certificates
WORKDIR /app
COPY --from=builder /app/weather-service .
COPY templates/ templates/

EXPOSE 8080
CMD ["./weather-service"]
