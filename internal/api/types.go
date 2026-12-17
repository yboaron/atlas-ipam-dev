package api

import "time"

// Wire types, hand-written to match api/openapi.yaml.

type registerRequest struct {
	Subnets        []string `json:"subnets"`
	ExcludeIPs     []string `json:"exclude_ips,omitempty"`
	ExcludeSubnets []string `json:"exclude_subnets,omitempty"`
}

type allocateRequest struct {
	WorkloadID   string            `json:"workload_id"`
	Owner        string            `json:"owner,omitempty"`
	RequestedIPs []string          `json:"requested_ips,omitempty"`
	Metadata     map[string]string `json:"metadata,omitempty"`
}

type reference struct {
	WorkloadID  string    `json:"workload_id"`
	Cluster     string    `json:"cluster"`
	AllocatedAt time.Time `json:"allocated_at"`
}

type allocation struct {
	WorkloadID string      `json:"workload_id"`
	Network    string      `json:"network,omitempty"`
	IPs        []string    `json:"ips"`
	Owner      string      `json:"owner,omitempty"`
	References []reference `json:"references"`
}

type allocationList struct {
	References []allocation `json:"references"`
	Continue   string       `json:"continue"`
}

type poolUsageByFamily struct {
	Allocated uint64  `json:"allocated"`
	Available *uint64 `json:"available,omitempty"`
}

type pool struct {
	Subnets []string                     `json:"subnets"`
	Usage   map[string]poolUsageByFamily `json:"usage"`
}

type status struct {
	Ready                bool            `json:"ready"`
	APIVersion           string          `json:"api_version"`
	SupportedAPIVersions []string        `json:"supported_api_versions"`
	Capabilities         []string        `json:"capabilities"`
	Pools                map[string]pool `json:"pools"`
}

// problem is an RFC 9457 problem document.
type problem struct {
	Type     string `json:"type"`
	Title    string `json:"title"`
	Status   int    `json:"status"`
	Detail   string `json:"detail,omitempty"`
	Instance string `json:"instance,omitempty"`
}
