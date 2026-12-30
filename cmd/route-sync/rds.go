package main

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

type object = map[string]any

func forward(prefix string, target route) object {
	return object{
		"match": object{"prefix": prefix},
		"route": object{
			"cluster":              target.cluster(),
			"prefix_rewrite":       "/",
			"host_rewrite_literal": target.host,
			"timeout":              "0s",
		},
	}
}

func sorted(services routes) []route {
	return slices.SortedFunc(maps.Values(services), func(a, b route) int { return strings.Compare(a.host, b.host) })
}

// Bind the private authority to the discovered endpoint AND upstream. A stale
// RDS file cannot match a different installation while an update is loading.
func checksAuthority(k endpoint, r route) string {
	identity := strings.Join([]string{k.workspace, k.sandbox, k.service, r.host, r.cluster()}, "\x00")
	return fmt.Sprintf("%x.checks", sha256.Sum256([]byte(identity)))
}

func checksSnapshot(_ string, services routes) ([]byte, string, error) {
	keys := slices.SortedFunc(maps.Keys(services), func(a, b endpoint) int {
		return cmp.Or(strings.Compare(a.workspace, b.workspace), strings.Compare(a.sandbox, b.sandbox), strings.Compare(a.service, b.service))
	})
	hosts := make([]object, 0, len(keys))
	for _, k := range keys {
		r := services[k]
		authority := checksAuthority(k, r)
		hosts = append(hosts, object{"name": authority, "domains": []string{authority}, "routes": []object{{
			"match": object{"path": checksPath, "headers": []object{
				{"name": ":method", "string_match": object{"exact": "POST"}},
				{"name": ":path", "string_match": object{"exact": checksPath}},
			}},
			"route": object{"cluster": r.cluster(), "host_rewrite_literal": r.host, "timeout": "210s"},
		}}})
	}
	return routeResponse("checks", hosts)
}

func snapshot(publicHost string, services routes) ([]byte, string, error) {
	rules := make([]object, 0, len(services)+1)
	for _, target := range sorted(services) {
		// Keep both readable and hashed service labels intact.
		serviceLabel, _, _ := strings.Cut(target.host, ".")
		rules = append(rules, forward("/"+serviceLabel+"/", target))
	}
	rules = append(rules, object{
		"match":           object{"prefix": "/"},
		"direct_response": object{"status": 404},
	})
	return routeResponse("sandbox_services", []object{{"name": "apps", "domains": []string{publicHost}, "routes": rules}})
}

func routeResponse(name string, hosts []object) ([]byte, string, error) {
	resource := object{
		"@type": "type.googleapis.com/envoy.config.route.v3.RouteConfiguration",
		"name":  name,
		// CDS and RDS files can load in either order. A missing immutable
		// cluster fails closed until Envoy activates it.
		"validate_clusters": false,
		"virtual_hosts":     hosts,
	}
	return response([]object{resource})
}

func response(resources []object) ([]byte, string, error) {
	data, err := json.Marshal(resources)
	if err != nil {
		return nil, "", err
	}
	version := fmt.Sprintf("%x", sha256.Sum256(data))
	response, err := json.Marshal(object{"version_info": version, "resources": json.RawMessage(data)})
	return response, version, err
}

func publish(path string, data []byte) error {
	if old, err := os.ReadFile(path); err == nil && bytes.Equal(old, data) {
		return nil
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".routes-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Chmod(f.Name(), 0644); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
