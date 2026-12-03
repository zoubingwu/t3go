.PHONY: build extras

build:
	go build -trimpath -ldflags='-s -w' -o t3go .

extras:
	./scripts/build-extras.sh
	go build -tags t3extras -trimpath -ldflags='-s -w' -o t3go .
