/*
SPDX-FileCopyrightText: Red Hat

SPDX-License-Identifier: Apache-2.0
*/

package controllers

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"

	provisioningv1alpha1 "github.com/openshift-kni/oran-o2ims/api/provisioning/v1alpha1"
	ibibootstrap "github.com/openshift/image-based-install-operator/pkg/preparation/bootstrap"
	"sigs.k8s.io/yaml"
)

// Freeze both the protocol and the exact generic assets. A resumed build reads
// these bytes and the serialized installer configuration, never current assets.
// The attempt-specific callback endpoint, CA, token and networking remain owned
// by IBI-O and are delivered later through its immutable configuration DataImage.
type seedGenerationISOBootstrap struct {
	Capabilities           provisioningv1alpha1.IBIPreProvisioningCapabilities `json:"capabilities"`
	IgnitionConfigOverride string                                              `json:"ignitionConfigOverride"`
}

func seedGenerationISORequestsPreparation(document *seedGenerationInputDocument) (bool, error) {
	if document == nil {
		return false, fmt.Errorf("live ISO input document is missing")
	}
	liveISO, exists := document.SeedGeneration["liveISO"]
	if !exists {
		return false, nil
	}
	config, ok := liveISO.(map[string]any)
	if !ok {
		return false, fmt.Errorf("frozen liveISO configuration is invalid")
	}
	raw, exists := config["preProvisioning"]
	if !exists {
		return false, nil
	}
	enabled, ok := raw.(bool)
	if !ok {
		return false, fmt.Errorf("liveISO.preProvisioning must be a boolean")
	}
	return enabled, nil
}

func seedGenerationISOBootstrapDigest(override string) string {
	sum := sha256.Sum256([]byte(override))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func freezeSeedGenerationISOBootstrap(document *seedGenerationInputDocument) error {
	enabled, err := seedGenerationISORequestsPreparation(document)
	if err != nil {
		return err
	}
	if !enabled || document.ISOBootstrap != nil {
		_, _, err := frozenSeedGenerationISOBootstrap(document)
		return err
	}
	content, err := ibibootstrap.IgnitionOverride()
	if err != nil {
		return fmt.Errorf("failed to generate IBI preparation bootstrap: %w", err)
	}
	override := string(content)
	document.ISOBootstrap = &seedGenerationISOBootstrap{
		Capabilities: provisioningv1alpha1.IBIPreProvisioningCapabilities{
			ProtocolVersion: ibibootstrap.ProtocolVersion,
			BootstrapDigest: seedGenerationISOBootstrapDigest(override),
		},
		IgnitionConfigOverride: override,
	}
	return nil
}

func frozenSeedGenerationISOBootstrap(document *seedGenerationInputDocument) (*seedGenerationISOBootstrap, bool, error) {
	enabled, err := seedGenerationISORequestsPreparation(document)
	if err != nil {
		return nil, false, err
	}
	bootstrap := document.ISOBootstrap
	if !enabled {
		if bootstrap != nil {
			return nil, false, fmt.Errorf("frozen ISO bootstrap exists without liveISO.preProvisioning")
		}
		return nil, false, nil
	}
	if bootstrap == nil || bootstrap.Capabilities.ProtocolVersion < 1 ||
		!json.Valid([]byte(bootstrap.IgnitionConfigOverride)) ||
		bootstrap.Capabilities.BootstrapDigest != seedGenerationISOBootstrapDigest(bootstrap.IgnitionConfigOverride) {
		return nil, false, fmt.Errorf("frozen IBI preparation bootstrap is missing or invalid")
	}
	// Do not compare against the currently linked protocol/assets. An operator
	// update must not rewrite a run that already has immutable build inputs.
	return bootstrap, true, nil
}

func validateSeedGenerationISOBootstrapConfig(snapshot *seedGenerationInputSnapshot) error {
	if snapshot == nil {
		return fmt.Errorf("live ISO input snapshot is missing")
	}
	bootstrap, enabled, err := frozenSeedGenerationISOBootstrap(snapshot.Document)
	if err != nil || !enabled {
		return err
	}
	pullSecret := snapshot.Secrets["pullSecret"]
	if pullSecret == nil {
		return fmt.Errorf("frozen ISO installer configuration is missing")
	}
	var config seedGenerationISOInstallationConfig
	if err := yaml.Unmarshal(pullSecret.Data[seedGenerationISOConfigKey], &config); err != nil {
		// The serialized configuration includes registry credentials. Avoid
		// including parser diagnostics or the original bytes in this error.
		return fmt.Errorf("frozen ISO installer configuration is invalid")
	}
	if config.IgnitionConfigOverride != bootstrap.IgnitionConfigOverride {
		return fmt.Errorf("frozen ISO installer configuration does not match its bootstrap")
	}
	return nil
}
