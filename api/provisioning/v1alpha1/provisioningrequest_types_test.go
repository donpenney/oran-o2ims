/*
SPDX-FileCopyrightText: Red Hat

SPDX-License-Identifier: Apache-2.0
*/

package v1alpha1

import (
	"encoding/json"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

var _ = Describe("InfrastructureResourceStatus DeepCopy", func() {
	It("should produce an independent copy", func() {
		original := InfrastructureResourceStatus{
			ResourceName:              "worker-01.example.com",
			ResourceId:                "node-abc",
			ResourceProvisioningPhase: ResourceProvisioningPhaseProvisioned,
		}

		copied := original.DeepCopy()
		Expect(copied).ToNot(BeNil())
		Expect(*copied).To(Equal(original))

		copied.ResourceName = "changed"
		Expect(original.ResourceName).To(Equal("worker-01.example.com"))
	})

	It("should handle nil receiver", func() {
		var nilStatus *InfrastructureResourceStatus
		Expect(nilStatus.DeepCopy()).To(BeNil())
	})
})

var _ = Describe("Extensions DeepCopy", func() {
	It("should produce an independent copy of InfrastructureResourceStatuses", func() {
		original := Extensions{
			InfrastructureResourceStatuses: []InfrastructureResourceStatus{
				{
					ResourceName:              "worker-01.example.com",
					ResourceId:                "node-abc",
					ResourceProvisioningPhase: ResourceProvisioningPhaseProvisioned,
				},
				{
					ResourceName:              "worker-02.example.com",
					ResourceId:                "node-def",
					ResourceProvisioningPhase: ResourceProvisioningPhaseProcessing,
				},
			},
		}

		copied := original.DeepCopy()
		Expect(copied).ToNot(BeNil())
		Expect(copied.InfrastructureResourceStatuses).To(HaveLen(2))
		Expect(copied.InfrastructureResourceStatuses).To(Equal(original.InfrastructureResourceStatuses))

		copied.InfrastructureResourceStatuses[0].ResourceName = "changed"
		Expect(original.InfrastructureResourceStatuses[0].ResourceName).To(Equal("worker-01.example.com"))
	})
})

func TestSeedGenerationStatusDeepCopy(t *testing.T) {
	started := metav1.Now()
	original := &ProvisioningRequest{
		Status: ProvisioningRequestStatus{
			Extensions: Extensions{
				ClusterDetails: &ClusterDetails{
					SeedGenerationStatus: &SeedGenerationStatus{
						StartedAt:                 &started,
						DetachmentStarted:         true,
						SeedImage:                 "quay.io/example/seed@sha256:original",
						ISOServerCACertRef:        &ConfigMapKeyRef{Name: "iso-ca", Namespace: "operator", Key: "ca-bundle.crt"},
						ISOPreProvisioning:        &IBIPreProvisioningCapabilities{ProtocolVersion: 1, BootstrapDigest: "original-bootstrap"},
						InputSnapshotResourceUIDs: map[string]string{"pull-secret": "original-uid"},
					},
				},
			},
		},
	}

	copied := original.DeepCopy()
	status := copied.Status.Extensions.ClusterDetails.SeedGenerationStatus
	status.StartedAt.Time = started.Time.Add(time.Hour)
	status.ISOServerCACertRef.Name = "changed-ca"
	status.ISOPreProvisioning.BootstrapDigest = "changed-bootstrap"
	status.InputSnapshotResourceUIDs["pull-secret"] = "changed-uid"
	status.SeedImage = "quay.io/example/seed@sha256:changed"

	untouched := original.Status.Extensions.ClusterDetails.SeedGenerationStatus
	if !untouched.StartedAt.Equal(&started) || untouched.ISOServerCACertRef.Name != "iso-ca" ||
		untouched.InputSnapshotResourceUIDs["pull-secret"] != "original-uid" ||
		untouched.SeedImage != "quay.io/example/seed@sha256:original" ||
		untouched.ISOPreProvisioning.BootstrapDigest != "original-bootstrap" {
		t.Fatal("deep copy changed the original seed generation status")
	}

	if standalone := untouched.DeepCopy(); standalone == untouched || standalone.InputSnapshotResourceUIDs["pull-secret"] != "original-uid" {
		t.Fatal("standalone seed status copy must preserve values without sharing the object")
	}
	if copiedRef := untouched.ISOServerCACertRef.DeepCopy(); copiedRef == untouched.ISOServerCACertRef || copiedRef.Name != "iso-ca" {
		t.Fatal("ConfigMap reference copy must preserve values without sharing the object")
	}
}

// Reconciliation changes a copy of cached objects. Preparation defaults and
// durable operation times must not alias the cache, and must survive the JSON
// round trip used when a new manager resumes an existing request.
func TestIBIPreparationSnapshots(t *testing.T) {
	t.Run("template defaults remain independent", func(t *testing.T) {
		g := NewWithT(t)
		original := &ClusterTemplate{Spec: ClusterTemplateSpec{TemplateDefaults: TemplateDefaults{HwMgmtDefaults: HwMgmtDefaults{IBIPreProvisioning: &IBIPreProvisioning{
			ISOURL: "https://iso.example.com/live.iso", ISODigest: "sha256:artifact",
			ISOPreProvisioning:     &IBIPreProvisioningCapabilities{ProtocolVersion: 1, BootstrapDigest: "sha256:bootstrap"},
			ISOServerCACertRef:     &corev1.LocalObjectReference{Name: "iso-trust"},
			PreProvisioningTimeout: &metav1.Duration{Duration: time.Hour}, RetryBackoff: &metav1.Duration{Duration: time.Minute}, MaxRetries: 2,
		}}}}}
		before, err := json.Marshal(original)
		g.Expect(err).ToNot(HaveOccurred())
		snapshot := original.DeepCopyObject().(*ClusterTemplate)
		config := snapshot.Spec.TemplateDefaults.HwMgmtDefaults.IBIPreProvisioning
		config.ISOPreProvisioning.ProtocolVersion++
		config.ISOServerCACertRef.Name = "other-trust"
		config.PreProvisioningTimeout.Duration = 2 * time.Hour
		config.RetryBackoff.Duration = 0
		after, err := json.Marshal(original)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(after).To(Equal(before), "merging request overrides into a copy must preserve cached template defaults")
	})
	t.Run("request operation survives serialization and copying", func(t *testing.T) {
		g := NewWithT(t)
		now := metav1.NewTime(time.Now().UTC().Truncate(time.Second))
		original := &ProvisioningRequest{}
		original.Status.Extensions.ClusterDetails = &ClusterDetails{IBIPreProvisioningStatus: &IBIPreProvisioningStatus{
			RequestedAt: now.DeepCopy(), StartedAt: now.DeepCopy(), OverallDeadline: now.DeepCopy(), CompletedAt: now.DeepCopy(), CancellationStartedAt: now.DeepCopy(),
			ClusterInstanceUID: "ci-uid", ImageClusterInstallUID: "ici-uid", ImageClusterInstallName: "target", TargetHostUID: "host-uid",
			Phase: "Completed", Attempt: 2, ConfigurationHash: "accepted-config", ISOServerCABundleDigest: "accepted-trust",
		}}
		encoded, err := json.Marshal(original)
		g.Expect(err).ToNot(HaveOccurred())
		resumed := &ProvisioningRequest{}
		g.Expect(json.Unmarshal(encoded, resumed)).To(Succeed())
		resumedBefore, err := json.Marshal(resumed)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(resumedBefore).To(MatchJSON(encoded), "a new reconciler must retain identity, retry, and timing data")
		snapshot := resumed.DeepCopyObject().(*ProvisioningRequest)
		status := snapshot.Status.Extensions.ClusterDetails.IBIPreProvisioningStatus
		for _, timestamp := range []*metav1.Time{status.RequestedAt, status.StartedAt, status.OverallDeadline, status.CompletedAt, status.CancellationStartedAt} {
			timestamp.Time = timestamp.Add(time.Hour)
		}
		status.TargetHostUID = "replacement"
		resumedAfter, err := json.Marshal(resumed)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(resumedAfter).To(Equal(resumedBefore), "advancing a request copy must preserve cached operation state")
	})
}
