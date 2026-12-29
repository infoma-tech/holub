.PHONY: check fmt generate vet test

check: fmt generate vet test

fmt:
	@test -z "$$(gofmt -l .)" || { gofmt -l .; exit 1; }

# The generated templates are in git, so that "go build" is enough.
generate:
	go tool templ generate -log-level error
	@git diff --exit-code --stat -- '*_templ.go' || { echo "commit the generated templates"; exit 1; }

vet:
	go vet ./...

test:
	go test -race ./...
