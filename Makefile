.PHONY: temporal worker api web test test-go test-web e2e build

# Temporal dev server. --db-filename keeps workflows across restarts;
# without it, start-dev loses everything when it stops.
temporal:
	mkdir -p .temporal
	temporal server start-dev --db-filename .temporal/booking.db

worker:
	go run ./cmd/worker

api:
	go run ./cmd/api

web:
	cd web && npm install && npm run dev

build:
	go build ./...
	cd web && npm run build

test: test-go test-web

test-go:
	go vet ./...
	go test -race ./...

test-web:
	cd web && npm test && npm run typecheck

# End-to-end tests start their own Temporal dev server (needs the temporal CLI).
# About 45 s, mostly one test that waits for three real 10-second timeouts.
e2e:
	go test -tags e2e -race -count=1 ./e2e/
