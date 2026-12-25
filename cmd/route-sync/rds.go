package main

import (
	"bytes"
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

func snapshot(publicHost string, services routes, subdomains bool) ([]byte, string, error) {
	hosts := []object{}
	rules := make([]object, 0, len(services)+1)
	for _, target := range sorted(services) {
		// Keep both readable and hashed service labels intact.
		serviceLabel, _, _ := strings.Cut(target.host, ".")
		if subdomains {
			hosts = append(hosts, object{"name": serviceLabel, "domains": []string{serviceLabel + "." + publicHost}, "routes": []object{forward("/", target)}})
		} else {
			prefix := "/" + serviceLabel
			rule := forward(prefix+"/", target)
			// Give prefix-aware apps a trusted mount point even when the
			// client supplied a conflicting X-Forwarded-Prefix header.
			rule["request_headers_to_add"] = []object{{
				"header":        object{"key": "x-forwarded-prefix", "value": prefix},
				"append_action": "OVERWRITE_IF_EXISTS_OR_ADD",
			}}
			// Bind redirects to the selected route, independent of client-supplied headers.
			rule["metadata"] = object{"filter_metadata": object{
				"envoy.filters.http.lua": object{"prefix": prefix, "public_host": publicHost},
			}}
			rules = append(rules, rule)
		}
	}
	rules = append(rules, object{
		"match":           object{"prefix": "/"},
		"direct_response": object{"status": 404},
	})
	if !subdomains {
		hosts = append(hosts, object{"name": "apps", "domains": []string{publicHost}, "routes": rules})
	} else {
		// Explicit fallback also keeps an empty initial configuration valid.
		hosts = append(hosts, object{"name": "_unknown", "domains": []string{"*"}, "routes": rules})
	}
	resource := object{
		"@type": "type.googleapis.com/envoy.config.route.v3.RouteConfiguration",
		"name":  "sandbox_services",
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
