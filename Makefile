.PHONY: build web

build: web
	go build -trimpath -ldflags='-s -w' -o t3go .

web:
	./scripts/build-web.sh
