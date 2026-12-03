/*
SPDX-FileCopyrightText: Red Hat

SPDX-License-Identifier: Apache-2.0
*/

package validation

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"

	ibibootstrap "github.com/openshift/image-based-install-operator/pkg/preparation/bootstrap"
	k8svalidation "k8s.io/apimachinery/pkg/util/validation"
)

// IBIPreProvisioningKey identifies preparation within hardware-management data.
const IBIPreProvisioningKey = "ibiPreProvisioning"

// These defaults match the IBI-O preparation API. Budgets include every attempt
// and backoff; hardware and normal cluster installation have separate budgets.
const (
	DefaultIBIPreProvisioningTimeout = time.Hour
	DefaultIBIPreProvisioningBackoff = 5 * time.Minute
)

const ibiPreProvisioningSchema = `{
  "type": "object",
  "additionalProperties": false,
  "properties": {
    "isoURL": {"type": "string", "minLength": 1},
    "isoDigest": {"type": "string", "pattern": "^sha256:[a-f0-9]{64}$"},
    "isoPreProvisioning": {
      "type": "object", "additionalProperties": false,
      "properties": {
        "protocolVersion": {"type": "integer", "minimum": 1},
        "bootstrapDigest": {"type": "string", "pattern": "^sha256:[a-f0-9]{64}$"}
      }
    },
    "isoServerCACertRef": {
      "type": "object", "additionalProperties": false,
      "properties": {"name": {"type": "string", "minLength": 1}}
    },
    "preProvisioningTimeout": {"type": "string", "minLength": 1},
    "maxRetries": {"type": "integer", "minimum": 0, "maximum": 10},
    "retryBackoff": {"type": "string", "minLength": 1}
  }
}`

// ValidateIBIPreProvisioning validates only the preparation configuration, not
// API objects. Partial defaults and request overrides are checked separately;
// complete must be true after merging, before allocating any hardware.
func ValidateIBIPreProvisioning(value any, complete bool) error {
	encoded, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("%s must be a JSON object", IBIPreProvisioningKey)
	}
	var config map[string]any
	if err := json.Unmarshal(encoded, &config); err != nil || config == nil {
		return fmt.Errorf("%s must be an object", IBIPreProvisioningKey)
	}
	var schema map[string]any
	if err := json.Unmarshal([]byte(ibiPreProvisioningSchema), &schema); err != nil {
		return fmt.Errorf("failed to decode IBI preparation schema: %w", err)
	}
	properties := schema["properties"].(map[string]any)
	if complete {
		schema["required"] = []any{"isoURL", "isoDigest", "isoPreProvisioning"}
		properties["isoPreProvisioning"].(map[string]any)["required"] = []any{"protocolVersion", "bootstrapDigest"}
		properties["isoServerCACertRef"].(map[string]any)["required"] = []any{"name"}
	}
	if err := ValidateJSONSchema(schema, config); err != nil {
		return fmt.Errorf("%s: %w", IBIPreProvisioningKey, err)
	}
	if raw, exists := config["isoURL"]; exists {
		text := raw.(string)
		parsed, err := url.Parse(text)
		if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil ||
			parsed.Fragment != "" || strings.ContainsAny(text, " \t\r\n") {
			// Do not echo the URL: rejected userinfo or query parameters can
			// contain credentials even though downloads do not accept them.
			return fmt.Errorf("%s.isoURL must be an absolute HTTPS URL without credentials, whitespace or a fragment", IBIPreProvisioningKey)
		}
	}
	if raw, exists := config["isoPreProvisioning"]; exists {
		capabilities := raw.(map[string]any)
		if version, exists := capabilities["protocolVersion"]; exists &&
			version.(float64) != float64(ibibootstrap.ProtocolVersion) {
			return fmt.Errorf("%s.isoPreProvisioning.protocolVersion is not supported by this controller", IBIPreProvisioningKey)
		}
	}
	if raw, exists := config["isoServerCACertRef"]; exists {
		if name, exists := raw.(map[string]any)["name"]; exists &&
			len(k8svalidation.IsDNS1123Subdomain(name.(string))) > 0 {
			return fmt.Errorf("%s.isoServerCACertRef.name must be a valid ConfigMap name", IBIPreProvisioningKey)
		}
	}
	for _, field := range []string{"preProvisioningTimeout", "retryBackoff"} {
		if raw, exists := config[field]; exists {
			duration, err := time.ParseDuration(raw.(string))
			if err != nil || duration < 0 || duration > 24*time.Hour ||
				(field == "preProvisioningTimeout" && duration == 0) {
				return fmt.Errorf("%s.%s must be a valid duration within the IBI-O limit of 24h; the attempt timeout must be positive", IBIPreProvisioningKey, field)
			}
		}
	}
	return nil
}

// IBIPreProvisioningBudget returns the fixed retry-policy budget, independent
// of hardware allocation, cleanup and normal cluster installation durations.
func IBIPreProvisioningBudget(config map[string]any) (time.Duration, error) {
	if err := ValidateIBIPreProvisioning(config, true); err != nil {
		return 0, err
	}
	encoded, err := json.Marshal(config)
	if err != nil {
		return 0, fmt.Errorf("failed to encode IBI preparation policy: %w", err)
	}
	var policy struct {
		Timeout string `json:"preProvisioningTimeout"`
		Backoff string `json:"retryBackoff"`
		Retries int    `json:"maxRetries"`
	}
	if err := json.Unmarshal(encoded, &policy); err != nil {
		return 0, fmt.Errorf("failed to decode IBI preparation policy: %w", err)
	}
	timeout, backoff := DefaultIBIPreProvisioningTimeout, DefaultIBIPreProvisioningBackoff
	if policy.Timeout != "" {
		timeout, _ = time.ParseDuration(policy.Timeout) // Validated above.
	}
	if policy.Backoff != "" {
		backoff, _ = time.ParseDuration(policy.Backoff) // Preserve an explicit zero.
	}
	return time.Duration(policy.Retries+1)*timeout + time.Duration(policy.Retries)*backoff, nil
}

// ValidateIBIPreProvisioningTemplateDefaults checks partial defaults and the
// explicitly permitted request overrides. The complete effective input is
// validated again before allocation.
func ValidateIBIPreProvisioningTemplateDefaults(defaults, parameterSchema map[string]any) error {
	properties, _ := parameterSchema["properties"].(map[string]any)
	hardwareSchema, _ := properties["hwMgmtParameters"].(map[string]any)
	hardwareProperties, _ := hardwareSchema["properties"].(map[string]any)
	var requestSchema map[string]any
	if raw, present := hardwareProperties[IBIPreProvisioningKey]; present {
		var ok bool
		requestSchema, ok = raw.(map[string]any)
		if !ok {
			return fmt.Errorf("ibiPreProvisioning request schema must be an object")
		}
	}
	if defaults != nil {
		if err := ValidateIBIPreProvisioning(defaults, false); err != nil {
			return err
		}
	}
	if requestSchema != nil {
		if requestSchema["type"] != "object" || requestSchema["additionalProperties"] != false {
			return fmt.Errorf("ibiPreProvisioning request schema must be an object with additionalProperties false")
		}
		for _, keyword := range []string{"$ref", "patternProperties", "additionalItems"} {
			if _, exists := requestSchema[keyword]; exists {
				return fmt.Errorf("ibiPreProvisioning request schema must not use %s", keyword)
			}
		}
		var allowed map[string]any
		if err := json.Unmarshal([]byte(ibiPreProvisioningSchema), &allowed); err != nil {
			return fmt.Errorf("decode preparation schema: %w", err)
		}
		properties, _ := requestSchema["properties"].(map[string]any)
		allowedProperties := allowed["properties"].(map[string]any)
		for name := range properties {
			if _, exists := allowedProperties[name]; !exists {
				return fmt.Errorf("ibiPreProvisioning request schema exposes unsupported field %s", name)
			}
		}
	}
	if defaults == nil {
		return nil
	}
	for _, path := range [][]string{{"isoURL"}, {"isoDigest"}, {"isoPreProvisioning", "protocolVersion"}, {"isoPreProvisioning", "bootstrapDigest"}} {
		if preparationDefaultHasPath(defaults, path) {
			continue
		}
		if !schemaRequiresField(parameterSchema, "hwMgmtParameters") || !schemaRequiresField(hardwareSchema, IBIPreProvisioningKey) {
			return fmt.Errorf("missing preparation defaults require hwMgmtParameters and ibiPreProvisioning in the ProvisioningRequest schema")
		}
		current := requestSchema
		for _, name := range path {
			if !schemaRequiresField(current, name) {
				return fmt.Errorf("ibiPreProvisioning.%s is missing from defaults and must be required by the ProvisioningRequest schema", strings.Join(path, "."))
			}
			properties, _ := current["properties"].(map[string]any)
			current, _ = properties[name].(map[string]any)
		}
	}
	return nil
}

func preparationDefaultHasPath(defaults map[string]any, path []string) bool {
	for i, key := range path {
		value, exists := defaults[key]
		if !exists {
			return false
		}
		if i == len(path)-1 {
			return true
		}
		defaults, _ = value.(map[string]any)
	}
	return false
}
