.PHONY: test lint vet up down

export PATH := /usr/local/go/bin:$(PATH)

test:
	go test -p 1 -count=1 ./...

lint: vet
	test -z "$$(gofmt -l .)"

vet:
	go vet ./...

up:
	docker compose up --build

down:
	docker compose down
