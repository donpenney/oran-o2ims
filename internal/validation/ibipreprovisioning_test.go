/*
SPDX-FileCopyrightText: Red Hat

SPDX-License-Identifier: Apache-2.0
*/

package validation

import (
	"encoding/json"
	"maps"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/gomega"
)

func validIBIPreProvisioningInput() map[string]any {
	return map[string]any{
		"isoURL":    "https://iso.example.com/seedgen/run-id/rhcos-ibi.iso",
		"isoDigest": "sha256:" + strings.Repeat("a", 64),
		"isoPreProvisioning": map[string]any{
			"protocolVersion": 1,
			"bootstrapDigest": "sha256:" + strings.Repeat("b", 64),
		},
	}
}

func TestValidateIBIPreProvisioning(t *testing.T) {
	cases := []struct {
		name     string
		field    string
		value    any
		remove   bool
		contains string
	}{
		{name: "published ISO is accepted"},
		{name: "missing URL", field: "isoURL", remove: true, contains: "isoURL is required"},
		{name: "missing digest", field: "isoDigest", remove: true, contains: "isoDigest is required"},
		{name: "missing capabilities", field: "isoPreProvisioning", remove: true, contains: "isoPreProvisioning is required"},
		{name: "insecure URL", field: "isoURL", value: "http://iso.example.com/ibi.iso", contains: "absolute HTTPS URL"},
		{name: "URL without host", field: "isoURL", value: "https:///ibi.iso", contains: "absolute HTTPS URL"},
		{name: "URL userinfo", field: "isoURL", value: "https://user:private-password@iso.example.com/ibi.iso", contains: "without credentials"},
		{name: "URL fragment", field: "isoURL", value: "https://iso.example.com/ibi.iso#different", contains: "fragment"},
		{name: "malformed port", field: "isoURL", value: "https://iso.example.com:wrong/ibi.iso", contains: "absolute HTTPS URL"},
		{name: "whitespace", field: "isoURL", value: "https://iso.example.com/ibi file.iso", contains: "whitespace"},
		{name: "non-string URL", field: "isoURL", value: 42, contains: "isoURL"},
		{name: "empty URL", field: "isoURL", value: "", contains: "isoURL"},
		{name: "IPv6 source", field: "isoURL", value: "https://[2001:db8::1]:10443/ibi.iso"},
		{name: "malformed digest", field: "isoDigest", value: "sha256:bad", contains: "isoDigest"},
		{name: "missing protocol", field: "isoPreProvisioning", value: map[string]any{"bootstrapDigest": "sha256:" + strings.Repeat("a", 64)}, contains: "protocolVersion is required"},
		{name: "missing bootstrap digest", field: "isoPreProvisioning", value: map[string]any{"protocolVersion": 1}, contains: "bootstrapDigest is required"},
		{name: "future protocol", field: "isoPreProvisioning", value: map[string]any{"protocolVersion": 2, "bootstrapDigest": "sha256:" + strings.Repeat("a", 64)}, contains: "not supported"},
		{name: "fractional protocol", field: "isoPreProvisioning", value: map[string]any{"protocolVersion": 1.5, "bootstrapDigest": "sha256:" + strings.Repeat("a", 64)}, contains: "protocolVersion"},
		{name: "invalid bootstrap digest", field: "isoPreProvisioning", value: map[string]any{"protocolVersion": 1, "bootstrapDigest": "not-a-digest"}, contains: "bootstrapDigest"},
		{name: "null preparation capabilities", field: "isoPreProvisioning", contains: "isoPreProvisioning"},
		{name: "callback cannot be overridden", field: "callbackBaseURL", value: "https://other.example.com", contains: "callbackBaseURL"},
		{name: "valid CA reference", field: "isoServerCACertRef", value: map[string]any{"name": "iso-ca"}},
		{name: "CA namespace cannot be redirected", field: "isoServerCACertRef", value: map[string]any{"name": "iso-ca", "namespace": "other"}, contains: "namespace"},
		{name: "CA name required", field: "isoServerCACertRef", value: map[string]any{}, contains: "name is required"},
		{name: "invalid CA name", field: "isoServerCACertRef", value: map[string]any{"name": "Invalid/Name"}, contains: "valid ConfigMap name"},
		{name: "null CA reference", field: "isoServerCACertRef", contains: "isoServerCACertRef"},
		{name: "default retries", field: "maxRetries", value: 0},
		{name: "maximum retries", field: "maxRetries", value: 10},
		{name: "negative retries", field: "maxRetries", value: -1, contains: "maxRetries"},
		{name: "excessive retries", field: "maxRetries", value: 11, contains: "maxRetries"},
		{name: "fractional retries", field: "maxRetries", value: 0.5, contains: "maxRetries"},
		{name: "maximum attempt", field: "preProvisioningTimeout", value: "24h"},
		{name: "zero attempt", field: "preProvisioningTimeout", value: "0s", contains: "must be positive"},
		{name: "negative attempt", field: "preProvisioningTimeout", value: "-1m", contains: "valid duration"},
		{name: "excessive attempt", field: "preProvisioningTimeout", value: "24h1s", contains: "24h"},
		{name: "invalid attempt", field: "preProvisioningTimeout", value: "later", contains: "valid duration"},
		{name: "zero backoff is explicit", field: "retryBackoff", value: "0s"},
		{name: "maximum backoff", field: "retryBackoff", value: "24h"},
		{name: "negative backoff", field: "retryBackoff", value: "-1s", contains: "valid duration"},
		{name: "excessive backoff", field: "retryBackoff", value: "25h", contains: "24h"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			config := validIBIPreProvisioningInput()
			if tc.field != "" {
				if tc.remove {
					delete(config, tc.field)
				} else {
					config[tc.field] = tc.value
				}
			}
			err := ValidateIBIPreProvisioning(config, true)
			if tc.contains == "" {
				g.Expect(err).ToNot(HaveOccurred())
			} else {
				g.Expect(err).To(MatchError(ContainSubstring(tc.contains)))
				g.Expect(err.Error()).ToNot(ContainSubstring("private-password"))
			}
		})
	}
}

func TestIBIPreProvisioningPartialInput(t *testing.T) {
	g := NewWithT(t)
	for _, config := range []map[string]any{
		{},
		{"preProvisioningTimeout": "2h"},
		{"isoURL": "https://mirror.example.com/ibi.iso"},
		{"isoPreProvisioning": map[string]any{"protocolVersion": 1}},
	} {
		g.Expect(ValidateIBIPreProvisioning(config, false)).ToNot(HaveOccurred())
		g.Expect(ValidateIBIPreProvisioning(config, true)).To(HaveOccurred())
	}
	for _, value := range []any{nil, false, "disabled", []any{}, make(chan int)} {
		g.Expect(ValidateIBIPreProvisioning(value, false)).To(HaveOccurred())
	}
	// Validation owns no input state: merging callers can safely retain defaults.
	config := validIBIPreProvisioningInput()
	before := maps.Clone(config)
	g.Expect(ValidateIBIPreProvisioning(config, true)).ToNot(HaveOccurred())
	g.Expect(config).To(Equal(before))
}

func TestIBIPreProvisioningBudget(t *testing.T) {
	cases := []struct {
		name     string
		override map[string]any
		expected time.Duration
	}{
		{name: "default single attempt", expected: time.Hour},
		{name: "default backoffs", override: map[string]any{"maxRetries": 2}, expected: 3*time.Hour + 10*time.Minute},
		{name: "explicit zero backoff", override: map[string]any{"maxRetries": 2, "retryBackoff": "0s"}, expected: 3 * time.Hour},
		{name: "custom bounded policy", override: map[string]any{"maxRetries": float64(2), "preProvisioningTimeout": "40m", "retryBackoff": "15s"}, expected: 2*time.Hour + 30*time.Second},
		{name: "maximum policy does not overflow", override: map[string]any{"maxRetries": 10, "preProvisioningTimeout": "24h", "retryBackoff": "24h"}, expected: 21 * 24 * time.Hour},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			config := validIBIPreProvisioningInput()
			maps.Copy(config, tc.override)
			budget, err := IBIPreProvisioningBudget(config)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(budget).To(Equal(tc.expected))
		})
	}
	g := NewWithT(t)
	config := validIBIPreProvisioningInput()
	config["retryBackoff"] = "-5m"
	_, err := IBIPreProvisioningBudget(config)
	g.Expect(err).To(HaveOccurred())
}

func TestIBIPreProvisioningTemplateDefaults(t *testing.T) {
	const supportedSchema = `{
  "type": "object",
  "required": [
    "hwMgmtParameters"
  ],
  "properties": {
    "hwMgmtParameters": {
      "type": "object",
      "required": [
        "ibiPreProvisioning"
      ],
      "properties": {
        "ibiPreProvisioning": {
          "type": "object",
          "additionalProperties": false,
          "required": [
            "isoURL",
            "isoDigest",
            "isoPreProvisioning"
          ],
          "properties": {
            "isoURL": {
              "type": "string"
            },
            "isoDigest": {
              "type": "string"
            },
            "isoPreProvisioning": {
              "type": "object",
              "required": [
                "protocolVersion",
                "bootstrapDigest"
              ],
              "properties": {
                "protocolVersion": {
                  "type": "integer"
                },
                "bootstrapDigest": {
                  "type": "string"
                }
              }
            }
          }
        }
      }
    }
  }
}`
	for _, tc := range []struct {
		name     string
		defaults map[string]any
		edit     func(map[string]any)
		want     string
	}{
		{name: "complete defaults need no overrides", defaults: validIBIPreProvisioningInput()},
		{name: "partial defaults require explicit overrides", defaults: map[string]any{"preProvisioningTimeout": "1h"}},
		{name: "request-only opt in"},
		{name: "absent preparation"},
		{name: "missing hardware parent", defaults: map[string]any{}, edit: func(s map[string]any) { delete(s, "required") }, want: "require hwMgmtParameters"},
		{name: "missing artifact requirement", defaults: map[string]any{}, edit: func(s map[string]any) { prepSchemaForTest(s)["required"] = []any{"isoURL"} }, want: "isoDigest"},
		{name: "unbounded overrides", edit: func(s map[string]any) { delete(prepSchemaForTest(s), "additionalProperties") }, want: "additionalProperties false"},
		{name: "unsupported override", edit: func(s map[string]any) {
			prepSchemaForTest(s)["properties"].(map[string]any)["callbackURL"] = map[string]any{"type": "string"}
		}, want: "unsupported field callbackURL"},
		{name: "indirect schema", edit: func(s map[string]any) { prepSchemaForTest(s)["$ref"] = "#/definitions/preparation" }, want: "must not use $ref"},
		{name: "invalid defaults", defaults: map[string]any{"isoURL": "http://example.com/iso"}, want: "HTTPS"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			var schema map[string]any
			if tc.name != "absent preparation" && tc.name != "complete defaults need no overrides" {
				g.Expect(json.Unmarshal([]byte(supportedSchema), &schema)).To(Succeed())
			}
			if tc.edit != nil {
				tc.edit(schema)
			}
			err := ValidateIBIPreProvisioningTemplateDefaults(tc.defaults, schema)
			if tc.want == "" {
				g.Expect(err).ToNot(HaveOccurred())
			} else {
				g.Expect(err).To(MatchError(ContainSubstring(tc.want)))
			}
		})
	}
}

func prepSchemaForTest(schema map[string]any) map[string]any {
	return schema["properties"].(map[string]any)["hwMgmtParameters"].(map[string]any)["properties"].(map[string]any)[IBIPreProvisioningKey].(map[string]any)
}
