all: fmt build

fmt:
	gofmt -l -s -w cmd

build:
	go build -o crane ./cmd/crane

test:
	go test ./cmd/...
