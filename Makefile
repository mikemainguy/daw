# Top-level build: C++ engine -> SPA -> single Go binary (bin/daw).
# Never runs a dev server; `make` only builds artifacts.

export MACOSX_DEPLOYMENT_TARGET := 13.0
export CGO_CFLAGS := -O2 -g -mmacosx-version-min=13.0
JOBS := $(shell sysctl -n hw.ncpu)

# Go's build cache does not see changes to libengine.a, so a rebuilt engine can be
# silently left out of the binary. Its hash goes into CGO_CFLAGS, which is part of
# the cache key, so a new engine always relinks. Expanded in recipes, after `engine`.
GO_ENV = CGO_ENABLED=1 CGO_CFLAGS="$(CGO_CFLAGS) -DDAW_ENGINE_LIB=$(shell shasum engine/build/libengine.a | cut -c1-16)"

.PHONY: all engine web host test test-engine clean engine-universal universal test-x86_64 release
all: host

engine:
	$(MAKE) -C engine -j$(JOBS) all

web:
	cd web && npm ci --no-audit --no-fund --silent && npm run build

host: engine web
	cd host && $(GO_ENV) go build -o ../bin/daw .

# Unit tests; no audio device needed (engine integration tests skip themselves).
test: engine
	cd host && $(GO_ENV) go test -count=1 ./...

# Engine integration tests: drive the real engine on the default audio device,
# playing quiet test tones (master at -30 dB) for about 20 s.
test-engine: engine
	cd host && $(GO_ENV) DAW_AUDIO_TESTS=1 go test -count=1 -v ./engine/

# A universal bin/universal/daw for Apple Silicon and Intel: the engine for
# both, the Go host built for each against it, joined with lipo. (Apart from
# bin/daw, which stays the everyday build.)
engine-universal:
	$(MAKE) -C engine -j$(JOBS) ARCHS="arm64 x86_64" all

universal: engine-universal web
	mkdir -p bin/universal
	cd host && $(GO_ENV) GOARCH=arm64 go build -o ../bin/universal/daw-arm64 .
	cd host && $(GO_ENV) GOARCH=amd64 go build -o ../bin/universal/daw-x86_64 .
	lipo -create -output bin/universal/daw bin/universal/daw-arm64 bin/universal/daw-x86_64
	rm -f bin/universal/daw-arm64 bin/universal/daw-x86_64
	# Go signs only the arm64 half (ad hoc); sign both alike. A Developer ID
	# would replace "-" here, with notarization after.
	codesign --force --sign - bin/universal/daw
	lipo -info bin/universal/daw

# The unit tests on the Intel build (run under Rosetta on Apple Silicon).
test-x86_64: engine-universal
	cd host && $(GO_ENV) GOARCH=amd64 go test -count=1 ./...

# dist/daw-<version>-macos-universal.zip (and its SHA-256), from the universal build.
VERSION ?= $(shell git describe --tags --always --dirty)
release: universal
	rm -rf dist && mkdir -p dist
	cd bin/universal && ditto -c -k daw ../../dist/daw-$(VERSION)-macos-universal.zip
	cd dist && shasum -a 256 daw-$(VERSION)-macos-universal.zip > daw-$(VERSION)-macos-universal.zip.sha256

clean:
	$(MAKE) -C engine clean
	rm -rf bin dist host/server/dist
