CHART := charts/openshell-service-bridge

IMAGE ?= openshell-service-bridge:0.1.0
ARCH ?= $(shell go env GOARCH)

.PHONY: test integration binaries image

test:
	go vet ./...
	go test -race ./...
	helm lint $(CHART)
	helm template test $(CHART) --set visitorCASecret=visitors --set gateway.clientSecret=upstream --set discovery.clientSecret= --set discovery.tokenSecret=discovery-token >/dev/null

integration:
	go test -tags=integration -run '^TestEnvoy$$' -count=1 -v ./cmd/route-sync

binaries:
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -o .build/prebuilt-binaries/arm64/route-sync ./cmd/route-sync
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o .build/prebuilt-binaries/amd64/route-sync ./cmd/route-sync

image: binaries
	docker build --platform linux/$(ARCH) -t $(IMAGE) .
