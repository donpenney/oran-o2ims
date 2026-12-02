/*
SPDX-FileCopyrightText: Red Hat

SPDX-License-Identifier: Apache-2.0
*/

package controllers

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	provisioningv1alpha1 "github.com/openshift-kni/oran-o2ims/api/provisioning/v1alpha1"
	ibibootstrap "github.com/openshift/image-based-install-operator/pkg/preparation/bootstrap"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

func seedPreparationISOSnapshot(t *testing.T) (*provisioningv1alpha1.ProvisioningRequest, *seedGenerationInputSnapshot, *seedGenerationISOArtifact) {
	t.Helper()
	g := NewWithT(t)
	pr, snapshot, artifact := seedGenerationISOJobFixture(t, "")
	snapshot.Document.SeedGeneration["liveISO"].(map[string]any)["preProvisioning"] = true
	g.Expect(freezeSeedGenerationISOBootstrap(snapshot.Document)).To(Succeed())
	data, err := seedGenerationISOConfig(snapshot)
	g.Expect(err).ToNot(HaveOccurred())
	snapshot.Secrets["pullSecret"].Data[seedGenerationISOConfigKey] = data
	return pr, snapshot, artifact
}

func TestSeedGenerationISOBootstrapOptInAndSerialization(t *testing.T) {
	g := NewWithT(t)
	_, snapshot, _ := seedPreparationISOSnapshot(t)
	bootstrap := snapshot.Document.ISOBootstrap
	current, err := ibibootstrap.IgnitionOverride()
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(bootstrap.IgnitionConfigOverride).To(Equal(string(current)))
	g.Expect(bootstrap.Capabilities.ProtocolVersion).To(Equal(int32(ibibootstrap.ProtocolVersion)))
	g.Expect(bootstrap.Capabilities.BootstrapDigest).To(Equal(seedGenerationISOBootstrapDigest(string(current))))
	g.Expect(validateSeedGenerationISOBootstrapConfig(snapshot)).To(Succeed())

	var installer seedGenerationISOInstallationConfig
	g.Expect(yaml.Unmarshal(snapshot.Secrets["pullSecret"].Data[seedGenerationISOConfigKey], &installer)).To(Succeed())
	g.Expect(installer.IgnitionConfigOverride).To(Equal(string(current)))
	g.Expect(installer.SSHKey).To(Equal("ssh-ed25519 public-key"))
	g.Expect(installer.InstallationDisk).To(Equal("/dev/disk/by-id/example"))
	g.Expect(installer.AdditionalTrustBundle).To(Equal("CA-A\nCA-B\n"))
	g.Expect(installer.PullSecret).ToNot(BeEmpty())
	for _, perAttemptField := range []string{"callbackURL", "attemptID", "hostUID", "caBundle"} {
		g.Expect(bootstrap.IgnitionConfigOverride).ToNot(ContainSubstring(`"` + perAttemptField + `":`))
	}
}

func TestSeedGenerationISOBootstrapPreservesOrdinaryGeneration(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value any
	}{{"omitted", nil}, {"disabled", false}} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			_, snapshot := seedGenerationISOInputFixture()
			if tc.value != nil {
				snapshot.Document.SeedGeneration["liveISO"].(map[string]any)["preProvisioning"] = tc.value
			}
			g.Expect(freezeSeedGenerationISOBootstrap(snapshot.Document)).To(Succeed())
			g.Expect(snapshot.Document.ISOBootstrap).To(BeNil())
			data, err := seedGenerationISOConfig(snapshot)
			g.Expect(err).ToNot(HaveOccurred())
			var config map[string]any
			g.Expect(yaml.Unmarshal(data, &config)).To(Succeed())
			g.Expect(config).ToNot(HaveKey("ignitionConfigOverride"))
			g.Expect(validateSeedGenerationISOBootstrapConfig(snapshot)).To(Succeed())
		})
	}
}

func TestSeedGenerationISOBootstrapRejectsIncompleteFrozenInputs(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*seedGenerationInputSnapshot)
	}{
		{"missing document", func(s *seedGenerationInputSnapshot) { s.Document = nil }},
		{"invalid liveISO", func(s *seedGenerationInputSnapshot) { s.Document.SeedGeneration["liveISO"] = false }},
		{"invalid opt-in", func(s *seedGenerationInputSnapshot) {
			s.Document.SeedGeneration["liveISO"].(map[string]any)["preProvisioning"] = "true"
		}},
		{"missing opt-in", func(s *seedGenerationInputSnapshot) {
			delete(s.Document.SeedGeneration["liveISO"].(map[string]any), "preProvisioning")
		}},
		{"missing liveISO", func(s *seedGenerationInputSnapshot) { delete(s.Document.SeedGeneration, "liveISO") }},
		{"missing assets", func(s *seedGenerationInputSnapshot) { s.Document.ISOBootstrap = nil }},
		{"missing version", func(s *seedGenerationInputSnapshot) { s.Document.ISOBootstrap.Capabilities.ProtocolVersion = 0 }},
		{"changed digest", func(s *seedGenerationInputSnapshot) {
			s.Document.ISOBootstrap.Capabilities.BootstrapDigest = "sha256:" + strings.Repeat("a", 64)
		}},
		{"invalid JSON", func(s *seedGenerationInputSnapshot) {
			s.Document.ISOBootstrap.IgnitionConfigOverride = "invalid"
			s.Document.ISOBootstrap.Capabilities.BootstrapDigest = seedGenerationISOBootstrapDigest("invalid")
		}},
		{"missing installer config", func(s *seedGenerationInputSnapshot) { delete(s.Secrets, "pullSecret") }},
		{"invalid installer config", func(s *seedGenerationInputSnapshot) {
			s.Secrets["pullSecret"].Data[seedGenerationISOConfigKey] = []byte("ignitionConfigOverride: [")
		}},
		{"mismatched installer config", func(s *seedGenerationInputSnapshot) {
			s.Secrets["pullSecret"].Data[seedGenerationISOConfigKey] = []byte("pullSecret: do-not-log-this-credential\nignitionConfigOverride: '{}'")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			pr, snapshot, artifact := seedPreparationISOSnapshot(t)
			tc.change(snapshot)
			err := validateSeedGenerationISOBootstrapConfig(snapshot)
			g.Expect(err).To(HaveOccurred())
			g.Expect(err.Error()).ToNot(ContainSubstring("do-not-log-this-credential"))
			_, err = makeSeedGenerationISOJob(pr, snapshot, artifact, "example.test/release@sha256:"+strings.Repeat("a", 64), 3600)
			g.Expect(err).To(HaveOccurred())
		})
	}
}

func TestSeedGenerationISOBootstrapSnapshotResumesExactAssets(t *testing.T) {
	g, ctx := NewWithT(t), context.Background()
	pr, snapshot, artifact := seedPreparationISOSnapshot(t)
	document := snapshot.Document
	document.ClusterTemplateName, document.ClusterTemplateNamespace = "seed-template", "templates"
	// Model a frozen asset revision different from the currently linked package.
	// A later operator must retain this exact input and its recorded protocol.
	document.ISOBootstrap.IgnitionConfigOverride += "\n"
	document.ISOBootstrap.Capabilities.ProtocolVersion++
	document.ISOBootstrap.Capabilities.BootstrapDigest = seedGenerationISOBootstrapDigest(document.ISOBootstrap.IgnitionConfigOverride)
	frozen := *document.ISOBootstrap
	g.Expect(freezeSeedGenerationISOBootstrap(document)).To(Succeed())
	g.Expect(*document.ISOBootstrap).To(Equal(frozen))
	data, err := seedGenerationISOConfig(snapshot)
	g.Expect(err).ToNot(HaveOccurred())
	snapshot.Secrets["pullSecret"].Data[seedGenerationISOConfigKey] = data
	cm, secrets, err := makeSeedGenerationSnapshotObjects(pr, document, map[string]map[string][]byte{
		"seedAuth": {seedGenerationAuthSecretKey: []byte(`{"auths":{}}`)}, "spokeKubeconfig": {"kubeconfig": []byte("test")},
		"pullSecret": snapshot.Secrets["pullSecret"].Data, "upload": snapshot.Secrets["upload"].Data,
	})
	g.Expect(err).ToNot(HaveOccurred())
	cm.UID = "config-uid"
	objects := []client.Object{pr, cm}
	for key, secret := range secrets {
		secret.UID = types.UID(key + "-uid")
		objects = append(objects, secret)
	}
	snapshot.ConfigMap, snapshot.Secrets = cm, secrets
	pr.Status.Extensions.ClusterDetails = &provisioningv1alpha1.ClusterDetails{
		SeedGenerationStatus: &provisioningv1alpha1.SeedGenerationStatus{InputSnapshotResourceUIDs: seedGenerationInputUIDs(snapshot)},
	}
	task := seedTestTask(pr, newSeedTestClient(t, objects...))
	// Discard the process-local inputs, then reload through the real snapshot path.
	document.ISOBootstrap = nil
	loaded, err := task.loadSeedGenerationInputSnapshot(ctx)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(*loaded.Document.ISOBootstrap).To(Equal(frozen))
	regenerated, err := seedGenerationISOConfig(loaded)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(regenerated).To(Equal(data))
	_, err = makeSeedGenerationISOJob(pr, loaded, artifact, "example.test/release@sha256:"+strings.Repeat("a", 64), 3600)
	g.Expect(err).ToNot(HaveOccurred())
	_, err = task.completeSeedGenerationISO(ctx, loaded, seedGenerationISOResult{URL: artifact.URL, Digest: "sha256:" + strings.Repeat("b", 64)})
	g.Expect(err).ToNot(HaveOccurred())
	persisted := &provisioningv1alpha1.ProvisioningRequest{}
	g.Expect(task.client.Get(ctx, client.ObjectKeyFromObject(pr), persisted)).To(Succeed())
	status := persisted.Status.Extensions.ClusterDetails.SeedGenerationStatus
	g.Expect(status.ISOPreProvisioning).To(Equal(&frozen.Capabilities))
	g.Expect(status.ISOURL).To(Equal(artifact.URL))
	g.Expect(status.ISODigest).To(Equal("sha256:" + strings.Repeat("b", 64)))
	// Removing temporary inputs must not remove the artifact's durable metadata.
	g.Expect(task.client.Delete(ctx, cm)).To(Succeed())
	for _, secret := range secrets {
		g.Expect(task.client.Delete(ctx, secret)).To(Succeed())
	}
	g.Expect(task.client.Get(ctx, client.ObjectKeyFromObject(pr), persisted)).To(Succeed())
	g.Expect(persisted.Status.Extensions.ClusterDetails.SeedGenerationStatus.ISOPreProvisioning).To(Equal(&frozen.Capabilities))
}

func TestSeedGenerationISOJobScriptPassesFrozenBootstrapToInstaller(t *testing.T) {
	g := NewWithT(t)
	_, snapshot, _ := seedPreparationISOSnapshot(t)
	f := newSeedGenerationISOScriptFixture(t)
	config := snapshot.Secrets["pullSecret"].Data[seedGenerationISOConfigKey]
	writeISOTestFile(t, f.root+"/credentials/config/"+seedGenerationISOConfigKey, string(config), 0o600)
	// Capture the exact installer input without emitting credential-bearing YAML.
	f.env = append(f.env, "TEST_CAPTURE_CONFIG="+f.root+"/installer-input.yaml")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	output, err := f.command(ctx, "").CombinedOutput()
	g.Expect(err).ToNot(HaveOccurred(), "%s", output)
	observed, err := os.ReadFile(f.root + "/installer-input.yaml")
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(observed).To(Equal(config))
}

func TestSeedGenerationISOBootstrapRejectsConflictingPublishedMetadata(t *testing.T) {
	g, ctx := NewWithT(t), context.Background()
	pr, snapshot, artifact := seedPreparationISOSnapshot(t)
	pr.Status.Extensions.ClusterDetails = &provisioningv1alpha1.ClusterDetails{SeedGenerationStatus: &provisioningv1alpha1.SeedGenerationStatus{
		DetachedCleanupCompleted: true,
		ISOPreProvisioning: &provisioningv1alpha1.IBIPreProvisioningCapabilities{
			ProtocolVersion: 1, BootstrapDigest: "sha256:" + strings.Repeat("c", 64),
		},
	}}
	task := seedTestTask(pr, newSeedTestClient(t, pr))
	_, err := task.completeSeedGenerationISO(ctx, snapshot, seedGenerationISOResult{URL: artifact.URL, Digest: "sha256:" + strings.Repeat("b", 64)})
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(seedGenerationCondition(pr).Reason).To(Equal(string(provisioningv1alpha1.CRconditionReasons.Failed)))
	g.Expect(seedGenerationCondition(pr).Message).To(ContainSubstring("bootstrap does not match"))
	g.Expect(pr.Status.Extensions.ClusterDetails.SeedGenerationStatus.ISOURL).To(BeEmpty())
}

func TestSeedGenerationISOBootstrapValidationDoesNotBlockCleanup(t *testing.T) {
	g, ctx := NewWithT(t), context.Background()
	task, snapshot := seedGenerationISOCleanupFixture(t)
	// An incomplete bootstrap is invalid for building, but its owner and upload
	// credentials must still be usable by the existing cleanup/finalizer path.
	snapshot.Document.SeedGeneration["liveISO"].(map[string]any)["preProvisioning"] = true
	g.Expect(validateSeedGenerationISOBootstrapConfig(snapshot)).ToNot(Succeed())
	data, err := json.Marshal(snapshot.Document)
	g.Expect(err).ToNot(HaveOccurred())
	snapshot.ConfigMap.Data[seedGenerationSnapshotConfig] = string(data)
	objects := []client.Object{task.object, snapshot.ConfigMap}
	for _, secret := range snapshot.Secrets {
		objects = append(objects, secret)
	}
	task.client = newSeedTestClient(t, objects...)
	previous := runSeedGenerationSSHCommand
	t.Cleanup(func() { runSeedGenerationSSHCommand = previous })
	calls := 0
	runSeedGenerationSSHCommand = func(context.Context, string, map[string][]byte, string) ([]byte, error) {
		calls++
		return []byte("removed"), nil
	}
	reconciler := &ProvisioningRequestReconciler{Client: task.client, Logger: task.logger}
	clean := false
	for attempt := 0; attempt < 3 && !clean; attempt++ {
		clean, err = reconciler.cleanupSeedGenerationResources(ctx, task.object)
		g.Expect(err).ToNot(HaveOccurred())
	}
	g.Expect(clean).To(BeTrue())
	g.Expect(calls).To(Equal(1))
	err = task.client.Get(ctx, client.ObjectKeyFromObject(snapshot.Secrets["upload"]), &corev1.Secret{})
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
}
