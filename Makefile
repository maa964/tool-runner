# ai-tool-runner Makefile
BINARY  := ai-tool-runner
MODULE  := github.com/example/ai-tool-runner
LDFLAGS := -ldflags="-s -w"

.PHONY: build run lint test clean tidy

build: tidy
	go build $(LDFLAGS) -o $(BINARY) ./cmd/server

run: build
	./$(BINARY) -config configs/tools.json -log logs/executions.jsonl -addr :8080

tidy:
	go mod tidy

lint:
	go vet ./...

test:
	go test -race -count=1 ./...

clean:
	rm -f $(BINARY)
	rm -f logs/*.jsonl
