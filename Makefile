CHART := charts/openshell-service-bridge

CHECKS := helm template checks-bridge $(CHART) -n sre-bridge -f examples/checks/values.yaml

IMAGE ?= openshell-service-bridge:0.2.0
ARCH ?= $(shell go env GOARCH)

.PHONY: test integration binaries image

test:
	@unformatted="$$(gofmt -l cmd)" || exit 1; \
	if [ -n "$$unformatted" ]; then echo "Run gofmt on these files"; echo "$$unformatted"; exit 1; fi
	go mod tidy -diff
	go vet -tags=integration ./...
	go test -race ./...
	helm lint $(CHART)
	helm template test $(CHART) --set visitorCASecret=visitors --set gateway.clientSecret=upstream --set discovery.clientSecret= --set discovery.tokenSecret=discovery-token >/dev/null
	helm template test $(CHART) --set routing.mode=supervisor,supervisor.serviceDomain=services.internal,supervisor.caSecret=app-ca >/dev/null
	helm template test $(CHART) --set routing.mode=supervisor,supervisor.serviceDomain=services.internal,supervisor.caSecret=app-ca,supervisor.discovery.mode=snapshot >/dev/null
	! helm template test $(CHART) --set routing.mode=supervisor >/dev/null 2>&1
	$(CHECKS) --set checks.publisherVerified=true >/dev/null
	$(CHECKS) --set checks.publisherVerified=true,routing.mode=supervisor,supervisor.serviceDomain=services.internal,supervisor.caSecret=app-ca >/dev/null
	! $(CHECKS) >/dev/null 2>&1
	! $(CHECKS) --set checks.publisherVerified=true,visitorCASecret= >/dev/null 2>&1
	! $(CHECKS) --set checks.publisherVerified=true,gateway.clientSecret= >/dev/null 2>&1
	! $(CHECKS) --set checks.publisherVerified=true,checks.targets.bad--alias.smoke.query=test,checks.targets.bad--alias.smoke.scheduled=false >/dev/null 2>&1
	! $(CHECKS) --set checks.publisherVerified=true,workspaces[1]=other >/dev/null 2>&1

integration:
	go test -tags=integration -run '^TestEnvoy' -count=1 -v ./cmd/route-sync

binaries:
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -o .build/prebuilt-binaries/arm64/route-sync ./cmd/route-sync
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o .build/prebuilt-binaries/amd64/route-sync ./cmd/route-sync

image: binaries
	docker build --platform linux/$(ARCH) -t $(IMAGE) .
