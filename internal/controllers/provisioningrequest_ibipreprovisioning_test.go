/*
SPDX-FileCopyrightText: Red Hat

SPDX-License-Identifier: Apache-2.0
*/

package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	metal3v1alpha1 "github.com/metal3-io/baremetal-operator/apis/metal3.io/v1alpha1"
	. "github.com/onsi/gomega"
	hwmgmtv1alpha1 "github.com/openshift-kni/oran-o2ims/api/hardwaremanagement/v1alpha1"
	provisioningv1alpha1 "github.com/openshift-kni/oran-o2ims/api/provisioning/v1alpha1"
	"github.com/openshift-kni/oran-o2ims/internal/validation"
	siteconfig "github.com/stolostron/siteconfig/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/cert"
	clusterv1 "open-cluster-management.io/api/cluster/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

type ibiPreparationTestFixture struct {
	task   *provisioningRequestReconcilerTask
	client client.WithWatch
	ci     *siteconfig.ClusterInstance
	ici    *unstructured.Unstructured
	host   *metal3v1alpha1.BareMetalHost
}

func newIBIPreparationTestFixture(t *testing.T) *ibiPreparationTestFixture {
	t.Helper()
	g := NewWithT(t)
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, provisioningv1alpha1.AddToScheme, hwmgmtv1alpha1.AddToScheme, siteconfig.AddToScheme, metal3v1alpha1.AddToScheme, clusterv1.AddToScheme} {
		g.Expect(add(scheme)).To(Succeed())
	}
	request := &provisioningv1alpha1.ProvisioningRequest{ObjectMeta: metav1.ObjectMeta{Name: "request", UID: "request-uid", Generation: 1},
		Status: provisioningv1alpha1.ProvisioningRequestStatus{}}
	request.Status.Extensions.ClusterDetails = &provisioningv1alpha1.ClusterDetails{Name: "target", IBIPreProvisioningStatus: &provisioningv1alpha1.IBIPreProvisioningStatus{RequestedAt: &metav1.Time{Time: time.Now().Add(-time.Minute)}, Phase: "PendingAllocation"}}
	host := &metal3v1alpha1.BareMetalHost{ObjectMeta: metav1.ObjectMeta{Name: "host", Namespace: "inventory", UID: "host-uid"},
		Spec: metal3v1alpha1.BareMetalHostSpec{BMC: metal3v1alpha1.BMCDetails{Address: "redfish+https://192.0.2.1/redfish/v1/Systems/1"}, BootMACAddress: "02:00:00:00:00:01"}}
	ci := &siteconfig.ClusterInstance{ObjectMeta: metav1.ObjectMeta{Name: "target", Namespace: "target", UID: "ci-uid", Generation: 1},
		Spec: siteconfig.ClusterInstanceSpec{ClusterName: "target", ExtraAnnotations: map[string]map[string]string{"ImageClusterInstall": {ibiPreparationRequiredAnnotation: "true", ibiPreparationRequestAnnotation: string(request.UID)}},
			Nodes: []siteconfig.NodeSpec{{HostName: "host.example.com", HostRef: &siteconfig.HostRef{Name: host.Name, Namespace: host.Namespace}, BmcAddress: host.Spec.BMC.Address, BootMACAddress: host.Spec.BootMACAddress}}}}
	ci.Status.ObservedGeneration = 1
	ici := newIBIImageClusterInstall()
	ici.SetName("target")
	ici.SetNamespace("target")
	ici.SetUID("ici-uid")
	ici.SetAnnotations(map[string]string{ibiPreparationRequiredAnnotation: "true", ibiPreparationRequestAnnotation: string(request.UID)})
	ici.SetLabels(map[string]string{ibiPreparationOwnedByLabel: "target_target", provisioningv1alpha1.ProvisioningRequestNameLabel: request.Name, provisioningv1alpha1.ProvisioningRequestUIDLabel: string(request.UID)})
	ici.Object["spec"] = map[string]any{"bareMetalHostRef": map[string]any{"name": host.Name, "namespace": host.Namespace}}
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "target", UID: "namespace-uid", Labels: map[string]string{provisioningv1alpha1.ProvisioningRequestNameLabel: request.Name},
		Annotations: map[string]string{ibiPreparationRequestAnnotation: string(request.UID)}, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(request, provisioningv1alpha1.GroupVersion.WithKind("ProvisioningRequest"))}}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(request, ci, host, ici).WithObjects(request, ci, ici, host, namespace).Build()
	config := map[string]any{"isoURL": "https://iso.example.com/seedgen/run/rhcos-ibi.iso", "isoDigest": "sha256:" + strings.Repeat("a", 64),
		"isoPreProvisioning": map[string]any{"protocolVersion": float64(1), "bootstrapDigest": "sha256:" + strings.Repeat("b", 64)}}
	task := &provisioningRequestReconcilerTask{client: c, noncachedClient: c, logger: slog.New(slog.DiscardHandler), object: request,
		ctDetails: &clusterTemplateDetails{namespace: "templates"}, timeouts: &timeouts{hardwareProvisioning: time.Hour, clusterProvisioning: time.Hour},
		clusterInput:            &clusterInput{hwMgmtData: map[string]any{validation.IBIPreProvisioningKey: config}, clusterInstanceData: map[string]any{"clusterName": "target", "nodes": []any{map[string]any{"hostName": "host.example.com"}}}},
		ibiPreparationGateProbe: func(context.Context) error { return nil }}
	return &ibiPreparationTestFixture{task: task, client: c, ci: ci, ici: ici, host: host}
}

func (f *ibiPreparationTestFixture) reload(t *testing.T) {
	t.Helper()
	g := NewWithT(t)
	g.Expect(f.client.Get(t.Context(), client.ObjectKeyFromObject(f.task.object), f.task.object)).To(Succeed())
	g.Expect(f.client.Get(t.Context(), client.ObjectKeyFromObject(f.ci), f.ci)).To(Succeed())
	g.Expect(f.client.Get(t.Context(), client.ObjectKeyFromObject(f.ici), f.ici)).To(Succeed())
}

func TestIBIPreparationValidation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*ibiPreparationTestFixture)
		want   string
	}{
		{name: "valid configuration"},
		{name: "invalid operation type", change: func(f *ibiPreparationTestFixture) {
			f.task.clusterInput.hwMgmtData[validation.IBIPreProvisioningKey] = false
		}, want: "must be an object"},
		{name: "invalid URL", change: func(f *ibiPreparationTestFixture) {
			f.task.ibiPreparationConfig()["isoURL"] = "http://iso.example.com/boot.iso"
		}, want: "absolute HTTPS"},
		{name: "multiple hosts", change: func(f *ibiPreparationTestFixture) {
			f.task.clusterInput.clusterInstanceData["nodes"] = []any{map[string]any{}, map[string]any{}}
		}, want: "exactly one"},
		{name: "configuration removed", change: func(f *ibiPreparationTestFixture) {
			delete(f.task.clusterInput.hwMgmtData, validation.IBIPreProvisioningKey)
		}, want: "cannot be removed"},
		{name: "configuration frozen", change: func(f *ibiPreparationTestFixture) { ibiPreparationStatus(f.task.object).ConfigurationHash = "previous" }, want: "immutable"},
		{name: "unsupported gate", change: func(f *ibiPreparationTestFixture) {
			f.task.ibiPreparationGateProbe = func(context.Context) error { return errors.New("gate unsupported") }
		}, want: "gate unsupported"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			f := newIBIPreparationTestFixture(t)
			if tc.change != nil {
				tc.change(f)
			}
			err := f.task.validateIBIPreparation(t.Context())
			if tc.want == "" {
				g.Expect(err).ToNot(HaveOccurred())
			} else {
				g.Expect(err).To(MatchError(ContainSubstring(tc.want)))
			}
			host := &metal3v1alpha1.BareMetalHost{}
			g.Expect(f.client.Get(t.Context(), client.ObjectKeyFromObject(f.host), host)).To(Succeed())
			g.Expect(host.Spec).To(Equal(f.host.Spec), "validation must not change the physical target")
		})
	}
}

func TestIBIPreparationGateProbeUsesOnlyDryRun(t *testing.T) {
	for _, tc := range []struct {
		name           string
		gate, identity bool
		calls          int
		want           string
	}{
		{name: "unsupported gate", calls: 1, want: "does not enforce the preparation-required"},
		{name: "older controller with newer CRD", gate: true, calls: 3, want: "does not enforce allocated-host binding"},
		{name: "complete support", gate: true, identity: true, calls: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			f := newIBIPreparationTestFixture(t)
			calls := 0
			f.task.client = interceptor.NewClient(f.client, interceptor.Funcs{Create: func(_ context.Context, _ client.WithWatch, obj client.Object, options ...client.CreateOption) error {
				calls++
				actual := (&client.CreateOptions{}).ApplyOptions(options)
				g.Expect(actual.DryRun).To(ContainElement(metav1.DryRunAll), "capability probing must never create an installer")
				g.Expect(obj.GetNamespace()).To(Equal("oran-o2ims"), "probe creation is restricted to the operator namespace")
				if tc.gate && obj.GetAnnotations()[ibiPreparationRequiredAnnotation] == "false" {
					return apierrors.NewForbidden(schema.GroupResource{Group: ibiImageClusterInstallGVK.Group, Resource: "imageclusterinstalls"}, obj.GetName(), fmt.Errorf("%s must be true when present", ibiPreparationRequiredAnnotation))
				}
				if tc.identity && calls == 3 {
					return apierrors.NewForbidden(schema.GroupResource{Group: ibiImageClusterInstallGVK.Group, Resource: "imageclusterinstalls"}, obj.GetName(), errors.New("preProvisioning.expectedHostUID is required for a gated preparation"))
				}
				return nil
			}})
			err := f.task.verifyIBIPreparationGate(t.Context())
			if tc.want == "" {
				g.Expect(err).ToNot(HaveOccurred())
			} else {
				g.Expect(err).To(MatchError(ContainSubstring(tc.want)))
			}
			g.Expect(calls).To(Equal(tc.calls))
		})
	}
}

func TestIBIPreparationDeliveryAndRestart(t *testing.T) {
	g := NewWithT(t)
	f := newIBIPreparationTestFixture(t)
	f.task.ibiPreparationConfig()["preProvisioningTimeout"] = "90m"
	ready, err := f.task.reconcileIBIPreparation(t.Context(), f.ci.Name)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(ready).To(BeFalse(), "configuration delivery must not skip preparation")
	f.reload(t)
	status := ibiPreparationStatus(f.task.object)
	g.Expect(status.ClusterInstanceUID).To(Equal(f.ci.UID))
	g.Expect(status.ImageClusterInstallUID).To(Equal(f.ici.GetUID()))
	g.Expect(status.TargetHostUID).To(Equal(f.host.UID))
	config, found, err := unstructured.NestedMap(f.ici.Object, "spec", "preProvisioning")
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(found).To(BeTrue())
	g.Expect(config).To(HaveKeyWithValue("expectedHostUID", string(f.host.UID)))
	g.Expect(config).To(HaveKeyWithValue("timeout", "90m"))
	g.Expect(config).ToNot(HaveKey("isoPreProvisioning"), "producer metadata is validated by O-Cloud Manager, not copied into IBI-O")
	g.Expect(f.task.object.Status.Extensions.ClusterDetails.ClusterProvisionStartedAt).To(BeNil(), "normal install timing must exclude preparation")
	started := status.StartedAt.DeepCopy()
	f.task = &provisioningRequestReconcilerTask{client: f.client, noncachedClient: f.client, object: f.task.object.DeepCopy(), logger: f.task.logger, clusterInput: f.task.clusterInput, ctDetails: f.task.ctDetails, timeouts: f.task.timeouts}
	_, err = f.task.reconcileIBIPreparation(t.Context(), f.ci.Name)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(ibiPreparationStatus(f.task.object).StartedAt).To(Equal(started), "restart must retain the operation deadline")
}

func TestIBIPreparationRejectsReplacedObjects(t *testing.T) {
	for _, kind := range []string{"ClusterInstance", "ImageClusterInstall", "BareMetalHost"} {
		t.Run(kind, func(t *testing.T) {
			g := NewWithT(t)
			f := newIBIPreparationTestFixture(t)
			_, err := f.task.reconcileIBIPreparation(t.Context(), f.ci.Name)
			g.Expect(err).ToNot(HaveOccurred())
			var object client.Object = f.ci
			if kind == "ImageClusterInstall" {
				object = f.ici
			}
			if kind == "BareMetalHost" {
				object = f.host
			}
			g.Expect(f.client.Get(t.Context(), client.ObjectKeyFromObject(object), object)).To(Succeed())
			g.Expect(f.client.Delete(t.Context(), object)).To(Succeed())
			object.SetUID(types.UID("replacement"))
			object.SetResourceVersion("")
			g.Expect(f.client.Create(t.Context(), object)).To(Succeed())
			_, err = f.task.reconcileIBIPreparation(t.Context(), f.ci.Name)
			g.Expect(err).To(MatchError(ContainSubstring("replaced")), "a same-name replacement must never acquire the existing preparation operation")
		})
	}
}

func TestIBIPreparationPatchGuardsIdentityAndVersion(t *testing.T) {
	g := NewWithT(t)
	f := newIBIPreparationTestFixture(t)
	conflict := apierrors.NewConflict(schema.GroupResource{Group: ibiImageClusterInstallGVK.Group, Resource: "imageclusterinstalls"}, f.ici.GetName(), errors.New("concurrent update"))
	f.task.client = interceptor.NewClient(f.client, interceptor.Funcs{Patch: func(ctx context.Context, base client.WithWatch, object client.Object, patch client.Patch, options ...client.PatchOption) error {
		if object.GetObjectKind().GroupVersionKind() == ibiImageClusterInstallGVK {
			data, err := patch.Data(object)
			g.Expect(err).ToNot(HaveOccurred())
			var operations []map[string]any
			g.Expect(json.Unmarshal(data, &operations)).To(Succeed())
			g.Expect(operations[0]).To(Equal(map[string]any{"op": "test", "path": "/metadata/uid", "value": string(f.ici.GetUID())}))
			g.Expect(operations[1]).To(HaveKeyWithValue("path", "/metadata/resourceVersion"))
			return conflict
		}
		return base.Patch(ctx, object, patch, options...)
	}})
	_, err := f.task.reconcileIBIPreparation(t.Context(), f.ci.Name)
	g.Expect(apierrors.IsConflict(err)).To(BeTrue())
	f.reload(t)
	_, exists, err := unstructured.NestedMap(f.ici.Object, "spec", "preProvisioning")
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(exists).To(BeFalse(), "a rejected concurrent patch must not release the gate")
}

func TestIBIPreparationCompletionStartsInstallClock(t *testing.T) {
	g := NewWithT(t)
	f := newIBIPreparationTestFixture(t)
	_, err := f.task.reconcileIBIPreparation(t.Context(), f.ci.Name)
	g.Expect(err).ToNot(HaveOccurred())
	f.reload(t)
	completed := metav1.NewTime(time.Now().Add(-2 * time.Minute).UTC().Truncate(time.Second))
	for _, positive := range []bool{false, true} {
		value := "False"
		if positive {
			value = "True"
		}
		f.ici.Object["status"] = map[string]any{"preProvisioning": map[string]any{"phase": "Completed", "overallDeadline": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}, "conditions": []any{map[string]any{"type": ibiPreparationCondition, "status": value, "lastTransitionTime": completed.Format(time.RFC3339)}}}
		g.Expect(f.client.Status().Update(t.Context(), f.ici)).To(Succeed())
		ready, err := f.task.reconcileIBIPreparation(t.Context(), f.ci.Name)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(ready).To(Equal(positive), "the phase alone must not acknowledge the final host release")
	}
	f.reload(t)
	g.Expect(ibiPreparationStatus(f.task.object).CompletedAt.Time.Equal(completed.Time)).To(BeTrue(), "handoff time must survive API timestamp normalization")
	g.Expect(f.task.object.Status.Extensions.ClusterDetails.ClusterProvisionStartedAt.Time.Equal(completed.Time)).To(BeTrue(), "normal installation must start at the actual handoff time")
	g.Expect(meta.IsStatusConditionTrue(f.task.object.Status.Conditions, string(provisioningv1alpha1.PRconditionTypes.IBIPreProvisioningCompleted))).To(BeTrue())
}

func TestIBIPreparationWatchMapperUsesClusterScope(t *testing.T) {
	g := NewWithT(t)
	f := newIBIPreparationTestFixture(t)
	r := &ProvisioningRequestReconciler{Client: f.client, Logger: f.task.logger}
	requests := r.enqueueProvisioningRequestForICI(t.Context(), f.ici)
	g.Expect(requests).To(HaveLen(1))
	g.Expect(requests[0].Namespace).To(BeEmpty(), "ProvisioningRequest is cluster-scoped")
	labels := f.ici.GetLabels()
	labels[provisioningv1alpha1.ProvisioningRequestUIDLabel] = "old-request"
	f.ici.SetLabels(labels)
	g.Expect(r.enqueueProvisioningRequestForICI(t.Context(), f.ici)).To(BeEmpty(), "old request names cannot redirect installer events")
}

func TestIBIPreparationStatusOnlyEventsWakeOwningRequest(t *testing.T) {
	for _, update := range []string{"callback result", "timeout", "handoff", "resource version only"} {
		t.Run(update, func(t *testing.T) {
			g := NewWithT(t)
			f := newIBIPreparationTestFixture(t)
			before := f.ici.DeepCopy()
			before.SetGeneration(2)
			before.Object["status"] = map[string]any{"preProvisioning": map[string]any{"phase": "Booting"}}
			after := before.DeepCopy()
			after.SetResourceVersion("new-version")
			switch update {
			case "callback result":
				g.Expect(unstructured.SetNestedField(after.Object, "success", "status", "preProvisioning", "result")).To(Succeed())
			case "timeout":
				g.Expect(unstructured.SetNestedField(after.Object, "Stopping", "status", "preProvisioning", "phase")).To(Succeed())
			case "handoff":
				g.Expect(unstructured.SetNestedSlice(after.Object, []any{map[string]any{
					"type": "PreProvisioningCompleted", "status": "True",
				}}, "status", "conditions")).To(Succeed())
			}
			g.Expect(after.GetGeneration()).To(Equal(before.GetGeneration()))
			accepted := imageClusterInstallUpdatePredicate(event.UpdateEvent{ObjectOld: before, ObjectNew: after})
			g.Expect(accepted).To(Equal(update != "resource version only"))
			if accepted {
				r := &ProvisioningRequestReconciler{Client: f.client, Logger: f.task.logger}
				requests := r.enqueueProvisioningRequestForICI(t.Context(), after)
				g.Expect(requests).To(HaveLen(1))
				g.Expect(requests[0].NamespacedName).To(Equal(types.NamespacedName{Name: f.task.object.Name}))
			}
		})
	}
}

func TestIBIPreparationCleanupWaitsBeforeReleasingHardware(t *testing.T) {
	g := NewWithT(t)
	f := newIBIPreparationTestFixture(t)
	_, err := f.task.reconcileIBIPreparation(t.Context(), f.ci.Name)
	g.Expect(err).ToNot(HaveOccurred())
	f.reload(t)
	f.ici.SetFinalizers([]string{"test/hold-installer"})
	g.Expect(f.client.Update(t.Context(), f.ici)).To(Succeed())
	f.ci.Finalizers = []string{"test/hold-instance"}
	f.ci.Generation++
	g.Expect(f.client.Update(t.Context(), f.ci)).To(Succeed())
	nar := &hwmgmtv1alpha1.NodeAllocationRequest{ObjectMeta: metav1.ObjectMeta{
		Name: f.task.object.Name, Namespace: "oran-o2ims", Finalizers: []string{"test/hold-hardware"},
	}}
	g.Expect(f.client.Create(t.Context(), nar)).To(Succeed())
	r := &ProvisioningRequestReconciler{Client: f.client, NoncachedClient: f.client, Logger: f.task.logger}
	done, err := r.handleProvisioningRequestDeletion(t.Context(), f.task.object)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(done).To(BeFalse())
	f.reload(t)
	g.Expect(f.ci.IsPaused()).To(BeFalse(), "an in-flight render must finish before pausing")
	g.Expect(f.ici.GetDeletionTimestamp().IsZero()).To(BeTrue())
	f.ci.Status.ObservedGeneration = f.ci.Generation
	g.Expect(f.client.Status().Update(t.Context(), f.ci)).To(Succeed())
	done, err = r.handleProvisioningRequestDeletion(t.Context(), f.task.object)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(done).To(BeFalse())
	f.reload(t)
	g.Expect(f.ci.Annotations).To(HaveKeyWithValue(siteconfig.PausedAnnotation, ibiPreparationPausePrefix+string(f.task.object.UID)))
	g.Expect(f.ci.Spec.SuppressedManifests).To(BeEmpty(), "provisioning admission forbids spec updates")
	g.Expect(f.ici.GetDeletionTimestamp().IsZero()).To(BeTrue())
	done, err = r.handleProvisioningRequestDeletion(t.Context(), f.task.object)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(done).To(BeFalse())
	f.reload(t)
	g.Expect(f.ici.GetDeletionTimestamp().IsZero()).To(BeFalse())
	done, err = r.handleProvisioningRequestDeletion(t.Context(), f.task.object)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(done).To(BeFalse(), "installer cleanup must retain allocation and credentials")
	g.Expect(f.client.Get(t.Context(), client.ObjectKeyFromObject(nar), nar)).To(Succeed())
	g.Expect(nar.DeletionTimestamp.IsZero()).To(BeTrue())
	f.ici.SetFinalizers(nil)
	g.Expect(f.client.Update(t.Context(), f.ici)).To(Succeed())
	done, err = r.cleanupIBIPreparation(t.Context(), f.task.object)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(done).To(BeTrue(), "allocation cleanup may follow installer disappearance")
	// A namespace deletion may mark the paused instance deleting. Its finalizer
	// must remain paused until hardware has actually been deallocated.
	g.Expect(f.client.Delete(t.Context(), f.ci)).To(Succeed())
	done, err = r.handleProvisioningRequestDeletion(t.Context(), f.task.object)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(done).To(BeFalse())
	g.Expect(f.client.Get(t.Context(), client.ObjectKeyFromObject(f.ci), f.ci)).To(Succeed())
	g.Expect(f.ci.IsPaused()).To(BeTrue())
	g.Expect(f.client.Get(t.Context(), client.ObjectKeyFromObject(nar), nar)).To(Succeed())
	g.Expect(nar.DeletionTimestamp.IsZero()).To(BeFalse())
	nar.Finalizers = nil
	g.Expect(f.client.Update(t.Context(), nar)).To(Succeed())
	done, err = r.handleProvisioningRequestDeletion(t.Context(), f.task.object)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(done).To(BeFalse())
	g.Expect(f.client.Get(t.Context(), client.ObjectKeyFromObject(f.ci), f.ci)).To(Succeed())
	g.Expect(f.ci.IsPaused()).To(BeFalse(), "SiteConfig may finalize only after allocation is gone")
}

func TestIBIPreparationCleanupWaitsForDeletingClusterWithoutRendering(t *testing.T) {
	for _, suppressed := range []bool{false, true} {
		t.Run(fmt.Sprintf("already suppressed=%t", suppressed), func(t *testing.T) {
			g := NewWithT(t)
			f := newIBIPreparationTestFixture(t)
			f.task.object.Status.ProvisioningStatus.ProvisioningPhase = provisioningv1alpha1.StateDeleting
			g.Expect(f.client.Status().Update(t.Context(), f.task.object)).To(Succeed())
			if suppressed {
				f.ci.Spec.SuppressedManifests = []string{"BareMetalHost", "ImageClusterInstall"}
			}
			// Deletion increments generation without another normal render.
			f.ci.Generation++
			f.ci.Finalizers = []string{"clusterinstance.siteconfig.open-cluster-management.io/finalizer"}
			g.Expect(f.client.Update(t.Context(), f.ci)).To(Succeed())
			g.Expect(f.client.Delete(t.Context(), f.ci)).To(Succeed())
			g.Expect(f.client.Get(t.Context(), client.ObjectKeyFromObject(f.ci), f.ci)).To(Succeed())
			before := f.ci.DeepCopy()

			r := &ProvisioningRequestReconciler{Client: f.client, Logger: f.task.logger}
			ready, err := r.cleanupIBIPreparation(t.Context(), f.task.object)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(ready).To(BeFalse(), "SiteConfig must finish deletion before remaining cleanup advances")
			f.reload(t)
			g.Expect(f.task.object.Status.ProvisioningStatus.ProvisioningDetails).To(Equal(
				"Waiting for SiteConfig to finish deleting the ClusterInstance"))
			g.Expect(f.ci.Spec).To(Equal(before.Spec), "a deleting ClusterInstance must not be changed for another render")
			g.Expect(f.ci.ResourceVersion).To(Equal(before.ResourceVersion))
			g.Expect(f.ici.GetDeletionTimestamp().IsZero()).To(BeTrue())
		})
	}
}

func TestIBIPreparationCleanupDoesNotRequireSpecUpdates(t *testing.T) {
	g := NewWithT(t)
	f := newIBIPreparationTestFixture(t)
	f.ici.SetFinalizers([]string{"test/hold-installer"})
	g.Expect(f.client.Update(t.Context(), f.ici)).To(Succeed())
	c := interceptor.NewClient(f.client, interceptor.Funcs{Patch: func(ctx context.Context, base client.WithWatch, object client.Object, patch client.Patch, options ...client.PatchOption) error {
		if _, ok := object.(*siteconfig.ClusterInstance); ok {
			data, err := patch.Data(object)
			g.Expect(err).ToNot(HaveOccurred())
			var fields map[string]any
			g.Expect(json.Unmarshal(data, &fields)).To(Succeed())
			if _, changesSpec := fields["spec"]; changesSpec {
				return apierrors.NewForbidden(schema.GroupResource{Resource: "clusterinstances"}, object.GetName(), errors.New("spec update not allowed during provisioning"))
			}
		}
		return base.Patch(ctx, object, patch, options...)
	}})
	r := &ProvisioningRequestReconciler{Client: c, Logger: f.task.logger}
	for range 2 {
		ready, err := r.cleanupIBIPreparation(t.Context(), f.task.object)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(ready).To(BeFalse())
	}
	f.reload(t)
	g.Expect(f.ci.IsPaused()).To(BeTrue())
	g.Expect(f.ci.Spec.SuppressedManifests).To(BeEmpty())
	g.Expect(f.ici.GetDeletionTimestamp().IsZero()).To(BeFalse())
}

func TestIBIPreparationCleanupPreservesAnotherActorsPause(t *testing.T) {
	g := NewWithT(t)
	f := newIBIPreparationTestFixture(t)
	f.ci.Annotations = map[string]string{siteconfig.PausedAnnotation: "user maintenance"}
	g.Expect(f.client.Update(t.Context(), f.ci)).To(Succeed())
	r := &ProvisioningRequestReconciler{Client: f.client, Logger: f.task.logger}
	ready, err := r.cleanupIBIPreparation(t.Context(), f.task.object)
	g.Expect(ready).To(BeFalse())
	g.Expect(err).To(MatchError(ContainSubstring("another actor")))
	f.reload(t)
	g.Expect(f.ci.Annotations[siteconfig.PausedAnnotation]).To(Equal("user maintenance"))
	g.Expect(f.ici.GetDeletionTimestamp().IsZero()).To(BeTrue())
}

func TestIBIPreparationPauseReleasePreservesIdentityAndOwnership(t *testing.T) {
	for _, tc := range []struct {
		name       string
		deleting   bool
		change     func(*ibiPreparationTestFixture)
		wantError  bool
		wantPaused bool
	}{
		{name: "still active", wantPaused: true},
		{name: "deletion started", deleting: true},
		{name: "user replaced pause", deleting: true, change: func(f *ibiPreparationTestFixture) {
			f.ci.Annotations[siteconfig.PausedAnnotation] = "user maintenance"
		}, wantPaused: true},
		{name: "replacement instance", deleting: true, change: func(f *ibiPreparationTestFixture) {
			ibiPreparationStatus(f.task.object).ClusterInstanceUID = "another-instance"
		}, wantError: true, wantPaused: true},
		{name: "changed request owner", deleting: true, change: func(f *ibiPreparationTestFixture) {
			f.ci.Spec.ExtraAnnotations["ImageClusterInstall"][ibiPreparationRequestAnnotation] = "another-request"
		}, wantError: true, wantPaused: true},
		{name: "lost request status", deleting: true, change: func(f *ibiPreparationTestFixture) {
			f.task.object.Status.Extensions.ClusterDetails = nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			f := newIBIPreparationTestFixture(t)
			f.ci.Annotations = map[string]string{siteconfig.PausedAnnotation: ibiPreparationPausePrefix + string(f.task.object.UID)}
			f.ci.Finalizers = []string{"test/hold-instance"}
			if tc.change != nil {
				tc.change(f)
			}
			g.Expect(f.client.Update(t.Context(), f.ci)).To(Succeed())
			if tc.deleting {
				g.Expect(f.client.Delete(t.Context(), f.ci)).To(Succeed())
				g.Expect(f.client.Get(t.Context(), client.ObjectKeyFromObject(f.ci), f.ci)).To(Succeed())
			}
			r := &ProvisioningRequestReconciler{Client: f.client, Logger: f.task.logger}
			err := r.releaseIBIPreparationPause(t.Context(), f.task.object, f.ci)
			if tc.wantError {
				g.Expect(err).To(HaveOccurred())
			} else {
				g.Expect(err).ToNot(HaveOccurred())
			}
			g.Expect(f.client.Get(t.Context(), client.ObjectKeyFromObject(f.ci), f.ci)).To(Succeed())
			g.Expect(f.ci.IsPaused()).To(Equal(tc.wantPaused))
		})
	}
}

func TestIBIPreparationCleanupRecoversIntentAndRejectsReplacements(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*ibiPreparationTestFixture)
		want   string
	}{
		{name: "lost request status", change: func(f *ibiPreparationTestFixture) { f.task.object.Status.Extensions.ClusterDetails = nil }},
		{name: "replacement cluster", change: func(f *ibiPreparationTestFixture) {
			ibiPreparationStatus(f.task.object).ClusterInstanceUID = "previous-ci"
		}, want: "replacement ClusterInstance"},
		{name: "changed operation", change: func(f *ibiPreparationTestFixture) {
			f.ci.Spec.ExtraAnnotations["ImageClusterInstall"][ibiPreparationRequestAnnotation] = "foreign-request"
		}, want: "ownership changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			f := newIBIPreparationTestFixture(t)
			tc.change(f)
			g.Expect(f.client.Update(t.Context(), f.ci)).To(Succeed())
			r := &ProvisioningRequestReconciler{Client: f.client, Logger: f.task.logger}
			done, err := r.cleanupIBIPreparation(t.Context(), f.task.object)
			g.Expect(done).To(BeFalse())
			if tc.want != "" {
				g.Expect(err).To(MatchError(ContainSubstring(tc.want)))
			} else {
				g.Expect(err).ToNot(HaveOccurred())
			}
			g.Expect(f.client.Get(t.Context(), client.ObjectKeyFromObject(f.ici), f.ici)).To(Succeed())
			g.Expect(f.ici.GetDeletionTimestamp().IsZero()).To(BeTrue())
		})
	}
}

func TestIBIPreparationCleanupDoesNotTreatReadFailureAsAbsence(t *testing.T) {
	g := NewWithT(t)
	f := newIBIPreparationTestFixture(t)
	denied := apierrors.NewForbidden(schema.GroupResource{Resource: "clusterinstances"}, f.ci.Name, errors.New("denied"))
	c := interceptor.NewClient(f.client, interceptor.Funcs{Get: func(ctx context.Context, base client.WithWatch, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
		if _, ok := object.(*siteconfig.ClusterInstance); ok {
			return denied
		}
		return base.Get(ctx, key, object, options...)
	}})
	r := &ProvisioningRequestReconciler{Client: c, Logger: f.task.logger}
	done, err := r.cleanupIBIPreparation(t.Context(), f.task.object)
	g.Expect(done).To(BeFalse())
	g.Expect(apierrors.IsForbidden(err)).To(BeTrue())
	g.Expect(f.client.Get(t.Context(), client.ObjectKeyFromObject(f.ici), f.ici)).To(Succeed())
	g.Expect(f.ici.GetDeletionTimestamp().IsZero()).To(BeTrue())
}

func TestIBIPreparationTimeoutObservesFreshHandoff(t *testing.T) {
	g := NewWithT(t)
	f := newIBIPreparationTestFixture(t)
	_, err := f.task.reconcileIBIPreparation(t.Context(), f.ci.Name)
	g.Expect(err).ToNot(HaveOccurred())
	f.reload(t)
	stale := f.ici.DeepCopy()
	completed := time.Now().Add(-time.Minute).UTC().Truncate(time.Second)
	f.ici.Object["status"] = map[string]any{"preProvisioning": map[string]any{"phase": "Completed"}, "conditions": []any{map[string]any{"type": ibiPreparationCondition, "status": "True", "lastTransitionTime": completed.Format(time.RFC3339)}}}
	g.Expect(f.client.Status().Update(t.Context(), f.ici)).To(Succeed())
	ibiPreparationStatus(f.task.object).StartedAt = &metav1.Time{Time: time.Now().Add(-time.Hour)}
	_, err = f.task.observeIBIPreparation(t.Context(), stale)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(ibiPreparationStatus(f.task.object).CompletedAt).ToNot(BeNil())
	g.Expect(ibiPreparationStatus(f.task.object).CancellationStartedAt).To(BeNil(), "a delayed cache must not cancel an already completed handoff")
}

func TestIBIPreparationMissedEventsStillBoundHostRelease(t *testing.T) {
	g := NewWithT(t)
	f := newIBIPreparationTestFixture(t)
	_, err := f.task.reconcileIBIPreparation(t.Context(), f.ci.Name)
	g.Expect(err).ToNot(HaveOccurred())
	f.reload(t)
	f.ici.Object["status"] = map[string]any{"preProvisioning": map[string]any{"phase": "Completed", "overallDeadline": time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)}}
	g.Expect(f.client.Status().Update(t.Context(), f.ici)).To(Succeed())
	_, err = f.task.observeIBIPreparation(t.Context(), f.ici)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(ibiPreparationStatus(f.task.object).CancellationStartedAt).ToNot(BeNil())
	g.Expect(ibiPreparationStatus(f.task.object).CompletedAt).To(BeNil())
}

func TestIBIPreparationOverallTimeoutCancelsBeforeFailure(t *testing.T) {
	g := NewWithT(t)
	f := newIBIPreparationTestFixture(t)
	f.task.object.Status.ObservedGeneration = f.task.object.Generation
	f.task.object.Status.ProvisioningStatus.ProvisioningPhase = provisioningv1alpha1.StateProgressing
	f.task.object.Status.ProvisioningStatus.UpdateTime = metav1.Now()
	ibiPreparationStatus(f.task.object).RequestedAt = &metav1.Time{Time: time.Now().Add(-24 * time.Hour)}
	result := f.task.checkOverallProvisioningTimeout(t.Context())
	g.Expect(result.RequeueAfter).To(BeNumerically(">", 0))
	g.Expect(ibiPreparationStatus(f.task.object).CancellationStartedAt).ToNot(BeNil())
	g.Expect(f.task.object.Status.ProvisioningStatus.ProvisioningPhase).ToNot(Equal(provisioningv1alpha1.StateFailed))
}

func TestIBIPreparationOrdinaryRequestsNeedNoInstaller(t *testing.T) {
	g := NewWithT(t)
	f := newIBIPreparationTestFixture(t)
	f.task.clusterInput.hwMgmtData = map[string]any{}
	f.task.object.Status.Extensions.ClusterDetails = nil
	g.Expect(f.client.Delete(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "target"}})).To(Succeed())
	g.Expect(f.task.validateIBIPreparation(t.Context())).To(Succeed())
	ready, err := f.task.reconcileIBIPreparation(t.Context(), "target")
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(ready).To(BeTrue())
	r := &ProvisioningRequestReconciler{Client: f.client, Logger: f.task.logger}
	ready, err = r.cleanupIBIPreparation(t.Context(), f.task.object)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(ready).To(BeTrue())
	g.Expect(f.client.Get(t.Context(), client.ObjectKeyFromObject(f.ici), f.ici)).To(Succeed())
	_, exists, err := unstructured.NestedMap(f.ici.Object, "spec", "preProvisioning")
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(exists).To(BeFalse())
}

func TestIBIPreparationTrustSnapshotSurvivesSourceRotation(t *testing.T) {
	g := NewWithT(t)
	f := newIBIPreparationTestFixture(t)
	ca, _, err := cert.GenerateSelfSignedCertKey("iso.example.com", nil, nil)
	g.Expect(err).ToNot(HaveOccurred())
	f.task.ibiPreparationConfig()["isoServerCACertRef"] = map[string]any{"name": "iso-trust"}
	source := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "iso-trust", Namespace: "templates"}, Data: map[string]string{"ca-bundle.crt": string(ca)}}
	g.Expect(f.client.Create(t.Context(), source)).To(Succeed())
	_, err = f.task.reconcileIBIPreparation(t.Context(), f.ci.Name)
	g.Expect(err).ToNot(HaveOccurred())
	f.reload(t)
	name, found, err := unstructured.NestedString(f.ici.Object, "spec", "preProvisioning", "isoServerCACertRef", "name")
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(found).To(BeTrue())
	snapshot := &corev1.ConfigMap{}
	g.Expect(f.client.Get(t.Context(), client.ObjectKey{Name: name, Namespace: f.ici.GetNamespace()}, snapshot)).To(Succeed())
	g.Expect(snapshot.Data["ca-bundle.crt"]).To(Equal(string(ca)))
	g.Expect(snapshot.Immutable).ToNot(BeNil())
	g.Expect(*snapshot.Immutable).To(BeTrue())
	g.Expect(metav1.GetControllerOf(snapshot).UID).To(Equal(f.task.object.UID))
	g.Expect(ibiPreparationStatus(f.task.object).ISOServerCABundleDigest).ToNot(BeEmpty())
	rotated, _, err := cert.GenerateSelfSignedCertKey("replacement.example.com", nil, nil)
	g.Expect(err).ToNot(HaveOccurred())
	source.Data["ca-bundle.crt"] = string(rotated)
	g.Expect(f.client.Update(t.Context(), source)).To(Succeed())
	_, err = f.task.reconcileIBIPreparation(t.Context(), f.ci.Name)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(f.client.Get(t.Context(), client.ObjectKeyFromObject(snapshot), snapshot)).To(Succeed())
	g.Expect(snapshot.Data["ca-bundle.crt"]).To(Equal(string(ca)), "an active operation must retain its accepted trust")
	g.Expect(f.client.Delete(t.Context(), snapshot)).To(Succeed())
	_, err = f.task.reconcileIBIPreparation(t.Context(), f.ci.Name)
	g.Expect(err).To(MatchError(ContainSubstring("differs from the accepted operation")), "a deleted snapshot cannot silently adopt changed trust")
}

func TestIBIPreparationRejectsMisboundHostsBeforeDelivery(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*ibiPreparationTestFixture)
	}{
		{name: "wrong host reference", change: func(f *ibiPreparationTestFixture) {
			f.ici.Object["spec"].(map[string]any)["bareMetalHostRef"] = map[string]any{"name": "another-host", "namespace": "inventory"}
		}},
		{name: "changed BMC", change: func(f *ibiPreparationTestFixture) {
			f.host.Spec.BMC.Address = "redfish+https://192.0.2.2/redfish/v1/Systems/1"
		}},
		{name: "changed boot MAC", change: func(f *ibiPreparationTestFixture) { f.host.Spec.BootMACAddress = "02:00:00:00:00:02" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			f := newIBIPreparationTestFixture(t)
			tc.change(f)
			g.Expect(f.client.Update(t.Context(), f.host)).To(Succeed())
			g.Expect(f.client.Update(t.Context(), f.ici)).To(Succeed())
			_, err := f.task.reconcileIBIPreparation(t.Context(), f.ci.Name)
			g.Expect(err).To(HaveOccurred())
			f.reload(t)
			_, found, err := unstructured.NestedMap(f.ici.Object, "spec", "preProvisioning")
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(found).To(BeFalse())
		})
	}
}

func TestIBIPreparationHardwareInputMergeAndSchema(t *testing.T) {
	for _, invalid := range []bool{false, true} {
		t.Run(fmt.Sprint(invalid), func(t *testing.T) {
			g := NewWithT(t)
			f := newIBIPreparationTestFixture(t)
			encoded, err := json.Marshal(f.task.ibiPreparationConfig())
			g.Expect(err).ToNot(HaveOccurred())
			defaults := &provisioningv1alpha1.IBIPreProvisioning{}
			g.Expect(json.Unmarshal(encoded, defaults)).To(Succeed())
			ct := &provisioningv1alpha1.ClusterTemplate{Spec: provisioningv1alpha1.ClusterTemplateSpec{
				TemplateDefaults: provisioningv1alpha1.TemplateDefaults{HwMgmtDefaults: provisioningv1alpha1.HwMgmtDefaults{
					IBIPreProvisioning: defaults, NodeGroupData: []hwmgmtv1alpha1.NodeGroupData{{Name: "controller", Role: "master"}},
				}},
				TemplateParameterSchema: runtime.RawExtension{Raw: []byte(`{"type":"object","properties":{"hwMgmtParameters":{"type":"object","properties":{"ibiPreProvisioning":{"type":"object","additionalProperties":false,"properties":{"preProvisioningTimeout":{"type":"string"},"maxRetries":{"type":"integer"}}}}}}}`)},
			}}
			g.Expect(validateIBIPreparationTemplate(ct)).To(Succeed())
			f.task.object.Spec.TemplateParameters.Raw = []byte(`{"hwMgmtParameters":{"ibiPreProvisioning":{"preProvisioningTimeout":"45m","maxRetries":1}}}`)
			if invalid {
				f.task.object.Spec.TemplateParameters.Raw = []byte(`{"hwMgmtParameters":{"ibiPreProvisioning":{"callbackURL":"https://other.example.com"}}}`)
			}
			probes := 0
			f.task.ibiPreparationGateProbe = func(context.Context) error { probes++; return nil }
			err = f.task.validateAndMergeHwMgmtInput(t.Context(), ct)
			if invalid {
				g.Expect(err).To(HaveOccurred())
				g.Expect(probes).To(BeZero(), "undeclared overrides must fail before capability checks or allocation")
				return
			}
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(f.task.ibiPreparationConfig()).To(HaveKeyWithValue("isoDigest", defaults.ISODigest))
			g.Expect(f.task.ibiPreparationConfig()).To(HaveKeyWithValue("preProvisioningTimeout", "45m"))
			g.Expect(f.task.timeouts.ibiPreparation).To(Equal(95*time.Minute + ibiPreparationDeliveryTimeout + ibiPreparationCleanupAllowance))
			g.Expect(defaults.PreProvisioningTimeout).To(BeNil(), "the request override must not mutate the ClusterTemplate")
		})
	}
}

func TestIBIPreparationTimeoutFinishesCleanupBeforeTerminalFailure(t *testing.T) {
	g := NewWithT(t)
	f := newIBIPreparationTestFixture(t)
	_, err := f.task.reconcileIBIPreparation(t.Context(), f.ci.Name)
	g.Expect(err).ToNot(HaveOccurred())
	f.reload(t)
	f.ici.SetFinalizers([]string{"imageclusterinstall.extensions.hive.openshift.io/finalizer"})
	g.Expect(f.client.Update(t.Context(), f.ici)).To(Succeed())
	g.Expect(f.task.startIBIPreparationCancellation(t.Context())).To(Succeed())
	result, err := f.task.run(t.Context())
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(result.RequeueAfter).To(BeNumerically(">", 0))
	f.reload(t)
	g.Expect(f.ci.Annotations).To(HaveKeyWithValue(siteconfig.PausedAnnotation, ibiPreparationPausePrefix+string(f.task.object.UID)))
	result, err = f.task.run(t.Context())
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(result.RequeueAfter).To(BeNumerically(">", 0))
	f.reload(t)
	g.Expect(f.ici.GetDeletionTimestamp().IsZero()).To(BeFalse())
	g.Expect(f.task.object.Status.ProvisioningStatus.ProvisioningPhase).ToNot(Equal(provisioningv1alpha1.StateFailed))
	f.ici.SetFinalizers(nil)
	g.Expect(f.client.Update(t.Context(), f.ici)).To(Succeed())
	result, err = f.task.run(t.Context())
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(result.IsZero()).To(BeTrue())
	g.Expect(f.task.object.Status.ProvisioningStatus.ProvisioningPhase).To(Equal(provisioningv1alpha1.StateFailed))
	g.Expect(ibiPreparationStatus(f.task.object).Phase).To(Equal(ibiPreparationPhaseFailed))
	result, err = f.task.run(t.Context())
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(result.IsZero()).To(BeTrue(), "a restart after terminal cleanup must not resume normal installation")
}

func TestIBIPreparationIntentSurvivesNodeMetadataOverrides(t *testing.T) {
	for _, invalid := range []bool{false, true} {
		t.Run(fmt.Sprint(invalid), func(t *testing.T) {
			g := NewWithT(t)
			f := newIBIPreparationTestFixture(t)
			ci := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"nodes": []any{map[string]any{
				"extraAnnotations": map[string]any{"ImageClusterInstall": map[string]any{"example.com/node-annotation": "retained"}},
				"extraLabels":      map[string]any{"ImageClusterInstall": map[string]any{"example.com/node-label": "retained"}},
			}}}}}
			if invalid {
				f.task.clusterInput.hwMgmtData = map[string]any{}
				f.task.object.Status.Extensions.ClusterDetails.IBIPreProvisioningStatus = nil
				g.Expect(unstructured.SetNestedStringMap(ci.Object["spec"].(map[string]any)["nodes"].([]any)[0].(map[string]any), map[string]string{ibiPreparationRequiredAnnotation: "true"}, "extraAnnotations", "ImageClusterInstall")).To(Succeed())
			}
			err := f.task.addIBIPreparationIntent(ci)
			if invalid {
				g.Expect(err).To(MatchError(ContainSubstring("reserved IBI preparation annotation")))
				return
			}
			g.Expect(err).ToNot(HaveOccurred())
			actual := &siteconfig.ClusterInstance{}
			g.Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(ci.Object, actual)).To(Succeed())
			annotations, found := actual.Spec.Nodes[0].ExtraAnnotationSearch("ImageClusterInstall", &actual.Spec)
			g.Expect(found).To(BeTrue())
			g.Expect(annotations).To(HaveKeyWithValue(ibiPreparationRequiredAnnotation, "true"))
			g.Expect(annotations).To(HaveKeyWithValue(ibiPreparationRequestAnnotation, string(f.task.object.UID)))
			g.Expect(annotations).To(HaveKeyWithValue("example.com/node-annotation", "retained"))
			labels, found := actual.Spec.Nodes[0].ExtraLabelSearch("ImageClusterInstall", &actual.Spec)
			g.Expect(found).To(BeTrue())
			g.Expect(labels).To(HaveKeyWithValue(provisioningv1alpha1.ProvisioningRequestUIDLabel, string(f.task.object.UID)))
			g.Expect(labels).To(HaveKeyWithValue("example.com/node-label", "retained"))
		})
	}
}

func TestIBIPreparationCompatibilityWithUnchangedComponents(t *testing.T) {
	for _, installed := range []bool{false, true} {
		t.Run(fmt.Sprint(installed), func(t *testing.T) {
			g := NewWithT(t)
			f := newIBIPreparationTestFixture(t)
			f.task.object.Status.Extensions.ClusterDetails = nil
			f.task.object.Spec.TemplateParameters.Raw = []byte(`{}`)
			f.task.clusterInput.hwMgmtData = map[string]any{}
			namespace := &corev1.Namespace{}
			g.Expect(f.client.Get(t.Context(), client.ObjectKey{Name: "target"}, namespace)).To(Succeed())
			namespace.Annotations = nil
			g.Expect(f.client.Update(t.Context(), namespace)).To(Succeed())
			calls, reads, writes := 0, 0, 0
			f.task.client = interceptor.NewClient(f.client, interceptor.Funcs{
				Get: func(ctx context.Context, base client.WithWatch, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
					if object.GetObjectKind().GroupVersionKind().Group == ibiImageClusterInstallGVK.Group {
						reads++
						if !installed {
							return &meta.NoKindMatchError{GroupKind: ibiImageClusterInstallGVK.GroupKind()}
						}
					}
					return base.Get(ctx, key, object, options...)
				},
				List: func(ctx context.Context, base client.WithWatch, object client.ObjectList, options ...client.ListOption) error {
					if object.GetObjectKind().GroupVersionKind().Group == ibiImageClusterInstallGVK.Group {
						reads++
						if !installed {
							return &meta.NoKindMatchError{GroupKind: ibiImageClusterInstallGVK.GroupKind()}
						}
					}
					return base.List(ctx, object, options...)
				},
				Patch: func(ctx context.Context, base client.WithWatch, object client.Object, patch client.Patch, options ...client.PatchOption) error {
					if object.GetObjectKind().GroupVersionKind().Group == ibiImageClusterInstallGVK.Group {
						writes++
					}
					return base.Patch(ctx, object, patch, options...)
				},
				Delete: func(ctx context.Context, base client.WithWatch, object client.Object, options ...client.DeleteOption) error {
					if object.GetObjectKind().GroupVersionKind().Group == ibiImageClusterInstallGVK.Group {
						writes++
					}
					return base.Delete(ctx, object, options...)
				},
				Create: func(_ context.Context, _ client.WithWatch, obj client.Object, options ...client.CreateOption) error {
					calls++
					g.Expect((&client.CreateOptions{}).ApplyOptions(options).DryRun).To(ContainElement(metav1.DryRunAll))
					if installed {
						return nil
					} // Legacy admission ignores the gate.
					return &meta.NoKindMatchError{GroupKind: ibiImageClusterInstallGVK.GroupKind()}
				},
			})
			ct := &provisioningv1alpha1.ClusterTemplate{Spec: provisioningv1alpha1.ClusterTemplateSpec{TemplateDefaults: provisioningv1alpha1.TemplateDefaults{HwMgmtDefaults: provisioningv1alpha1.HwMgmtDefaults{
				NodeGroupData: []hwmgmtv1alpha1.NodeGroupData{{Name: "controller", Role: "master"}},
			}}}}
			g.Expect(validateIBIPreparationTemplate(ct)).To(Succeed())
			g.Expect(f.task.validateAndMergeHwMgmtInput(t.Context(), ct)).To(Succeed())
			ready, err := f.task.reconcileIBIPreparation(t.Context(), "target")
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(ready).To(BeTrue())
			r := &ProvisioningRequestReconciler{Client: f.task.client, Logger: f.task.logger}
			ready, err = r.cleanupIBIPreparation(t.Context(), f.task.object)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(ready).To(BeTrue())
			g.Expect(calls).To(BeZero(), "ordinary validation and installation must not probe the preparation API")
			g.Expect(reads+writes).To(BeZero(), "ordinary request paths must work without reading or mutating an ICI")

			// The same hub must reject an opted-in request before recording
			// accepted intent or reaching hardware allocation.
			f.task.clusterInput.hwMgmtData[validation.IBIPreProvisioningKey] = newIBIPreparationTestFixture(t).task.ibiPreparationConfig()
			f.task.ibiPreparationGateProbe = nil
			g.Expect(f.task.validateIBIPreparation(t.Context())).To(HaveOccurred())
			g.Expect(calls).To(Equal(1))
			g.Expect(ibiPreparationStatus(f.task.object)).To(BeNil())
			g.Expect(f.client.Get(t.Context(), client.ObjectKeyFromObject(f.host), f.host)).To(Succeed())
			g.Expect(f.host.Spec.Online).To(BeFalse())
			g.Expect(f.host.Spec.Image).To(BeNil())
		})
	}
}

func TestIBIPreparationIntentPreservesClusterMetadataFallback(t *testing.T) {
	for _, field := range []string{"none", "extraAnnotations", "extraLabels"} {
		t.Run(field, func(t *testing.T) {
			g := NewWithT(t)
			f := newIBIPreparationTestFixture(t)
			node := map[string]any{}
			if field != "none" {
				node[field] = map[string]any{"ImageClusterInstall": map[string]any{"example.com/node": "retained"}}
			}
			ci := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{
				"extraAnnotations": map[string]any{"ImageClusterInstall": map[string]any{"example.com/cluster": "retained"}},
				"extraLabels":      map[string]any{"ImageClusterInstall": map[string]any{"example.com/cluster": "retained"}},
				"nodes":            []any{node},
			}}}
			g.Expect(f.task.addIBIPreparationIntent(ci)).To(Succeed())
			actual := &siteconfig.ClusterInstance{}
			g.Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(ci.Object, actual)).To(Succeed())
			annotations, found := actual.Spec.Nodes[0].ExtraAnnotationSearch("ImageClusterInstall", &actual.Spec)
			g.Expect(found).To(BeTrue())
			g.Expect(annotations).To(HaveKeyWithValue(ibiPreparationRequiredAnnotation, "true"))
			labels, found := actual.Spec.Nodes[0].ExtraLabelSearch("ImageClusterInstall", &actual.Spec)
			g.Expect(found).To(BeTrue())
			g.Expect(labels).To(HaveKeyWithValue(provisioningv1alpha1.ProvisioningRequestUIDLabel, string(f.task.object.UID)))
			for name, values := range map[string]map[string]string{"extraAnnotations": annotations, "extraLabels": labels} {
				if field == name {
					g.Expect(values).To(HaveKeyWithValue("example.com/node", "retained"))
					g.Expect(values).ToNot(HaveKey("example.com/cluster"), "SiteConfig intentionally uses node overrides for this kind")
				} else {
					g.Expect(values).To(HaveKeyWithValue("example.com/cluster", "retained"), "the original cluster-level fallback must remain effective")
				}
			}
		})
	}
}
