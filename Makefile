.PHONY: build build-client test vet run clean

build:
	CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o bin/faucet ./cmd/faucet

build-client:
	npm run build:client

test:
	go test -race -v ./...

vet:
	go vet ./...

run:
	go run ./cmd/faucet

clean:
	rm -rf bin dist
