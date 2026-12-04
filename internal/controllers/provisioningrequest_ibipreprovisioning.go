/*
SPDX-FileCopyrightText: Red Hat

SPDX-License-Identifier: Apache-2.0
*/

package controllers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	metal3v1alpha1 "github.com/metal3-io/baremetal-operator/apis/metal3.io/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	k8sptr "k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	provisioningv1alpha1 "github.com/openshift-kni/oran-o2ims/api/provisioning/v1alpha1"
	"github.com/openshift-kni/oran-o2ims/internal/constants"
	ctlrutils "github.com/openshift-kni/oran-o2ims/internal/controllers/utils"
	typederrors "github.com/openshift-kni/oran-o2ims/internal/typed-errors"
	"github.com/openshift-kni/oran-o2ims/internal/validation"
	siteconfig "github.com/stolostron/siteconfig/api/v1alpha1"
)

const (
	ibiPreparationRequiredAnnotation = "imageclusterinstall.extensions.hive.openshift.io/preparation-required"
	ibiPreparationRequestAnnotation  = "provisioningrequest.clcm.openshift.io/ibi-preparation-request"
	ibiPreparationCondition          = "PreProvisioningCompleted"
	ibiPreparationDeliveryTimeout    = 10 * time.Minute
	ibiPreparationCleanupAllowance   = 10 * time.Minute
	ibiPreparationFieldManager       = "o-cloud-manager-ibi-preparation"
	ibiPreparationOwnedByLabel       = "siteconfig.open-cluster-management.io/owned-by"
	ibiPreparationAPITimeout         = 30 * time.Second
	ibiPreparationPhaseFailed        = "Failed"
	ibiPreparationPausePrefix        = "o-cloud-manager:ibi-preparation-cleanup:"
)

var ibiImageClusterInstallGVK = schema.GroupVersionKind{
	Group: "extensions.hive.openshift.io", Version: "v1alpha1", Kind: "ImageClusterInstall",
}

// get is used by a fresh API read at timeout boundaries; normal reads use the cache.
//+kubebuilder:rbac:groups=extensions.hive.openshift.io,resources=imageclusterinstalls,verbs=get;list;watch;patch;delete
// A dry-run admission probe is created only in the operator namespace.
//+kubebuilder:rbac:groups=extensions.hive.openshift.io,resources=imageclusterinstalls,verbs=create,namespace=system

func newIBIImageClusterInstall() *unstructured.Unstructured {
	object := &unstructured.Unstructured{}
	object.SetGroupVersionKind(ibiImageClusterInstallGVK)
	return object
}

func (t *provisioningRequestReconcilerTask) ibiPreparationConfig() map[string]any {
	if t.clusterInput == nil {
		return nil
	}
	config, _ := t.clusterInput.hwMgmtData[validation.IBIPreProvisioningKey].(map[string]any)
	return config
}

func ibiPreparationStatus(object *provisioningv1alpha1.ProvisioningRequest) *provisioningv1alpha1.IBIPreProvisioningStatus {
	if object.Status.Extensions.ClusterDetails == nil {
		return nil
	}
	return object.Status.Extensions.ClusterDetails.IBIPreProvisioningStatus
}

func preparationConfigurationHash(config map[string]any) (string, error) {
	encoded, err := json.Marshal(config)
	if err != nil {
		return "", fmt.Errorf("encode preparation configuration: %w", err)
	}
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:]), nil
}

func ibiPreparationDefaultsToMap(defaults *provisioningv1alpha1.IBIPreProvisioning) map[string]any {
	if defaults == nil {
		return nil
	}
	config := map[string]any{}
	if defaults.ISOURL != "" {
		config["isoURL"] = defaults.ISOURL
	}
	if defaults.ISODigest != "" {
		config["isoDigest"] = defaults.ISODigest
	}
	if defaults.ISOPreProvisioning != nil {
		capabilities := map[string]any{}
		if defaults.ISOPreProvisioning.ProtocolVersion != 0 {
			capabilities["protocolVersion"] = defaults.ISOPreProvisioning.ProtocolVersion
		}
		if defaults.ISOPreProvisioning.BootstrapDigest != "" {
			capabilities["bootstrapDigest"] = defaults.ISOPreProvisioning.BootstrapDigest
		}
		config["isoPreProvisioning"] = capabilities
	}
	if defaults.ISOServerCACertRef != nil {
		config["isoServerCACertRef"] = map[string]any{"name": defaults.ISOServerCACertRef.Name}
	}
	if defaults.PreProvisioningTimeout != nil {
		config["preProvisioningTimeout"] = defaults.PreProvisioningTimeout.Duration.String()
	}
	if defaults.RetryBackoff != nil {
		config["retryBackoff"] = defaults.RetryBackoff.Duration.String()
	}
	if defaults.MaxRetries != 0 {
		config["maxRetries"] = defaults.MaxRetries
	}
	return config
}

func (t *provisioningRequestReconcilerTask) validateIBIPreparation(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, ibiPreparationAPITimeout)
	defer cancel()
	config := t.ibiPreparationConfig()
	status := ibiPreparationStatus(t.object)
	if t.clusterInput != nil {
		if _, present := t.clusterInput.hwMgmtData[validation.IBIPreProvisioningKey]; present && config == nil {
			return typederrors.NewInputError("ibiPreProvisioning must be an object")
		}
	}
	if config == nil {
		if status != nil && status.CompletedAt != nil && ctlrutils.IsClusterProvisionCompleted(t.object) {
			return nil
		}
		if status != nil {
			return typederrors.NewInputError("IBI preparation configuration cannot be removed from an accepted operation")
		}
		return nil
	}
	if err := validation.ValidateIBIPreProvisioning(config, true); err != nil {
		return typederrors.NewInputError("invalid IBI preparation configuration: %w", err)
	}
	nodes, _ := t.clusterInput.clusterInstanceData["nodes"].([]any)
	if len(nodes) != 1 {
		return typederrors.NewInputError("automated IBI preparation requires exactly one target node")
	}
	if status == nil && ctlrutils.IsClusterProvisionCompleted(t.object) {
		return typederrors.NewInputError("IBI preparation cannot be added to a provisioned cluster")
	}
	digest, err := preparationConfigurationHash(config)
	if err != nil {
		return err
	}
	if status != nil && status.ConfigurationHash != "" && status.ConfigurationHash != digest {
		return typederrors.NewInputError("IBI preparation configuration is immutable after target creation")
	}
	budget, err := validation.IBIPreProvisioningBudget(config)
	if err != nil {
		return fmt.Errorf("invalid preparation budget: %w", err)
	}
	t.timeouts.ibiPreparation = budget + ibiPreparationDeliveryTimeout + ibiPreparationCleanupAllowance
	name := t.clusterInput.clusterInstanceData["clusterName"].(string)
	if err := t.validateExistingPreparationTarget(ctx, name, status); err != nil {
		return err
	}
	if status != nil && status.StartedAt != nil {
		return nil
	}
	if _, err := t.preparationSourceCA(ctx, config); err != nil {
		return err
	}
	if t.ibiPreparationGateProbe != nil {
		err = t.ibiPreparationGateProbe(ctx)
	} else {
		err = t.verifyIBIPreparationGate(ctx)
	}
	if err != nil {
		return err
	}
	if status == nil {
		if t.object.UID == "" {
			return fmt.Errorf("preparation requires a ProvisioningRequest UID")
		}
		if t.object.Status.Extensions.ClusterDetails == nil {
			t.object.Status.Extensions.ClusterDetails = &provisioningv1alpha1.ClusterDetails{}
		}
		t.object.Status.Extensions.ClusterDetails.Name = name
		t.object.Status.Extensions.ClusterDetails.IBIPreProvisioningStatus = &provisioningv1alpha1.IBIPreProvisioningStatus{RequestedAt: k8sptr.To(metav1.Now()), Phase: "PendingAllocation"}
		if err := ctlrutils.UpdateK8sCRStatus(ctx, t.client, t.object); err != nil {
			return fmt.Errorf("record preparation intent before allocation: %w", err)
		}
	}
	return nil
}

func (t *provisioningRequestReconcilerTask) validateExistingPreparationTarget(ctx context.Context, name string, status *provisioningv1alpha1.IBIPreProvisioningStatus) error {
	ci := &siteconfig.ClusterInstance{}
	if err := t.client.Get(ctx, client.ObjectKey{Name: name, Namespace: name}, ci); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("check existing preparation target: %w", err)
	}
	if ci.Spec.ExtraAnnotations["ImageClusterInstall"][ibiPreparationRequiredAnnotation] != "true" ||
		ci.Spec.ExtraAnnotations["ImageClusterInstall"][ibiPreparationRequestAnnotation] != string(t.object.UID) ||
		(status != nil && status.ClusterInstanceUID != "" && status.ClusterInstanceUID != ci.UID) {
		return typederrors.NewInputError("existing ClusterInstance is not this ProvisioningRequest's preparation target")
	}
	return nil
}

// This probes the running admission implementation, rather than inferring gate
// support from a schema or an ignored annotation. It never creates a real ICI.
func (t *provisioningRequestReconcilerTask) verifyIBIPreparationGate(ctx context.Context) error {
	probe := newIBIImageClusterInstall()
	probe.SetName("ibi-preparation-capability-probe")
	probe.SetNamespace(ctlrutils.GetEnvOrDefault(constants.DefaultNamespaceEnvName, constants.DefaultNamespace))
	probe.SetAnnotations(map[string]string{ibiPreparationRequiredAnnotation: "false"})
	probe.Object["spec"] = map[string]any{"hostname": "preparation-probe.example.com", "imageSetRef": map[string]any{"name": "preparation-capability-probe"}}
	base := probe.DeepCopy()
	err := t.client.Create(ctx, probe, client.DryRunAll)
	if err == nil {
		return typederrors.NewInputError("running IBI-O does not enforce the preparation-required creation gate")
	}
	if !strings.Contains(err.Error(), ibiPreparationRequiredAnnotation+" must be true when present") {
		return fmt.Errorf("could not verify IBI-O creation gate before allocation: %w", err)
	}
	probe = base.DeepCopy()
	probe.SetAnnotations(map[string]string{ibiPreparationRequiredAnnotation: "true"})
	if err := t.client.Create(ctx, probe, client.DryRunAll); err != nil {
		return fmt.Errorf("pending preparation creation gate rejected by IBI-O: %w", err)
	}
	// A new CRD alongside an older webhook/controller is insufficient. Verify
	// that the running admission implementation enforces allocated identity.
	probe = base.DeepCopy()
	probe.SetAnnotations(map[string]string{ibiPreparationRequiredAnnotation: "true"})
	probe.Object["spec"].(map[string]any)["preProvisioning"] = preparationInstallerSpec(t.ibiPreparationConfig(), "", "")
	err = t.client.Create(ctx, probe, client.DryRunAll)
	if err == nil {
		return typederrors.NewInputError("running IBI-O does not enforce allocated-host binding for preparation")
	}
	if !strings.Contains(err.Error(), "preProvisioning.expectedHostUID is required") {
		return fmt.Errorf("could not verify IBI-O allocated-host binding before allocation: %w", err)
	}
	probe = base.DeepCopy()
	probe.SetAnnotations(map[string]string{ibiPreparationRequiredAnnotation: "true"})
	// Strict validation prevents an older CRD from silently pruning the host
	// identity that the controller must enforce before boot.
	probe.Object["spec"].(map[string]any)["preProvisioning"] = preparationInstallerSpec(t.ibiPreparationConfig(), "", "00000000-0000-0000-0000-000000000001")
	if err := t.client.Create(ctx, probe, &client.CreateOptions{DryRun: []string{metav1.DryRunAll}, Raw: &metav1.CreateOptions{FieldValidation: metav1.FieldValidationStrict}}); err != nil {
		return fmt.Errorf("preparation API does not support allocated-host binding: %w", err)
	}
	return nil
}

func (t *provisioningRequestReconcilerTask) preparationSourceCA(ctx context.Context, config map[string]any) (string, error) {
	reference, exists := config["isoServerCACertRef"].(map[string]any)
	if !exists {
		return "", nil
	}
	name, _ := reference["name"].(string)
	object := &corev1.ConfigMap{}
	if err := t.client.Get(ctx, client.ObjectKey{Name: name, Namespace: t.ctDetails.namespace}, object); err != nil {
		return "", fmt.Errorf("read template IBI ISO CA ConfigMap %s/%s: %w", t.ctDetails.namespace, name, err)
	}
	ca := object.Data["ca-bundle.crt"]
	if !x509.NewCertPool().AppendCertsFromPEM([]byte(ca)) {
		return "", typederrors.NewInputError("IBI ISO CA ConfigMap %s/%s must contain PEM certificates in ca-bundle.crt", object.Namespace, name)
	}
	return ca, nil
}

func (t *provisioningRequestReconcilerTask) addIBIPreparationIntent(ci *unstructured.Unstructured) error {
	spec, ok := ci.Object["spec"].(map[string]any)
	if !ok {
		return fmt.Errorf("cluster instance has no object spec")
	}
	if err := t.addIBIPreparationMetadata(spec, false); err != nil {
		return err
	}
	nodes, _, err := unstructured.NestedSlice(ci.Object, "spec", "nodes")
	if err != nil {
		return fmt.Errorf("read preparation target nodes: %w", err)
	}
	for i, raw := range nodes {
		node, ok := raw.(map[string]any)
		if !ok {
			return fmt.Errorf("preparation target node %d is not an object", i)
		}
		// SiteConfig falls back to cluster metadata only when the node has
		// no entry for this kind. Populate reserved intent in overrides
		// without creating maps that would hide cluster-level metadata.
		if err := t.addIBIPreparationMetadata(node, true); err != nil {
			return fmt.Errorf("target node %d preparation metadata: %w", i, err)
		}
	}
	if nodes != nil {
		if err := unstructured.SetNestedSlice(ci.Object, nodes, "spec", "nodes"); err != nil {
			return fmt.Errorf("record preparation metadata on nodes: %w", err)
		}
	}
	return nil
}

func (t *provisioningRequestReconcilerTask) addIBIPreparationMetadata(scope map[string]any, nodeOverrides bool) error {
	config := t.ibiPreparationConfig()
	annotations, hasAnnotations, err := unstructured.NestedStringMap(scope, "extraAnnotations", "ImageClusterInstall")
	if err != nil {
		return fmt.Errorf("read installer annotations: %w", err)
	}
	if config == nil && ibiPreparationStatus(t.object) == nil {
		for _, key := range []string{ibiPreparationRequiredAnnotation, ibiPreparationRequestAnnotation} {
			if _, exists := annotations[key]; exists {
				return typederrors.NewInputError("reserved IBI preparation annotation %s requires hwMgmt preparation configuration", key)
			}
		}
		return nil
	}
	if t.object.UID == "" {
		return fmt.Errorf("preparation intent requires the ProvisioningRequest UID")
	}
	if annotations == nil {
		annotations = map[string]string{}
	}
	for name, expected := range map[string]string{ibiPreparationRequiredAnnotation: "true", ibiPreparationRequestAnnotation: string(t.object.UID)} {
		if old, exists := annotations[name]; exists && old != expected {
			return typederrors.NewInputError("reserved IBI preparation annotation %s conflicts with the request", name)
		}
		annotations[name] = expected
	}
	if !nodeOverrides || hasAnnotations {
		if err := unstructured.SetNestedStringMap(scope, annotations, "extraAnnotations", "ImageClusterInstall"); err != nil {
			return fmt.Errorf("set preparation intent: %w", err)
		}
	}
	labels, hasLabels, err := unstructured.NestedStringMap(scope, "extraLabels", "ImageClusterInstall")
	if err != nil {
		return fmt.Errorf("read installer labels: %w", err)
	}
	// Preserve SiteConfig's per-kind fallback independently for annotations
	// and labels. Creating an otherwise absent node map would hide unrelated
	// cluster-level metadata.
	if nodeOverrides && !hasLabels {
		return nil
	}
	if labels == nil {
		labels = map[string]string{}
	}
	labels[provisioningv1alpha1.ProvisioningRequestNameLabel] = t.object.Name
	labels[provisioningv1alpha1.ProvisioningRequestUIDLabel] = string(t.object.UID)
	if err := unstructured.SetNestedStringMap(scope, labels, "extraLabels", "ImageClusterInstall"); err != nil {
		return fmt.Errorf("set installer ownership labels: %w", err)
	}
	return nil
}

func validateIBIPreparationTemplate(template *provisioningv1alpha1.ClusterTemplate) error {
	var parameterSchema map[string]any
	if len(template.Spec.TemplateParameterSchema.Raw) > 0 {
		if err := json.Unmarshal(template.Spec.TemplateParameterSchema.Raw, &parameterSchema); err != nil {
			return fmt.Errorf("decode preparation request schema: %w", err)
		}
	}
	if err := validation.ValidateIBIPreProvisioningTemplateDefaults(ibiPreparationDefaultsToMap(template.Spec.TemplateDefaults.HwMgmtDefaults.IBIPreProvisioning), parameterSchema); err != nil {
		return fmt.Errorf("invalid IBI preparation defaults: %w", err)
	}
	return nil
}

func (t *provisioningRequestReconcilerTask) preparationICI(ctx context.Context, ci *siteconfig.ClusterInstance) (*unstructured.Unstructured, error) {
	objects := &unstructured.UnstructuredList{}
	objects.SetGroupVersionKind(ibiImageClusterInstallGVK.GroupVersion().WithKind("ImageClusterInstallList"))
	if err := t.client.List(ctx, objects, client.InNamespace(ci.Namespace), client.MatchingLabels{ibiPreparationOwnedByLabel: ci.Namespace + "_" + ci.Name}); err != nil {
		return nil, fmt.Errorf("find the preparation ImageClusterInstall: %w", err)
	}
	if len(objects.Items) == 0 {
		return nil, apierrors.NewNotFound(ibiImageClusterInstallGVK.GroupVersion().WithResource("imageclusterinstalls").GroupResource(), ci.Name)
	}
	if len(objects.Items) != 1 {
		return nil, fmt.Errorf("expected one preparation ImageClusterInstall, found %d", len(objects.Items))
	}
	ici := objects.Items[0].DeepCopy()
	if ici.GetAnnotations()[ibiPreparationRequiredAnnotation] != "true" || ici.GetAnnotations()[ibiPreparationRequestAnnotation] != string(t.object.UID) {
		return nil, fmt.Errorf("installer lacks this request's creation-time preparation intent")
	}
	status := ibiPreparationStatus(t.object)
	if status.ImageClusterInstallUID != "" && (ici.GetUID() != status.ImageClusterInstallUID || ici.GetName() != status.ImageClusterInstallName) {
		return nil, fmt.Errorf("preparation ImageClusterInstall was replaced")
	}
	return ici, nil
}

func (t *provisioningRequestReconcilerTask) preparationCAReference(ctx context.Context, config map[string]any, namespace string) (string, error) {
	if _, exists := config["isoServerCACertRef"]; !exists {
		return "", nil
	}
	suffix := sha256.Sum256([]byte(t.object.UID))
	name := "ibi-iso-ca-" + hex.EncodeToString(suffix[:8])
	existing := &corev1.ConfigMap{}
	if err := t.client.Get(ctx, client.ObjectKey{Name: name, Namespace: namespace}, existing); err == nil {
		owner := metav1.GetControllerOf(existing)
		if owner == nil || owner.UID != t.object.UID || existing.Immutable == nil || !*existing.Immutable || existing.Data["ca-bundle.crt"] == "" {
			return "", fmt.Errorf("preparation CA ConfigMap has unexpected ownership or content")
		}
		if err := t.bindPreparationTrust(ctx, existing.Data["ca-bundle.crt"]); err != nil {
			return "", err
		}
		return name, nil
	} else if !apierrors.IsNotFound(err) {
		return "", fmt.Errorf("read copied preparation trust: %w", err)
	}
	ca, err := t.preparationSourceCA(ctx, config)
	if err != nil {
		return "", err
	}
	if err := t.bindPreparationTrust(ctx, ca); err != nil {
		return "", err
	}
	object := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace,
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(t.object, provisioningv1alpha1.GroupVersion.WithKind("ProvisioningRequest"))}},
		Immutable: k8sptr.To(true), Data: map[string]string{"ca-bundle.crt": ca}}
	if err := t.client.Create(ctx, object); err != nil {
		return "", fmt.Errorf("copy preparation trust: %w", err)
	}
	return name, nil
}

func (t *provisioningRequestReconcilerTask) bindPreparationTrust(ctx context.Context, ca string) error {
	digest := sha256.Sum256([]byte(ca))
	encoded := hex.EncodeToString(digest[:])
	status := ibiPreparationStatus(t.object)
	if status == nil {
		return fmt.Errorf("preparation intent must precede copying trust")
	}
	if status.ISOServerCABundleDigest != "" {
		if status.ISOServerCABundleDigest != encoded {
			return fmt.Errorf("copied preparation trust differs from the accepted operation")
		}
		return nil
	}
	status.ISOServerCABundleDigest = encoded
	if err := ctlrutils.UpdateK8sCRStatus(ctx, t.client, t.object); err != nil {
		return fmt.Errorf("bind preparation trust before delivery: %w", err)
	}
	return nil
}

func preparationInstallerSpec(config map[string]any, caName, hostUID string) map[string]any {
	result := map[string]any{"expectedHostUID": hostUID}
	for _, name := range []string{"isoURL", "isoDigest", "maxRetries", "retryBackoff"} {
		if value, exists := config[name]; exists {
			result[name] = value
		}
	}
	if value, exists := config["preProvisioningTimeout"]; exists {
		result["timeout"] = value
	}
	if caName != "" {
		result["isoServerCACertRef"] = map[string]any{"name": caName}
	}
	return result
}

func (t *provisioningRequestReconcilerTask) deliverPreparationConfig(ctx context.Context, ici *unstructured.Unstructured) error {
	caName, err := t.preparationCAReference(ctx, t.ibiPreparationConfig(), ici.GetNamespace())
	if err != nil {
		return err
	}
	desired := preparationInstallerSpec(t.ibiPreparationConfig(), caName, string(ibiPreparationStatus(t.object).TargetHostUID))
	current, found, err := unstructured.NestedMap(ici.Object, "spec", "preProvisioning")
	if err != nil {
		return fmt.Errorf("read installer preparation configuration: %w", err)
	}
	if found {
		left, err := json.Marshal(current)
		if err != nil {
			return fmt.Errorf("encode current installer configuration: %w", err)
		}
		right, err := json.Marshal(desired)
		if err != nil {
			return fmt.Errorf("encode desired installer configuration: %w", err)
		}
		if !bytes.Equal(left, right) {
			return fmt.Errorf("installer preparation configuration differs from the accepted request")
		}
		return nil
	}
	if !ici.GetDeletionTimestamp().IsZero() {
		return fmt.Errorf("preparation ImageClusterInstall is deleting")
	}
	patch, err := json.Marshal([]map[string]any{
		{"op": "test", "path": "/metadata/uid", "value": string(ici.GetUID())},
		{"op": "test", "path": "/metadata/resourceVersion", "value": ici.GetResourceVersion()},
		{"op": "add", "path": "/spec/preProvisioning", "value": desired},
	})
	if err != nil {
		return fmt.Errorf("encode guarded preparation patch: %w", err)
	}
	if err := t.client.Patch(ctx, ici, client.RawPatch(types.JSONPatchType, patch), client.FieldOwner(ibiPreparationFieldManager)); err != nil {
		return fmt.Errorf("deliver preparation configuration: %w", err)
	}
	return nil
}

func (t *provisioningRequestReconcilerTask) setIBIPreparationProgress(ctx context.Context, phase, message string, complete bool) error {
	conditionStatus := metav1.ConditionFalse
	if complete {
		conditionStatus = metav1.ConditionTrue
	}
	status := ibiPreparationStatus(t.object)
	previous := meta.FindStatusCondition(t.object.Status.Conditions, string(provisioningv1alpha1.PRconditionTypes.IBIPreProvisioningCompleted))
	if status.Phase == phase && previous != nil && previous.Status == conditionStatus && previous.Message == message && previous.ObservedGeneration == t.object.Generation {
		return nil
	}
	status.Phase = phase
	ctlrutils.SetStatusCondition(&t.object.Status.Conditions, provisioningv1alpha1.PRconditionTypes.IBIPreProvisioningCompleted,
		provisioningv1alpha1.ConditionReason(phase), conditionStatus, message)
	meta.FindStatusCondition(t.object.Status.Conditions, string(provisioningv1alpha1.PRconditionTypes.IBIPreProvisioningCompleted)).ObservedGeneration = t.object.Generation
	if phase == ibiPreparationPhaseFailed {
		ctlrutils.SetProvisioningStateFailed(t.object, message)
	} else {
		ctlrutils.SetProvisioningStateInProgress(t.object, message)
	}
	if err := ctlrutils.UpdateK8sCRStatus(ctx, t.client, t.object); err != nil {
		return fmt.Errorf("record IBI preparation progress: %w", err)
	}
	return nil
}

// reconcileIBIPreparation follows hardware allocation and CI creation. Ordinary
// cluster installation timing begins only after the durable handoff condition.
func (t *provisioningRequestReconcilerTask) reconcileIBIPreparation(ctx context.Context, name string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, ibiPreparationAPITimeout)
	defer cancel()
	config := t.ibiPreparationConfig()
	if config == nil {
		return true, nil
	}
	status := ibiPreparationStatus(t.object)
	if status == nil {
		return false, fmt.Errorf("preparation intent was not recorded before allocation")
	}
	ci := &siteconfig.ClusterInstance{}
	if err := t.client.Get(ctx, client.ObjectKey{Name: name, Namespace: name}, ci); err != nil {
		return false, fmt.Errorf("read preparation ClusterInstance: %w", err)
	}
	if !ci.DeletionTimestamp.IsZero() {
		return false, fmt.Errorf("preparation ClusterInstance is deleting")
	}
	if status.ClusterInstanceUID != "" && ci.UID != status.ClusterInstanceUID {
		return false, fmt.Errorf("preparation ClusterInstance was replaced")
	}
	if status.StartedAt == nil {
		status.ClusterInstanceUID = ci.UID
		digest, err := preparationConfigurationHash(config)
		if err != nil {
			return false, err
		}
		status.ConfigurationHash = digest
		status.StartedAt = k8sptr.To(metav1.Now())
		if err := ctlrutils.UpdateK8sCRStatus(ctx, t.client, t.object); err != nil {
			return false, fmt.Errorf("pin preparation target before configuration delivery: %w", err)
		}
	}
	if status.CompletedAt != nil && ctlrutils.IsClusterProvisionCompleted(t.object) {
		return true, nil
	}
	if status.ImageClusterInstallUID == "" && ci.Status.ObservedGeneration != ci.Generation {
		if time.Since(status.StartedAt.Time) > ibiPreparationDeliveryTimeout {
			return false, t.startIBIPreparationCancellation(ctx)
		}
		return false, t.setIBIPreparationProgress(ctx, "WaitingForTarget", "IBI preparation: waiting for SiteConfig to apply the target manifests", false)
	}
	ici, err := t.preparationICI(ctx, ci)
	if err != nil && !apierrors.IsNotFound(err) {
		return false, err
	}
	if apierrors.IsNotFound(err) {
		if status.CompletedAt != nil {
			return false, fmt.Errorf("preparation installer disappeared before cluster installation completed")
		}
		if time.Since(status.StartedAt.Time) > ibiPreparationDeliveryTimeout {
			return false, t.startIBIPreparationCancellation(ctx)
		}
		return false, t.setIBIPreparationProgress(ctx, "WaitingForInstaller", "IBI preparation: waiting for SiteConfig to create the gated installer", false)
	}
	if !ici.GetDeletionTimestamp().IsZero() {
		return false, fmt.Errorf("preparation ImageClusterInstall is deleting")
	}
	if status.CompletedAt != nil {
		return true, nil
	}
	if err := t.bindPreparationHost(ctx, ci, ici); err != nil {
		return false, err
	}
	// Status writes decode the API response back into the request and can
	// replace nested pointers. Reacquire before pinning the installer UID.
	status = ibiPreparationStatus(t.object)
	if status.ImageClusterInstallUID == "" {
		status.ImageClusterInstallName = ici.GetName()
		status.ImageClusterInstallUID = ici.GetUID()
		if err := ctlrutils.UpdateK8sCRStatus(ctx, t.client, t.object); err != nil {
			return false, fmt.Errorf("pin installer identity before configuration delivery: %w", err)
		}
	}
	if err := t.deliverPreparationConfig(ctx, ici); err != nil {
		return false, err
	}
	return t.observeIBIPreparation(ctx, ici)
}

func (t *provisioningRequestReconcilerTask) bindPreparationHost(ctx context.Context, ci *siteconfig.ClusterInstance, ici *unstructured.Unstructured) error {
	if len(ci.Spec.Nodes) != 1 || ci.Spec.Nodes[0].HostRef == nil {
		return fmt.Errorf("preparation requires one allocated BareMetalHost reference")
	}
	node := ci.Spec.Nodes[0]
	reference, _, err := unstructured.NestedStringMap(ici.Object, "spec", "bareMetalHostRef")
	if err != nil {
		return fmt.Errorf("read preparation host reference: %w", err)
	}
	if reference["name"] != node.HostRef.Name || reference["namespace"] != node.HostRef.Namespace {
		return fmt.Errorf("installer host reference differs from the allocated target")
	}
	host := &metal3v1alpha1.BareMetalHost{}
	if err := t.client.Get(ctx, client.ObjectKey{Name: node.HostRef.Name, Namespace: node.HostRef.Namespace}, host); err != nil {
		return fmt.Errorf("verify allocated preparation host: %w", err)
	}
	if !host.DeletionTimestamp.IsZero() || host.UID == "" {
		return fmt.Errorf("allocated preparation host is deleting or has no identity")
	}
	if host.Spec.BMC.Address != node.BmcAddress || !strings.EqualFold(host.Spec.BootMACAddress, node.BootMACAddress) {
		return fmt.Errorf("allocated preparation host identity differs from the ClusterInstance")
	}
	status := ibiPreparationStatus(t.object)
	if status.TargetHostUID != "" && status.TargetHostUID != host.UID {
		return fmt.Errorf("allocated preparation host was replaced")
	}
	if status.TargetHostUID == "" {
		status.TargetHostUID = host.UID
		if err := ctlrutils.UpdateK8sCRStatus(ctx, t.client, t.object); err != nil {
			return fmt.Errorf("pin allocated preparation host before delivery: %w", err)
		}
	}
	return nil
}

func (t *provisioningRequestReconcilerTask) observeIBIPreparation(ctx context.Context, ici *unstructured.Unstructured) (bool, error) {
	status := ibiPreparationStatus(t.object)
	phase, _, err := unstructured.NestedString(ici.Object, "status", "preProvisioning", "phase")
	if err != nil {
		return false, fmt.Errorf("read IBI preparation phase: %w", err)
	}
	if phase == "" {
		if time.Since(status.StartedAt.Time) > ibiPreparationDeliveryTimeout {
			return false, t.startIBIPreparationCancellation(ctx)
		}
		return false, t.setIBIPreparationProgress(ctx, "WaitingForPreparation", "IBI preparation: configuration delivered; waiting for the installer to start preparation", false)
	}
	message, _, err := unstructured.NestedString(ici.Object, "status", "preProvisioning", "message")
	if err != nil {
		return false, fmt.Errorf("read preparation diagnostic: %w", err)
	}
	if len(message) > 1024 {
		message = message[:1024]
	}
	conditions, _, err := unstructured.NestedSlice(ici.Object, "status", "conditions")
	if err != nil {
		return false, fmt.Errorf("read preparation conditions: %w", err)
	}
	if phase == "Completed" {
		for _, raw := range conditions {
			condition, ok := raw.(map[string]any)
			if !ok || condition["type"] != ibiPreparationCondition || condition["status"] != "True" {
				continue
			}
			return t.completeIBIPreparation(ctx, condition)
		}
		// The cache may first observe Completed before ownership is released.
		// Read its durable deadline even if no intermediate event was observed.
		deadline, err := t.recordIBIPreparationDeadline(ctx, ici)
		if err != nil {
			return false, err
		}
		if time.Now().After(deadline.Add(ibiPreparationCleanupAllowance)) {
			return false, t.startIBIPreparationCancellation(ctx)
		}
		return false, t.setIBIPreparationProgress(ctx, "ReleasingHost", "IBI preparation: waiting for the installer to release the prepared host", false)
	}
	if !slices.Contains([]string{"PreparingArtifacts", "Booting", "Stopping", "RetryBackoff", "Failed"}, phase) {
		return false, fmt.Errorf("unknown IBI preparation phase %q", phase)
	}
	attempt, _, err := unstructured.NestedInt64(ici.Object, "status", "preProvisioning", "attempt")
	if err != nil || attempt < 1 || attempt > 11 {
		return false, fmt.Errorf("invalid preparation attempt count")
	}
	if status.Attempt != int32(attempt) {
		status.Attempt = int32(attempt)
		if err := ctlrutils.UpdateK8sCRStatus(ctx, t.client, t.object); err != nil {
			return false, fmt.Errorf("record preparation attempt: %w", err)
		}
	}
	parsed, err := t.recordIBIPreparationDeadline(ctx, ici)
	if err != nil {
		return false, err
	}
	if phase != ibiPreparationPhaseFailed && time.Now().After(parsed.Add(ibiPreparationCleanupAllowance)) {
		return false, t.startIBIPreparationCancellation(ctx)
	}
	return false, t.setIBIPreparationProgress(ctx, phase, "IBI preparation: "+message, false)
}

func (t *provisioningRequestReconcilerTask) recordIBIPreparationDeadline(ctx context.Context, ici *unstructured.Unstructured) (time.Time, error) {
	deadline, _, err := unstructured.NestedString(ici.Object, "status", "preProvisioning", "overallDeadline")
	if err != nil {
		return time.Time{}, fmt.Errorf("read preparation deadline: %w", err)
	}
	if deadline == "" {
		return time.Time{}, fmt.Errorf("installer has no durable preparation deadline")
	}
	parsed, err := time.Parse(time.RFC3339, deadline)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid installer preparation deadline: %w", err)
	}
	status := ibiPreparationStatus(t.object)
	if status.OverallDeadline == nil || !status.OverallDeadline.Time.Equal(parsed) {
		status.OverallDeadline = k8sptr.To(metav1.NewTime(parsed))
		if err := ctlrutils.UpdateK8sCRStatus(ctx, t.client, t.object); err != nil {
			return time.Time{}, fmt.Errorf("record installer preparation budget: %w", err)
		}
	}
	return parsed, nil
}

func (t *provisioningRequestReconcilerTask) startIBIPreparationCancellation(ctx context.Context) error {
	status := ibiPreparationStatus(t.object)
	// A coalesced watch or a delayed cache must not turn a completed handoff
	// into a timeout. Read the pinned object directly at this boundary.
	if status.ImageClusterInstallUID != "" {
		fresh := newIBIImageClusterInstall()
		reader := t.noncachedClient
		if reader == nil {
			reader = t.client
		}
		err := reader.Get(ctx, client.ObjectKey{Name: status.ImageClusterInstallName, Namespace: t.object.Status.Extensions.ClusterDetails.Name}, fresh)
		if err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("verify preparation result before cancellation: %w", err)
		}
		if err == nil {
			if fresh.GetUID() != status.ImageClusterInstallUID {
				return fmt.Errorf("preparation installer was replaced before cancellation")
			}
			phase, _, err := unstructured.NestedString(fresh.Object, "status", "preProvisioning", "phase")
			if err != nil {
				return fmt.Errorf("read final preparation state: %w", err)
			}
			conditions, _, err := unstructured.NestedSlice(fresh.Object, "status", "conditions")
			if err != nil {
				return fmt.Errorf("read final preparation outcome: %w", err)
			}
			for _, raw := range conditions {
				condition, ok := raw.(map[string]any)
				if ok && phase == "Completed" && condition["type"] == ibiPreparationCondition && condition["status"] == "True" {
					_, err := t.completeIBIPreparation(ctx, condition)
					return err
				}
			}
		}
	}
	if status.CancellationStartedAt == nil {
		status.CancellationStartedAt = k8sptr.To(metav1.Now())
	}
	return t.setIBIPreparationProgress(ctx, "Cancelling", "IBI preparation timed out; waiting for installer cleanup before releasing resources", false)
}

func (t *provisioningRequestReconcilerTask) completeIBIPreparation(ctx context.Context, condition map[string]any) (bool, error) {
	text, _ := condition["lastTransitionTime"].(string)
	parsed, err := time.Parse(time.RFC3339, text)
	if err != nil {
		return false, fmt.Errorf("preparation handoff has no valid durable completion time: %w", err)
	}
	completed := metav1.NewTime(parsed)
	status := ibiPreparationStatus(t.object)
	if status.CompletedAt == nil {
		status.CompletedAt = &completed
		t.object.Status.Extensions.ClusterDetails.ClusterProvisionStartedAt = &completed
		if err := ctlrutils.UpdateK8sCRStatus(ctx, t.client, t.object); err != nil {
			return false, fmt.Errorf("record completed preparation handoff: %w", err)
		}
	}
	if err := t.setIBIPreparationProgress(ctx, "Completed", "IBI preparation completed; continuing cluster installation", true); err != nil {
		return false, err
	}
	return true, nil
}

func (t *provisioningRequestReconcilerTask) reconcileIBIPreparationCancellation(ctx context.Context) (ctrl.Result, error) {
	status := ibiPreparationStatus(t.object)
	if status.Phase == ibiPreparationPhaseFailed {
		return doNotRequeue(), nil
	}
	r := &ProvisioningRequestReconciler{Client: t.client, NoncachedClient: t.noncachedClient, Logger: t.logger}
	done, err := r.cleanupIBIPreparation(ctx, t.object)
	if err != nil {
		return requeueWithShortInterval(), err
	}
	if !done {
		return requeueWithShortInterval(), nil
	}
	return doNotRequeue(), t.setIBIPreparationProgress(ctx, ibiPreparationPhaseFailed, "IBI preparation timed out; installer cleanup completed", false)
}

// cleanupIBIPreparation establishes a SiteConfig pause barrier before
// deleting the ICI. Its finalizer must finish while allocation and credentials
// still exist. The pause applies only to cancellation, not ordinary updates.
func (r *ProvisioningRequestReconciler) cleanupIBIPreparation(ctx context.Context, request *provisioningv1alpha1.ProvisioningRequest) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, ibiPreparationAPITimeout)
	defer cancel()
	status := ibiPreparationStatus(request)
	name := ""
	if request.Status.Extensions.ClusterDetails != nil {
		name = request.Status.Extensions.ClusterDetails.Name
	}
	if status == nil {
		// Namespace intent survives a lost PR status write. Only namespaces
		// actually controlled by this request UID can identify a target.
		namespaces := &corev1.NamespaceList{}
		if err := r.Client.List(ctx, namespaces, client.MatchingLabels{provisioningv1alpha1.ProvisioningRequestNameLabel: request.Name}); err != nil {
			return false, fmt.Errorf("failed to list namespaces: %w", err)
		}
		for _, namespace := range namespaces.Items {
			owner := metav1.GetControllerOf(&namespace)
			if owner == nil || owner.UID != request.UID || namespace.Annotations[ibiPreparationRequestAnnotation] != string(request.UID) {
				continue
			}
			if name != "" && name != namespace.Name {
				return false, fmt.Errorf("preparation cleanup has multiple target namespaces")
			}
			name = namespace.Name
			status = &provisioningv1alpha1.IBIPreProvisioningStatus{}
		}
		if status == nil {
			return true, nil
		}
	}
	if name == "" {
		return false, fmt.Errorf("preparation cleanup has no target namespace")
	}
	if ready, err := r.pauseIBIPreparation(ctx, request, name, status); err != nil || !ready {
		return false, err
	}
	objects := &unstructured.UnstructuredList{}
	objects.SetGroupVersionKind(ibiImageClusterInstallGVK.GroupVersion().WithKind("ImageClusterInstallList"))
	if err := r.Client.List(ctx, objects, client.InNamespace(name)); err != nil {
		return false, fmt.Errorf("list preparation installers during cleanup: %w", err)
	}
	for i := range objects.Items {
		ici := &objects.Items[i]
		if status.ImageClusterInstallName != "" && ici.GetName() == status.ImageClusterInstallName {
			if ici.GetUID() != status.ImageClusterInstallUID {
				return false, fmt.Errorf("refusing cleanup of a replacement ImageClusterInstall")
			}
		} else {
			if ici.GetAnnotations()[ibiPreparationRequestAnnotation] != string(request.UID) {
				continue
			}
			if status.ImageClusterInstallUID != "" {
				return false, fmt.Errorf("unexpected additional preparation ImageClusterInstall")
			}
		}
		if err := r.preparationDeletionMessage(ctx, request, "Waiting for IBI-O preparation cleanup before releasing allocated hardware"); err != nil {
			return false, err
		}
		if ici.GetDeletionTimestamp().IsZero() {
			if err := r.Client.Delete(ctx, ici, client.Preconditions{UID: k8sptr.To(ici.GetUID()), ResourceVersion: k8sptr.To(ici.GetResourceVersion())}); err != nil && !apierrors.IsNotFound(err) {
				return false, fmt.Errorf("cancel preparation installer: %w", err)
			}
		}
		return false, nil
	}
	return true, r.preparationDeletionMessage(ctx, request, "IBI preparation cleanup completed; deprovisioning allocated hardware")
}

func (r *ProvisioningRequestReconciler) preparationDeletionMessage(ctx context.Context, request *provisioningv1alpha1.ProvisioningRequest, message string) error {
	if request.Status.ProvisioningStatus.ProvisioningPhase != provisioningv1alpha1.StateDeleting || request.Status.ProvisioningStatus.ProvisioningDetails == message {
		return nil
	}
	request.Status.ProvisioningStatus.ProvisioningDetails = message
	request.Status.ProvisioningStatus.UpdateTime = metav1.Now()
	if err := ctlrutils.UpdateK8sCRStatus(ctx, r.Client, request); err != nil {
		return fmt.Errorf("record preparation deletion progress: %w", err)
	}
	return nil
}

func (r *ProvisioningRequestReconciler) pauseIBIPreparation(ctx context.Context, request *provisioningv1alpha1.ProvisioningRequest, name string, status *provisioningv1alpha1.IBIPreProvisioningStatus) (bool, error) {
	ci := &siteconfig.ClusterInstance{}
	if err := r.Client.Get(ctx, client.ObjectKey{Name: name, Namespace: name}, ci); err != nil {
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		return false, fmt.Errorf("read preparation target for cleanup: %w", err)
	}
	if status.ClusterInstanceUID != "" && ci.UID != status.ClusterInstanceUID {
		return false, fmt.Errorf("refusing cleanup of a replacement ClusterInstance")
	}
	if ci.Spec.ExtraAnnotations["ImageClusterInstall"][ibiPreparationRequestAnnotation] != string(request.UID) {
		return false, fmt.Errorf("preparation ClusterInstance ownership changed")
	}
	pausedByUs := ci.Annotations[siteconfig.PausedAnnotation] == ibiPreparationPausePrefix+string(request.UID)
	if !ci.DeletionTimestamp.IsZero() {
		if pausedByUs {
			return true, nil
		}
		return false, r.preparationDeletionMessage(ctx, request, "Waiting for SiteConfig to finish deleting the ClusterInstance")
	}
	if ci.IsPaused() && !pausedByUs {
		return false, fmt.Errorf("preparation cleanup will not replace another actor's ClusterInstance pause")
	}
	// SiteConfig rejects spec updates during provisioning. Instead, pause only
	// after it has acknowledged the current render: an older in-flight render
	// has then finished, and reconciling this unchanged generation skips render.
	// The optimistic metadata patch fences a concurrent spec/generation change.
	if ci.Status.ObservedGeneration != ci.Generation {
		return false, r.preparationDeletionMessage(ctx, request, "Waiting for SiteConfig to finish rendering before pausing IBI preparation")
	}
	if pausedByUs {
		return true, nil
	}
	patch := client.MergeFromWithOptions(ci.DeepCopy(), client.MergeFromWithOptimisticLock{})
	metav1.SetMetaDataAnnotation(&ci.ObjectMeta, siteconfig.PausedAnnotation, ibiPreparationPausePrefix+string(request.UID))
	if err := r.Client.Patch(ctx, ci, patch); err != nil {
		return false, fmt.Errorf("pause preparation dependencies during cleanup: %w", err)
	}
	return false, nil
}

// releaseIBIPreparationPause runs only after allocation cleanup, once deletion
// has started. SiteConfig may then finalize without rendering the host again.
func (r *ProvisioningRequestReconciler) releaseIBIPreparationPause(ctx context.Context, request *provisioningv1alpha1.ProvisioningRequest, ci *siteconfig.ClusterInstance) error {
	if ci.DeletionTimestamp.IsZero() || ci.Annotations[siteconfig.PausedAnnotation] != ibiPreparationPausePrefix+string(request.UID) {
		return nil
	}
	if status := ibiPreparationStatus(request); status != nil && status.ClusterInstanceUID != "" && ci.UID != status.ClusterInstanceUID {
		return fmt.Errorf("refusing to resume deletion of a replacement ClusterInstance")
	}
	if ci.Spec.ExtraAnnotations["ImageClusterInstall"][ibiPreparationRequestAnnotation] != string(request.UID) {
		return fmt.Errorf("preparation ClusterInstance ownership changed before resuming deletion")
	}
	patch := client.MergeFromWithOptions(ci.DeepCopy(), client.MergeFromWithOptimisticLock{})
	delete(ci.Annotations, siteconfig.PausedAnnotation)
	if err := r.Client.Patch(ctx, ci, patch); err != nil {
		return fmt.Errorf("resume preparation ClusterInstance deletion: %w", err)
	}
	return nil
}
