# --- Build stage -----------------------------------------------------------
FROM golang:1.23-alpine AS builder

WORKDIR /app

# Download deps first (layer cached unless go.mod/go.sum change)
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -buildvcs=false -trimpath \
    -o /scheduler ./cmd/scheduler

# --- Runtime stage ---------------------------------------------------------
FROM alpine:3.21

# ca-certificates: needed for HTTPS calls to OpenSky OAuth2 + API
# tzdata: ensures time.LoadLocation works if ever needed
RUN apk add --no-cache ca-certificates tzdata

COPY --from=builder /scheduler /scheduler

ENTRYPOINT ["/scheduler"]
CMD ["serve"]
