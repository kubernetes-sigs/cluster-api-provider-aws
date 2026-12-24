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

package ignition

import (
	"encoding/json"
	"testing"

	. "github.com/onsi/gomega"
)

func TestConfigJSONMatchesLegacyIgnitionTypes(t *testing.T) {
	g := NewWithT(t)

	config := &Config{
		Ignition: Ignition{
			Version: "2.3.0",
			Config: IgnitionConfig{
				Append: []ConfigReference{{Source: "s3://bucket/node/bootstrap-data"}},
			},
		},
	}

	got, err := json.Marshal(config)
	g.Expect(err).NotTo(HaveOccurred())

	// Output of github.com/coreos/ignition@v0.35.0 config/v2_3/types for the same config.
	want := `{"ignition":{"config":{"append":[{"source":"s3://bucket/node/bootstrap-data","verification":{}}]},"security":{"tls":{}},"timeouts":{},"version":"2.3.0"},"networkd":{},"passwd":{},"storage":{},"systemd":{}}`
	g.Expect(string(got)).To(Equal(want))
}
