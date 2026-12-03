BIN     := kami
DATA    := ./data
GOFLAGS := -trimpath
LDFLAGS := -s -w

.PHONY: all build static run test bench race fmt vet clean

all: build

build:
	go build $(GOFLAGS) -o $(BIN) .

static:
	CGO_ENABLED=0 go build $(GOFLAGS) -ldflags='$(LDFLAGS)' -o $(BIN) .

run: build
	./$(BIN) -addr 127.0.0.1:8080 -data $(DATA) -debug

test:
	go test ./...

race:
	go test -race -count=1 ./...

bench:
	go test -run xxx -bench . -benchtime 5000x -cpu 1,4

fmt:
	gofmt -l -w *.go

vet:
	go vet ./...

clean:
	rm -f $(BIN)
