.PHONY: tidy test build-server build-server-linux build-agent build-all clean

tidy:
	go mod tidy

test:
	go test -v ./...

build-server:
	go build -trimpath -ldflags="-s -w" -o bin/mcp-server ./cmd/server

build-server-linux:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o bin/mcp-server-linux-amd64 ./cmd/server

build-agent:
	go build -trimpath -ldflags="-s -w" -o bin/mcp-agent ./cmd/agent

build-agent-windows:
	CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o bin/mcp-agent-windows-amd64.exe ./cmd/agent

build-all: build-server-linux build-agent

clean:
	rm -rf bin/
