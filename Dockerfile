FROM golang:1.24-alpine AS builder

# Install build dependencies
RUN apk add --no-cache gcc musl-dev sqlite-dev

WORKDIR /app

# Copy go mod files
COPY go.mod go.sum ./
RUN go mod download

# Copy source
COPY main.go .

# Build with CGO for SQLite
RUN CGO_ENABLED=1 go build -o bot main.go

# Runtime image
FROM alpine:latest

# Install runtime dependencies
RUN apk add --no-cache python3 py3-pip sqlite ca-certificates tzdata

WORKDIR /app

# Copy binary
COPY --from=builder /app/bot .

# Copy Python scripts and data files
COPY checker.py inboxer.py hotmail_check.py ./
COPY proxies.txt default_domains.txt ./
COPY data.txt ./

# Create directories
RUN mkdir -p results uploads

# Install Python dependencies
RUN pip3 install --break-system-packages requests beautifulsoup4 imaplib2 || pip3 install requests beautifulsoup4 imaplib2

EXPOSE 8080

CMD ["./bot"]
