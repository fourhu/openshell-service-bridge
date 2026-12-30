package main

import (
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"
)

const (
	checksHost = "checks-bridge.sre-bridge.svc.cluster.local"
	operatorID = "spiffe://sre.internal/ns/sre-checks/sa/holmes-operator"
	query      = "Check payments availability over the last hour. Report missing evidence."
	smoke      = `{"name":"sre-checks/cluster-d--smoke","namespace":"sre-checks","query":"` + query + `","timeout":180,"mode":"monitor","destinations":[]}`
	scheduled  = "daily-health-20261229-020000-a1b2c3"
)

func fixturePolicy() *checksPolicy {
	return &checksPolicy{PublisherVerified: true, Namespace: "sre-checks", ClientURI: operatorID, Service: "holmes", Targets: map[string]map[string]task{
		"cluster-d": {"smoke": {Query: query}, "daily-health": {Query: query, Scheduled: true}},
		"cluster-e": {"smoke": {Query: query, Model: "approved"}},
	}}
}

func TestAuthorize(t *testing.T) {
	p := fixturePolicy()
	if err := p.validate(); err != nil {
		t.Fatal(err)
	}
	replace := func(a, b string) string { return strings.Replace(smoke, a, b, 1) }
	for _, body := range []string{smoke, replace("smoke", scheduled), replace("180", "1"), smoke + strings.Repeat(" ", maxBody-len(smoke))} {
		if alias, ok := p.authorize([]byte(body)); !ok || alias != "cluster-d" {
			t.Fatal("denied valid request")
		}
	}
	e := replace("cluster-d", "cluster-e")
	if alias, ok := p.authorize([]byte("{\"model\":\"approved\"," + e[1:])); !ok || alias != "cluster-e" {
		t.Fatal("denied approved model")
	}
	for _, body := range []string{
		e, smoke + "{}", smoke + "!", smoke + strings.Repeat(" ", maxBody), smoke[:len(smoke)-1], "[]", "null",
		replace("name", "Name"), replace("\"sre-checks/cluster-d--smoke\"", "null"),
		replace("{", "{\"name\":1,"), replace("{", "{\"na\\u006de\":\"x\","), replace("{", "{\"namespace\":true,"),
		replace("{", "{\"url\":\"https://example.com\","), replace("{", "{\"model\":\"other\","),
		replace("sre-checks/", "other/"), replace("sre-checks/", "sre-checks/a/"), replace("namespace", "x"), replace(":\"sre-checks\"", ":\"other\""),
		replace("cluster-d", "cluster-f"), replace("--", "-"), replace("--", "---"), replace("smoke", "x--smoke"),
		replace("smoke", "daily-health"), replace("smoke", "smoke-20261229-020000-a1b2c3"),
		replace("smoke", "daily-health-20260229-020000-a1b2c3"), replace("smoke", "daily-health-20261229-240000-a1b2c3"),
		replace("smoke", "daily-health-20261229-020000-A1B2C3"),
		replace("180", "181"), replace("180", "1.0"), replace("180", "0"), replace("180", "\"1\""),
		replace(query, "other"), replace(query, "\xff"), replace(query, "\\ud800"), replace("monitor", "remediate"),
		replace("[]", "[{}]"), replace("[]", "null"), replace("[]", "{}"), replace(",\"destinations\":[]", ""),
	} {
		if _, ok := p.authorize([]byte(body)); ok {
			t.Fatalf("allowed invalid request %.220s", body)
		}
	}
}

func TestChecksPolicy(t *testing.T) {
	for _, change := range []func(*checksPolicy){
		func(p *checksPolicy) { p.PublisherVerified = false },
		func(p *checksPolicy) { p.Service = "" },
		func(p *checksPolicy) { p.ClientURI += "*" },
		func(p *checksPolicy) { p.Namespace = "other" },
		func(p *checksPolicy) { p.Targets = nil },
		func(p *checksPolicy) { p.Targets["a--b"] = p.Targets["cluster-d"] },
		func(p *checksPolicy) { p.Targets["cluster-d"][scheduled] = task{Query: query} },
		func(p *checksPolicy) {
			p.Targets["cluster-d"][strings.Repeat("a", 35)] = task{Scheduled: true, Query: query}
		},
	} {
		p := fixturePolicy()
		change(p)
		if p.validate() == nil {
			t.Fatal("accepted invalid policy")
		}
	}
}

func TestChecksHTTP(t *testing.T) {
	h := newChecksHandler(config{publicHost: checksHost, workspaces: []string{"sre"}, checks: fixturePolicy()}, "")
	key := endpoint{"sre", "cluster-d", "holmes"}
	h.current.Store(&checksView{routes{key: {expires: time.Now().Add(-time.Second)}}, time.Now().Add(time.Hour)})
	for _, tc := range []struct {
		key, value string
		code       int
	}{
		{"", "", 404}, {"Content-Encoding", "gzip", 400}, {"Content-Type", "application/json", 400}, {"Upgrade", "websocket", 400},
		{"Connection", "upgrade", 400}, {"X-API-Key", "second", 400}, {"Trailer", "name", 400}, {"Expect", "100-continue", 400},
	} {
		req := httptest.NewRequest("POST", checksPath, strings.NewReader(smoke))
		req.Host = checksHost
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-API-Key", "fixture")
		if tc.key != "" {
			req.Header.Add(tc.key, tc.value)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != tc.code {
			t.Errorf("%q got %d want %d", tc.key, w.Code, tc.code)
		}
	}
}

func TestChecksRoutes(t *testing.T) {
	k := endpoint{"sre", "cluster-d", "holmes"}
	r := route{host: "b7n4q2km5w3ty6xz.apps.internal", address: netip.MustParseAddrPort("10.0.0.1:9443"), installation: "a"}
	data, version, err := checksSnapshot("", routes{k: r})
	if err != nil || !strings.Contains(string(data), r.cluster()) || !strings.Contains(string(data), r.host) ||
		!strings.Contains(string(data), checksPath) || strings.Contains(string(data), "prefix_rewrite") {
		t.Fatalf("%s %v", data, err)
	}
	old := checksAuthority(k, r)
	r.installation = "b"
	_, next, _ := checksSnapshot("", routes{k: r})
	if old == checksAuthority(k, r) || next == version {
		t.Fatal("reused old installation")
	}
}
