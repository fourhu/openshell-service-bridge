package main

import (
	"crypto/sha256"
	"fmt"
)

// Never reuse a pool across installations. A lease renewal changes neither
// file. A delayed RDS update cannot send traffic to a replacement backend.
func (r route) cluster() string {
	if !r.address.IsValid() {
		return "tenant_gateway"
	}
	identity := r.host + "\x00" + r.address.String() + "\x00" + r.installation
	return fmt.Sprintf("supervisor_%x", sha256.Sum256([]byte(identity)))
}

func clusterSnapshot(services routes, ca string) ([]byte, string, map[string]bool, error) {
	resources := make([]object, 0, len(services))
	names := make(map[string]bool, len(services))
	for _, target := range sorted(services) {
		if !target.address.IsValid() {
			return nil, "", nil, fmt.Errorf("missing Supervisor address")
		}
		name := target.cluster()
		names[name] = true
		resources = append(resources, supervisorCluster(name, target, ca))
	}
	data, version, err := response(resources)
	return data, version, names, err
}

func supervisorCluster(name string, target route, ca string) object {
	const protocol = "envoy.extensions.upstreams.http.v3.HttpProtocolOptions"
	socket := object{"address": target.address.Addr().String(), "port_value": target.address.Port()}
	return object{
		"@type": "type.googleapis.com/envoy.config.cluster.v3.Cluster",
		"name":  name, "type": "STATIC", "connect_timeout": "5s",
		"load_assignment": object{
			"cluster_name": name,
			"endpoints":    []object{{"lb_endpoints": []object{{"endpoint": object{"address": object{"socket_address": socket}}}}}},
		},
		// Preserve HTTP/1.1 upgrades and HTTP/2 for services requiring it.
		"typed_extension_protocol_options": object{protocol: object{
			"@type":                          "type.googleapis.com/" + protocol,
			"use_downstream_protocol_config": object{"http_protocol_options": object{}, "http2_protocol_options": object{}},
		}},
		"transport_socket": object{
			"name": "envoy.transport_sockets.tls",
			"typed_config": object{
				"@type": "type.googleapis.com/envoy.extensions.transport_sockets.tls.v3.UpstreamTlsContext",
				"sni":   target.host,
				"common_tls_context": object{
					"validation_context": object{
						"trusted_ca":                    object{"filename": ca},
						"match_typed_subject_alt_names": []object{{"san_type": "DNS", "matcher": object{"exact": target.host}}},
					},
				},
			},
		},
	}
}
