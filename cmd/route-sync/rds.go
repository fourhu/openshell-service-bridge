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

func forward(prefix, host string) object {
	return object{
		"match": object{"prefix": prefix},
		"route": object{
			"cluster":              "tenant_gateway",
			"prefix_rewrite":       "/",
			"host_rewrite_literal": host,
			"timeout":              "0s",
		},
	}
}

func snapshot(publicHost string, services routes) ([]byte, string, error) {
	rules := make([]object, 0, len(services)+1)
	for _, host := range slices.Sorted(maps.Values(services)) {
		// gatewayHost validates exactly one label before the configured domain.
		// Keep that label intact for both readable and hashed Gateway URLs.
		serviceLabel, _, _ := strings.Cut(host, ".")
		rules = append(rules, forward("/"+serviceLabel+"/", host))
	}
	rules = append(rules, object{
		"match":           object{"prefix": "/"},
		"direct_response": object{"status": 404},
	})
	resource := object{
		"@type":         "type.googleapis.com/envoy.config.route.v3.RouteConfiguration",
		"name":          "sandbox_services",
		"virtual_hosts": []object{{"name": "apps", "domains": []string{publicHost}, "routes": rules}},
	}
	data, err := json.Marshal(resource)
	if err != nil {
		return nil, "", err
	}
	version := fmt.Sprintf("%x", sha256.Sum256(data))
	response, err := json.Marshal(object{"version_info": version, "resources": []json.RawMessage{data}})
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
