VERSION := $(shell cat VERSION)
LDFLAGS := -s -w -X main.version=$(VERSION)
GOFLAGS := -mod=vendor -trimpath

.PHONY: build test dist clean vendor

build:
	CGO_ENABLED=0 go build $(GOFLAGS) -ldflags "$(LDFLAGS)" -o bin/deferra ./cmd/deferra

test:
	go test -mod=vendor ./...

# Prebuilt binaries used by install.sh when the server has no Go.
dist:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build $(GOFLAGS) -ldflags "$(LDFLAGS)" -o dist/deferra-linux-amd64 ./cmd/deferra
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build $(GOFLAGS) -ldflags "$(LDFLAGS)" -o dist/deferra-linux-arm64 ./cmd/deferra

vendor:
	go mod tidy && go mod vendor

clean:
	rm -rf bin
