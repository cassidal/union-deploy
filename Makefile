.PHONY: build test check linux linux-test-binaries clean

build:
	go build -trimpath -o bin/union ./cmd/union
	go build -trimpath -o bin/union-agent ./cmd/union-agent

test:
	go test ./...

check: test
	go vet ./...
	test -z "$$(gofmt -l cmd internal)"

linux:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o bin/linux-amd64/union ./cmd/union
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o bin/linux-amd64/union-agent ./cmd/union-agent

linux-test-binaries:
	mkdir -p bin/linux-amd64/tests
	@set -e; for package in $$(go list -f '{{if .TestGoFiles}}{{.ImportPath}}{{end}}' ./internal/...); do \
		CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go test -c -o bin/linux-amd64/tests/$${package##*/}.test $$package; \
	done

clean:
	rm -rf bin

# fetch-restic.py must have provisioned the checksum-verified restic binary first.
RELEASE_ARCH ?= amd64
RELEASE_OUT ?= bin/releases/union-v1-linux-$(RELEASE_ARCH).tar.gz
.PHONY: release
release:
	CGO_ENABLED=0 GOOS=linux GOARCH=$(RELEASE_ARCH) go build -trimpath -o bin/linux-$(RELEASE_ARCH)/union ./cmd/union
	CGO_ENABLED=0 GOOS=linux GOARCH=$(RELEASE_ARCH) go build -trimpath -o bin/linux-$(RELEASE_ARCH)/union-agent ./cmd/union-agent
	python3 scripts/package-release.py --arch $(RELEASE_ARCH) --out $(RELEASE_OUT)
