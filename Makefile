BIN  := squawkd
PKG  := ./cmd/squawkd
GOFLAGS := -trimpath -ldflags="-s -w"

.PHONY: build run clean pi pi64 pi32 cross

build:
	go build $(GOFLAGS) -o $(BIN) $(PKG)

run: build
	./$(BIN)

# Raspberry Pi 4 / 5 / Zero 2W on 64-bit Raspberry Pi OS
pi64:
	GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build $(GOFLAGS) -o $(BIN)-linux-arm64 $(PKG)

# Raspberry Pi 3 / Zero 2W on 32-bit Raspberry Pi OS (armv7)
pi32:
	GOOS=linux GOARCH=arm GOARM=7 CGO_ENABLED=0 go build $(GOFLAGS) -o $(BIN)-linux-armv7 $(PKG)

# Raspberry Pi Zero (v1) / Pi 1 (armv6) — very old, rarely used
pi-v6:
	GOOS=linux GOARCH=arm GOARM=6 CGO_ENABLED=0 go build $(GOFLAGS) -o $(BIN)-linux-armv6 $(PKG)

pi: pi64 pi32

# Build binaries for common targets (useful for CI / release)
cross: pi64 pi32
	GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build $(GOFLAGS) -o $(BIN)-linux-amd64 $(PKG)

clean:
	rm -f $(BIN) $(BIN)-linux-*
