package main

import (
	_ "embed"
	"encoding/json"
)

const omcResourcePath = "/v0/resource/plugins/" + pluginStoreID + "/omc.json"

// omcDescriptorJSON is public, build-bound documentation, never runtime state.
// Release packaging copies this same file without reserializing it.
//
//go:embed assets/omc.json
var omcDescriptorJSON string

// The embedded descriptor is the sole version source for ABI and packaging.
func descriptorVersion() string {
	var meta struct {
		Version string `json:"plugin_version"`
	}
	if json.Unmarshal([]byte(omcDescriptorJSON), &meta) != nil || meta.Version == "" {
		return "dev"
	}
	return meta.Version
}
