.PHONY: build web

build: web
	go build -o t3go .

web:
	./scripts/build-web.sh
