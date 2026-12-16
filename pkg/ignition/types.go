/*
Copyright 2026 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package ignition provides the subset of the Ignition spec 2.x schema that
// CAPA needs to build the user data that points instances at the real
// Ignition config in S3.
//
// It replaces github.com/coreos/ignition/config/v2_3/types. That module is
// unmaintained, cannot be upgraded past v0.35.0 (spec 2.x types are not part
// of github.com/coreos/ignition/v2) and is flagged by GO-2022-0451.
//
// The JSON produced by these types must stay byte-identical to the legacy
// package: the launch template user data is hashed, so any change creates a
// new launch template version and triggers an instance refresh.
package ignition

// Config is the top-level Ignition spec 2.x configuration.
type Config struct {
	Ignition Ignition `json:"ignition"`
	Networkd Networkd `json:"networkd"`
	Passwd   Passwd   `json:"passwd"`
	Storage  Storage  `json:"storage"`
	Systemd  Systemd  `json:"systemd"`
}

// Ignition holds the Ignition metadata and the configs to fetch.
type Ignition struct {
	Config   IgnitionConfig `json:"config"`
	Security Security       `json:"security"`
	Timeouts Timeouts       `json:"timeouts"`
	Version  string         `json:"version,omitempty"`
}

// IgnitionConfig lists remote configs to append.
type IgnitionConfig struct {
	Append []ConfigReference `json:"append,omitempty"`
}

// ConfigReference points at a remote Ignition config.
type ConfigReference struct {
	Source       string       `json:"source"`
	Verification Verification `json:"verification"`
}

// Security holds TLS settings. CAPA never sets any.
type Security struct {
	TLS TLS `json:"tls"`
}

// The types below are always empty in CAPA output but are kept so the
// serialized JSON matches the legacy package.

// TLS holds certificate authorities. Always empty.
type TLS struct{}

// Timeouts holds HTTP timeouts. Always empty.
type Timeouts struct{}

// Verification holds the config hash. Always empty.
type Verification struct{}

// Networkd holds networkd units. Always empty.
type Networkd struct{}

// Passwd holds users and groups. Always empty.
type Passwd struct{}

// Storage holds disks and files. Always empty.
type Storage struct{}

// Systemd holds systemd units. Always empty.
type Systemd struct{}
