# Top-level build: C++ engine -> SPA -> single Go binary (bin/daw).
# Never runs a dev server; `make` only builds artifacts.

export MACOSX_DEPLOYMENT_TARGET := 13.0
export CGO_CFLAGS := -O2 -g -mmacosx-version-min=13.0
JOBS := $(shell sysctl -n hw.ncpu)

# Go's build cache does not see changes to libengine.a, so a rebuilt engine can be
# silently left out of the binary. Its hash goes into CGO_CFLAGS, which is part of
# the cache key, so a new engine always relinks. Expanded in recipes, after `engine`.
GO_ENV = CGO_ENABLED=1 CGO_CFLAGS="$(CGO_CFLAGS) -DDAW_ENGINE_LIB=$(shell shasum engine/build/libengine.a | cut -c1-16)"

.PHONY: all engine web host test test-engine clean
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

clean:
	$(MAKE) -C engine clean
	rm -rf bin host/server/dist
