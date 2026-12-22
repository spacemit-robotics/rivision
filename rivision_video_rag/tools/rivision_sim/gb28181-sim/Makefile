# GB28181 Simulator Makefile

VERSION ?= 1.0.0
LDFLAGS := -ldflags "-s -w -X main.Version=$(VERSION)"

.PHONY: build

build:
	go build $(LDFLAGS) -o bin/gb28181-sim .

clean:
	rm -f bin/gb28181-sim

deps:
	go mod tidy
