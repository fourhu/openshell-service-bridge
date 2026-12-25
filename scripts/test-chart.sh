#!/usr/bin/env bash
# Verify admission and rendered resources with Helm 3 and yq 4.
set -euo pipefail
chart=${1:-charts/openshell-service-bridge}
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
manifest=$work/manifest.yaml
render() {
  helm template check "$chart" "$@" > "$manifest"
}
expect() {
  yq ea -e "$1" "$manifest" >/dev/null || { echo "Chart assertion failed: $1" >&2; exit 1; }
}
reject() {
  local reason=$1
  shift
  if render "$@" 2>"$work/error"; then
    echo "Unexpectedly accepted $*" >&2
    exit 1
  fi
  grep -F "$reason" "$work/error" >/dev/null || { cat "$work/error" >&2; exit 1; }
}

render
expect 'select(.kind == "ConfigMap") | .data."envoy.yaml" | contains("envoy.filters.http.lua")'
expect 'select(.kind == "NetworkPolicy") | (.spec.ingress | length) == 0'
expect '[select(.kind == "PodDisruptionBudget")] | length == 0'
expect 'select(.kind == "Deployment") | .spec.template.spec.terminationGracePeriodSeconds == 25'
expect 'select(.kind == "Deployment") | .spec.template.spec.containers[] | select(.name == "envoy") | .lifecycle.preStop.exec.command[1] == "--drain=20s"'

expect 'select(.kind == "ConfigMap") | .data."envoy.yaml" | contains("function envoy_on_response(handle)")'
render --set routing.rewriteRedirects=false
expect 'select(.kind == "ConfigMap") | .data."envoy.yaml" | contains("local rewrite_redirects = false")'
expect 'select(.kind == "ConfigMap") | .data."envoy.yaml" | contains("scopeCookies(h, prefix)")'

cat > "$work/peers.yaml" <<'YAML'
replicaCount: 2
networkPolicy:
  allowedFrom:
    - namespaceSelector:
        matchLabels:
          kubernetes.io/metadata.name: edge
      podSelector:
        matchLabels:
          app: proxy
  metricsFrom:
    - podSelector:
        matchLabels:
          app: prometheus
YAML
render -f "$work/peers.yaml" --set routing.addressing=subdomain,drainSeconds=12
expect 'select(.kind == "ConfigMap") | .data."envoy.yaml" | contains("envoy.filters.http.lua") | not'
expect 'select(.kind == "NetworkPolicy") | .spec.ingress[0].ports[0].port == 8443 and .spec.ingress[1].ports[0].port == 8081'
expect 'select(.kind == "NetworkPolicy") | .spec.ingress[0].from[0].podSelector.matchLabels.app == "proxy"'
expect 'select(.kind == "PodDisruptionBudget") | .spec.minAvailable == 1 and .spec.selector.matchLabels."app.kubernetes.io/instance" == "check"'
expect 'select(.kind == "Deployment") | .spec.template.spec.topologySpreadConstraints[0].labelSelector.matchLabels."app.kubernetes.io/instance" == "check"'
expect 'select(.kind == "Deployment") | .spec.template.spec.terminationGracePeriodSeconds == 17'
expect 'select(.kind == "Deployment") | .spec.template.spec.containers[0].args[] | select(. == "--subdomains")'

direct='routing.mode=supervisor,supervisor.serviceDomain=services.internal,supervisor.caSecret=app-ca'
render --set "$direct,replicaCount=3"
reject '6 watches' --set "$direct,replicaCount=2,workspaces={dev,prod}"
reject '6 watches' --set "$direct,replicas=2,workspaces={dev,prod}"
reject '5 watches' --set "$direct,replicaCount=4"
reject 'positive maxSurge' --set rollingUpdate.maxSurge=0,rollingUpdate.maxUnavailable=0
render --set "$direct,replicaCount=2,workspaces={dev,prod},rollingUpdate.maxSurge=0,rollingUpdate.maxUnavailable=1"
expect 'select(.kind == "Deployment") | .spec.strategy.rollingUpdate.maxSurge == 0'
render --set "$direct,replicaCount=3,workspaces={dev,prod},supervisor.discovery.mode=snapshot,networkPolicy.enabled=false"
expect '[select(.kind == "NetworkPolicy")] | length == 0'
expect 'select(.kind == "Deployment") | .spec.template.spec.containers[0].args[] | select(. == "--snapshot-concurrency=1")'
