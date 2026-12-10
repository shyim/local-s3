.PHONY: build run generate tailwind test lint clean release-snapshot

build: generate
	go build -o local-s3 .

run: generate
	go run .

generate: tailwind
	templ generate

tailwind:
	npx @tailwindcss/cli -i internal/static/input.css -o internal/static/output.css --minify

test: generate
	go test -race -count=1 ./...

lint: generate
	go vet ./...
	golangci-lint run ./...

clean:
	rm -rf local-s3 dist

release-snapshot:
	goreleaser release --snapshot --clean
