CHART := charts/openshell-service-bridge

IMAGE ?= joe4hu/openshell-service-bridge:0.3.0
ARCH ?= $(shell go env GOARCH)

.PHONY: test chart-test integration binaries image

test: chart-test
	@unformatted="$$(gofmt -l cmd)" || exit 1; \
	if [ -n "$$unformatted" ]; then echo "Run gofmt on these files"; echo "$$unformatted"; exit 1; fi
	go mod tidy -diff
	go vet -tags=integration ./...
	go test -race ./...

chart-test:
	helm lint --strict $(CHART)
	bash scripts/test-chart.sh $(CHART)
	helm template test $(CHART) --set image.repository=registry.example.com/bridge,image.tag=canary,replicaCount=2,service.port=9443 > /dev/null
	helm template test $(CHART) --set image=legacy:dev,replicas=2 | grep -q 'image: "legacy:dev"'
	helm template test $(CHART) --set visitorCASecret=visitors --set gateway.clientSecret=upstream --set discovery.clientSecret= --set discovery.tokenSecret=discovery-token >/dev/null
	helm template test $(CHART) --set routing.mode=supervisor,supervisor.serviceDomain=services.internal,supervisor.caSecret=app-ca >/dev/null
	helm template test $(CHART) --set routing.mode=supervisor,supervisor.serviceDomain=services.internal,supervisor.caSecret=app-ca,supervisor.discovery.mode=snapshot >/dev/null
	! helm template test $(CHART) --set routing.mode=supervisor >/dev/null 2>&1

integration:
	go test -tags=integration -run '^TestEnvoy' -count=1 -v ./cmd/route-sync

binaries:
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -o .build/prebuilt-binaries/arm64/route-sync ./cmd/route-sync
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o .build/prebuilt-binaries/amd64/route-sync ./cmd/route-sync

image: binaries
	docker build --platform linux/$(ARCH) -t $(IMAGE) .
