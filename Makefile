.PHONY: web build linux test vet dev clean

BINARY ?= colab-console
VERSION ?= dev
LDFLAGS = -s -w -X main.Version=$(VERSION)

web:
	pnpm --dir web install --frozen-lockfile
	pnpm --dir web build

build:
	go build -trimpath -ldflags="$(LDFLAGS)" -o $(BINARY) ./cmd/colab-studio

linux:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(MAKE) build BINARY=dist/colab-console-linux-amd64
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 $(MAKE) build BINARY=dist/colab-console-linux-arm64

vet:
	go vet ./...

test: vet
	go test -v -race ./...

dev:
	go run ./cmd/colab-studio --port 4780

clean:
	rm -f $(BINARY) $(BINARY).exe dist/colab-console-linux-amd64 dist/colab-console-linux-arm64
