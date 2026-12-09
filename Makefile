# filharmony-nisealer: the NI-PoRep sealing daemon, and filharmony-nicommit,
# which commits what it sealed.

.PHONY: all test clean

all:
	@mkdir -p bin
	go build -o bin/filharmony-nisealer ./cmd/filharmony-nisealer
	go build -o bin/filharmony-nicommit ./cmd/filharmony-nicommit

test:
	go vet ./...
	go test -race -timeout 30m ./...

clean:
	rm -rf bin
