package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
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

func reject(prefix string) object {
	return object{"match": object{"prefix": prefix}, "direct_response": object{"status": 404}}
}

func snapshot(publicHost string, services routes) ([]byte, string, error) {
	groups := map[string]map[string]string{}
	var roots []string
	for key, host := range services {
		root := "/" + key.workspace + "/" + key.sandbox + "/"
		if groups[root] == nil {
			groups[root] = map[string]string{}
			roots = append(roots, root)
		}
		groups[root][key.service] = host
	}
	slices.Sort(roots)
	var rules []object
	for _, root := range roots {
		group := groups[root]
		var names []string
		for name := range group {
			if name != "" {
				names = append(names, name)
			}
		}
		slices.Sort(names)
		for _, name := range names {
			rules = append(rules, forward(root+"@"+name+"/", group[name]))
		}
		// Reserve the service segment even when the sandbox has a default service.
		rules = append(rules, reject(root+"@"))
		if host := group[""]; host != "" {
			rules = append(rules, forward(root, host))
		}
	}
	rules = append(rules, reject("/"))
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
