APP := offline-dictionary
PKG := ./cmd/offline-dictionary
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: build test vet bench package-linux clean

build:
	go build -trimpath -ldflags="$(LDFLAGS)" -o bin/$(APP) $(PKG)

vet:
	go vet ./...

test:
	go test -count=1 ./...

bench:
	go test -run=^$$ -bench=. -benchmem ./...

package-linux:
	./scripts/package-linux.sh amd64 $(DICT)

clean:
	rm -rf bin dist
