.PHONY: build-arm
build-arm:
	GOOS=linux GOARCH=arm64 go build -ldflags="-s -w" ./cmd/managementd

.PHONY: build
build: install-typescript
	go build -ldflags="-s -w" ./cmd/managementd


.PHONY: install-typescript
install-typescript:
	npm install typescript
	npm install rollup
	npm i @types/jquery
	npx tsc

.PHONY: release
release: install-typescript
	curl -sL https://git.io/goreleaser | bash

.PHONY: clean
clean:
	rm managementd
