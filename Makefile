# ==============================================================================
# Variables

# Name of the executable
APP_NAME := myapp
# Directory to output the compiled binary
BUILD_DIR := ./bin
# Entry point package of the application (the whole package, not just main.go,
# so additional files in ./cmd/app/server are always compiled)
MAIN_PKG := ./cmd/app/server

# ==============================================================================
# Targets

# The .PHONY directive tells Make that these targets don't represent actual files
.PHONY: all build run test test-race test-storage clean fmt lint tidy help

# Default target when you just run `make`
all: build

# Build the application
build:
	@echo "==> Building $(APP_NAME)..."
	@mkdir -p $(BUILD_DIR)
	@go build -o $(BUILD_DIR)/$(APP_NAME) $(MAIN_PKG)

# Run the application
run: build
	@echo "==> Running $(APP_NAME)..."
	@$(BUILD_DIR)/$(APP_NAME)

# Run tests (uncached)
test:
	@echo "==> Running tests..."
	@go test ./... -count=1

# Run tests with the race detector
test-race:
	@echo "==> Running tests with race detector..."
	@go test -race ./... -count=1

# Run the storage integration suite against live Postgres/docdb
# (requires STORAGE_INTEGRATION-compatible DSNs/containers)
test-storage:
	@echo "==> Running storage integration tests..."
	@STORAGE_INTEGRATION=1 go test ./internal/storage -count=1

# Clean up built binaries
clean:
	@echo "==> Cleaning build directory..."
	@rm -rf $(BUILD_DIR)

# Format the code
fmt:
	@echo "==> Formatting code..."
	@go fmt ./...

# Run the linter (requires golangci-lint)
lint:
	@echo "==> Running linter..."
	@golangci-lint run

# Tidy up the go.mod and go.sum files
tidy:
	@echo "==> Tidying module dependencies..."
	@go mod tidy

# Show this help message
help:
	@echo "Usage: make [target]"
	@echo ""
	@echo "Targets:"
	@echo "  build         Compile the Go application into $(BUILD_DIR)/$(APP_NAME)"
	@echo "  run           Compile and run the Go application"
	@echo "  test          Run all tests uncached (go test ./... -count=1)"
	@echo "  test-race     Run all tests uncached with the race detector"
	@echo "  test-storage  Run storage integration tests (STORAGE_INTEGRATION=1)"
	@echo "  clean         Remove the built binary directory"
	@echo "  fmt           Format all Go code in the project"
	@echo "  lint          Run golangci-lint (must be installed)"
	@echo "  tidy          Tidy go.mod and go.sum"
	@echo "  help          Show this help message"
