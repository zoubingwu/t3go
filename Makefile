OUTPUT ?= t3go

.PHONY: build extras

build:
	go build -trimpath -ldflags='-s -w' -o "$(OUTPUT)" .

extras:
	./scripts/build-extras.sh
	go build -tags t3extras -trimpath -ldflags='-s -w' -o "$(OUTPUT)" .
