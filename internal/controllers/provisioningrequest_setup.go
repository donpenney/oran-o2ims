/*
SPDX-FileCopyrightText: Red Hat

SPDX-License-Identifier: Apache-2.0
*/

package controllers

import (
	"context"
	"fmt"
	"log/slog"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	ibgu "github.com/openshift-kni/cluster-group-upgrades-operator/pkg/api/imagebasedgroupupgrades/v1alpha1"
	hwmgmtv1alpha1 "github.com/openshift-kni/oran-o2ims/api/hardwaremanagement/v1alpha1"
	provisioningv1alpha1 "github.com/openshift-kni/oran-o2ims/api/provisioning/v1alpha1"
	ctlrutils "github.com/openshift-kni/oran-o2ims/internal/controllers/utils"
	hwmgrutils "github.com/openshift-kni/oran-o2ims/internal/hardwaremanager/utils"
	siteconfig "github.com/stolostron/siteconfig/api/v1alpha1"
	clusterv1 "open-cluster-management.io/api/cluster/v1"
	policiesv1 "open-cluster-management.io/governance-policy-propagator/api/v1"
)

// SetupWithManager sets up the controller with the Manager.
func (r *ProvisioningRequestReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if err := hwmgrutils.RegisterAllocatedNodeFieldIndexer(context.Background(), mgr.GetFieldIndexer()); err != nil {
		return fmt.Errorf("failed to register AllocatedNode field indexer: %w", err)
	}

	controllerBuilder := ctrl.NewControllerManagedBy(mgr).
		Named("o2ims-cluster-request").
		For(
			&provisioningv1alpha1.ProvisioningRequest{},
			builder.WithPredicates(predicate.Funcs{
				UpdateFunc:  provisioningRequestUpdatePredicate,
				CreateFunc:  func(e event.CreateEvent) bool { return true },
				GenericFunc: func(e event.GenericEvent) bool { return false },
				DeleteFunc:  func(e event.DeleteEvent) bool { return true },
			})).
		Watches(
			&hwmgmtv1alpha1.NodeAllocationRequest{},
			handler.EnqueueRequestsFromMapFunc(r.enqueueProvisioningRequestForNAR),
			builder.WithPredicates(predicate.Funcs{
				UpdateFunc: func(e event.UpdateEvent) bool {
					// Trigger on status condition changes only
					narOld := e.ObjectOld.(*hwmgmtv1alpha1.NodeAllocationRequest)
					narNew := e.ObjectNew.(*hwmgmtv1alpha1.NodeAllocationRequest)
					return !equality.Semantic.DeepEqual(narOld.Status.Conditions, narNew.Status.Conditions)
				},
				CreateFunc:  func(ce event.CreateEvent) bool { return false },
				GenericFunc: func(ge event.GenericEvent) bool { return false },
				DeleteFunc:  func(de event.DeleteEvent) bool { return false },
			})).
		Owns(
			&corev1.Namespace{},
			builder.WithPredicates(predicate.Funcs{
				UpdateFunc:  func(e event.UpdateEvent) bool { return false },
				CreateFunc:  func(ce event.CreateEvent) bool { return false },
				GenericFunc: func(ge event.GenericEvent) bool { return false },
				DeleteFunc:  func(de event.DeleteEvent) bool { return true },
			})).
		Owns(
			&ibgu.ImageBasedGroupUpgrade{},
			builder.WithPredicates(predicate.Funcs{
				UpdateFunc: func(e event.UpdateEvent) bool {
					// Watch on status changes only.
					return e.ObjectOld.GetGeneration() == e.ObjectNew.GetGeneration()
				},
				CreateFunc:  func(ce event.CreateEvent) bool { return false },
				GenericFunc: func(ge event.GenericEvent) bool { return false },
				DeleteFunc:  func(de event.DeleteEvent) bool { return true },
			})).
		Owns(
			&siteconfig.ClusterInstance{},
			builder.WithPredicates(predicate.Funcs{
				UpdateFunc: func(e event.UpdateEvent) bool {
					// Watch on ClusterInstance status conditions changes
					ciOld := e.ObjectOld.(*siteconfig.ClusterInstance)
					ciNew := e.ObjectNew.(*siteconfig.ClusterInstance)

					// Trigger reconciliation if status conditions have changed
					return !equality.Semantic.DeepEqual(ciOld.Status.Conditions, ciNew.Status.Conditions)
				},
				CreateFunc:  func(ce event.CreateEvent) bool { return false },
				GenericFunc: func(ge event.GenericEvent) bool { return false },
				DeleteFunc:  func(de event.DeleteEvent) bool { return true },
			})).
		Watches(
			&provisioningv1alpha1.ClusterTemplate{},
			handler.EnqueueRequestsFromMapFunc(r.enqueueProvisioningRequestForClusterTemplate),
			builder.WithPredicates(predicate.Funcs{
				UpdateFunc: func(e event.UpdateEvent) bool {
					// Watch on status changes only.
					return e.ObjectOld.GetGeneration() == e.ObjectNew.GetGeneration()
				},
				CreateFunc: func(ce event.CreateEvent) bool {
					// Only process a CreateEvent if the ClusterTemplate already has a status.
					ct := ce.Object.(*provisioningv1alpha1.ClusterTemplate)
					return ct.Status.Conditions != nil
				},
				GenericFunc: func(ge event.GenericEvent) bool { return false },
				DeleteFunc:  func(de event.DeleteEvent) bool { return true },
			})).
		Watches(
			&policiesv1.Policy{},
			handler.EnqueueRequestsFromMapFunc(r.enqueueProvisioningRequestForPolicy),
			builder.WithPredicates(predicate.Funcs{
				UpdateFunc: func(e event.UpdateEvent) bool {
					// Filter out updates to parent policies.
					if _, ok := e.ObjectNew.GetLabels()[ctlrutils.ChildPolicyRootPolicyLabel]; !ok {
						return false
					}

					policyNew := e.ObjectNew.(*policiesv1.Policy)
					policyOld := e.ObjectOld.(*policiesv1.Policy)

					// Process status.status and remediation action changes.
					return policyOld.Status.ComplianceState != policyNew.Status.ComplianceState ||
						(policyOld.Spec.RemediationAction != policyNew.Spec.RemediationAction)
				},
				CreateFunc:  func(e event.CreateEvent) bool { return false },
				GenericFunc: func(ge event.GenericEvent) bool { return false },
				DeleteFunc: func(de event.DeleteEvent) bool {
					// Filter out updates to parent policies.
					if _, ok := de.Object.GetLabels()[ctlrutils.ChildPolicyRootPolicyLabel]; !ok {
						return false
					}
					return true
				},
			})).
		Watches(
			&clusterv1.ManagedCluster{},
			handler.EnqueueRequestsFromMapFunc(r.enqueueProvisioningRequestForManagedCluster),
			builder.WithPredicates(predicate.Funcs{
				UpdateFunc:  managedClusterUpdatePredicate,
				CreateFunc:  func(ce event.CreateEvent) bool { return false },
				GenericFunc: func(ge event.GenericEvent) bool { return false },
				DeleteFunc:  func(de event.DeleteEvent) bool { return false },
			}))
	// IBI-O is optional in ACM. An absent CRD must not prevent ordinary
	// provisioning or cache startup; preparation still has periodic polling.
	if _, err := mgr.GetRESTMapper().RESTMapping(ibiImageClusterInstallGVK.GroupKind(), ibiImageClusterInstallGVK.Version); err == nil {
		controllerBuilder = controllerBuilder.Watches(newIBIImageClusterInstall(),
			handler.EnqueueRequestsFromMapFunc(r.enqueueProvisioningRequestForICI),
			builder.WithPredicates(predicate.Funcs{
				CreateFunc:  func(event.CreateEvent) bool { return true },
				DeleteFunc:  func(event.DeleteEvent) bool { return true },
				GenericFunc: func(event.GenericEvent) bool { return false },
				UpdateFunc:  imageClusterInstallUpdatePredicate,
			}))
	} else if !meta.IsNoMatchError(err) {
		return fmt.Errorf("discover optional IBI preparation watch: %w", err)
	}
	if err := controllerBuilder.Complete(r); err != nil {
		return fmt.Errorf("set up ProvisioningRequest controller: %w", err)
	}
	return nil
}

// managedClusterUpdatePredicate triggers on ManagedCluster availability changes and on
// openshiftVersion label changes. The latter lets the controller observe when the hub
// has caught up with a completed upgrade, so it can drop the recorded upgrade version.
func managedClusterUpdatePredicate(e event.UpdateEvent) bool {
	oldCluster := e.ObjectOld.(*clusterv1.ManagedCluster)
	newCluster := e.ObjectNew.(*clusterv1.ManagedCluster)

	availableInOld := meta.IsStatusConditionTrue(oldCluster.Status.Conditions, clusterv1.ManagedClusterConditionAvailable)
	availableInNew := meta.IsStatusConditionTrue(newCluster.Status.Conditions, clusterv1.ManagedClusterConditionAvailable)

	return availableInOld != availableInNew ||
		oldCluster.Labels[ctlrutils.OpenshiftVersionLabelName] != newCluster.Labels[ctlrutils.OpenshiftVersionLabelName]
}

func provisioningRequestUpdatePredicate(e event.UpdateEvent) bool {
	if !e.ObjectOld.GetDeletionTimestamp().Equal(e.ObjectNew.GetDeletionTimestamp()) {
		return true
	}
	// Trigger on generation changes (spec updates).
	if e.ObjectOld.GetGeneration() != e.ObjectNew.GetGeneration() {
		return true
	}

	oldAnnotations := e.ObjectOld.GetAnnotations()
	newAnnotations := e.ObjectNew.GetAnnotations()
	// The skip-cleanup annotation is a presence flag with an empty value.
	_, oldHasSkipCleanup := oldAnnotations[ctlrutils.SkipCleanupAnnotation]
	_, newHasSkipCleanup := newAnnotations[ctlrutils.SkipCleanupAnnotation]
	if oldHasSkipCleanup != newHasSkipCleanup {
		return true
	}

	return false
}

// enqueueProvisioningRequestForNAR maps NodeAllocationRequest status changes to
// reconciliation requests for the corresponding ProvisioningRequest.
// Since NAR name = PR name (1:1 relationship), the mapping is direct.
func (r *ProvisioningRequestReconciler) enqueueProvisioningRequestForNAR(
	ctx context.Context, obj client.Object) []reconcile.Request {
	r.Logger.InfoContext(ctx,
		"[enqueueProvisioningRequestForNAR] NAR status changed, triggering PR reconciliation",
		slog.String("name", obj.GetName()))
	return []reconcile.Request{
		{NamespacedName: types.NamespacedName{Name: obj.GetName()}},
	}
}

// enqueueProvisioningRequestForClusterTemplate maps the ClusterTemplates used by ProvisioningRequests
// to reconciling requests for those ProvisioningRequests.
func (r *ProvisioningRequestReconciler) enqueueProvisioningRequestForClusterTemplate(
	ctx context.Context, obj client.Object) []reconcile.Request {
	var requests []reconcile.Request

	// Get all the ProvisioningRequests.
	provisioningRequests := &provisioningv1alpha1.ProvisioningRequestList{}
	err := r.Client.List(ctx, provisioningRequests)
	if err != nil {
		return nil
	}

	// Create reconciling requests only for the ProvisioningRequests that are using the
	// current ClusterTemplate.
	for _, provisioningRequest := range provisioningRequests.Items {
		clusterTemplateRefName := GetClusterTemplateRefName(
			provisioningRequest.Spec.TemplateName, provisioningRequest.Spec.TemplateVersion)
		if clusterTemplateRefName == obj.GetName() {
			r.Logger.InfoContext(ctx,
				"[enqueueProvisioningRequestForClusterTemplate] Add new reconcile request for ProvisioningRequest ",
				slog.String("name", provisioningRequest.Name))
			requests = append(requests, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name: provisioningRequest.Name,
				},
			})
		}
	}

	return requests
}

// enqueueProvisioningRequestForManagedCluster maps the ManagedClusters created
// by ClusterInstances through ProvisioningRequests.
func (r *ProvisioningRequestReconciler) enqueueProvisioningRequestForManagedCluster(
	ctx context.Context, obj client.Object) []reconcile.Request {
	var requests []reconcile.Request

	// Get the ClusterInstance.
	newManagedCluster := obj.(*clusterv1.ManagedCluster)
	clusterInstance := &siteconfig.ClusterInstance{}
	err := r.Client.Get(ctx, types.NamespacedName{
		Namespace: newManagedCluster.Name,
		Name:      newManagedCluster.Name,
	}, clusterInstance)
	if err != nil {
		if errors.IsNotFound(err) {
			// Return as this ManagedCluster is not deployed/managed by ClusterInstance.
			return nil
		}
		r.Logger.ErrorContext(ctx, "[enqueueProvisioningRequestForManagedCluster] Error getting ClusterInstance", slog.Any("error", err))
		return nil
	}

	// Get the ProvisioningRequest name.
	crName, nameExists := clusterInstance.GetLabels()[provisioningv1alpha1.ProvisioningRequestNameLabel]
	if nameExists {
		r.Logger.InfoContext(ctx,
			"[enqueueProvisioningRequestForManagedCluster] Add new reconcile request for ProvisioningRequest",
			slog.String("name", crName))
		requests = append(requests, reconcile.Request{
			NamespacedName: types.NamespacedName{
				Name: crName,
			},
		})
	}

	return requests
}

// enqueueProvisioningRequestForPolicy creates reconciliation requests for the ProvisioningRequests
// whose associated ManagedClusters have matched policies Updated or Deleted.
func (r *ProvisioningRequestReconciler) enqueueProvisioningRequestForPolicy(
	ctx context.Context, obj client.Object) []reconcile.Request {
	var requests []reconcile.Request
	// Get the ClusterInstance. The obj parameter is a child policy, so its namespace is the same
	// as the name of the ClusterInstance.
	clusterInstance := &siteconfig.ClusterInstance{}
	err := r.Client.Get(ctx, types.NamespacedName{
		Namespace: obj.GetNamespace(),
		Name:      obj.GetNamespace(),
	}, clusterInstance)
	if err != nil {
		if errors.IsNotFound(err) {
			// Return, as the ManagedCluster for this Namespace is not deployed/managed by ClusterInstance.
			return nil
		}
		return nil
	}

	// Requeue for the ProvisioningRequest which created the ClusterInstance and thus the
	// ManagedCluster to which the policy is matched.
	provisioningRequest, okCR := clusterInstance.GetLabels()[provisioningv1alpha1.ProvisioningRequestNameLabel]
	if okCR {
		provReq := &provisioningv1alpha1.ProvisioningRequest{}
		if err := r.Get(ctx, types.NamespacedName{Name: provisioningRequest}, provReq); err != nil {
			if errors.IsNotFound(err) {
				// The provisioning request could have been deleted
				return nil
			}
			r.Logger.ErrorContext(ctx, "[enqueueProvisioningRequestForPolicy] Error getting ProvisioningRequest", slog.Any("error", err))
			return nil
		}

		clusterTemplates := &provisioningv1alpha1.ClusterTemplateList{}
		if err := r.List(ctx, clusterTemplates); err != nil {
			r.Logger.ErrorContext(ctx, "[enqueueProvisioningRequestForPolicy] Error listing ClusterTemplates", slog.Any("error", err))
			return nil
		}

		ctRefName := GetClusterTemplateRefName(
			provReq.Spec.TemplateName, provReq.Spec.TemplateVersion)
		ctRefNamespace := ""
		for _, ct := range clusterTemplates.Items {
			if ctRefName == ct.Name {
				// Break if found, as the metadata name of ClusterTemplate is unique across all namespaces.
				ctRefNamespace = ct.Namespace
				break
			}
		}

		_, parentPolicyNs := ctlrutils.GetParentPolicyNameAndNamespace(obj.GetName())
		if ctlrutils.IsParentPolicyInZtpClusterTemplateNs(parentPolicyNs, ctRefNamespace) {
			r.Logger.InfoContext(ctx,
				"[enqueueProvisioningRequestForPolicy] Add new reconcile request for ProvisioningRequest ",
				slog.String("name", provisioningRequest), slog.String("policyName", obj.GetName()))
			requests = append(requests, reconcile.Request{
				NamespacedName: types.NamespacedName{Name: provisioningRequest},
			})
		}
	}

	return requests
}

// Callback results and cleanup acknowledgements change only ICI status, so
// generation-only filtering would lose the events needed to advance the PR.
func imageClusterInstallUpdatePredicate(e event.UpdateEvent) bool {
	old, oldOK := e.ObjectOld.(*unstructured.Unstructured)
	current, currentOK := e.ObjectNew.(*unstructured.Unstructured)
	return oldOK && currentOK && (!equality.Semantic.DeepEqual(old.Object["status"], current.Object["status"]) ||
		old.GetGeneration() != current.GetGeneration() || !old.GetDeletionTimestamp().Equal(current.GetDeletionTimestamp()) ||
		!equality.Semantic.DeepEqual(old.GetAnnotations(), current.GetAnnotations()) || !equality.Semantic.DeepEqual(old.GetLabels(), current.GetLabels()))
}

// The ICI is namespaced; its owning ProvisioningRequest is cluster-scoped.
func (r *ProvisioningRequestReconciler) enqueueProvisioningRequestForICI(ctx context.Context, object client.Object) []reconcile.Request {
	name := object.GetLabels()[provisioningv1alpha1.ProvisioningRequestNameLabel]
	uid := object.GetLabels()[provisioningv1alpha1.ProvisioningRequestUIDLabel]
	if name == "" || uid == "" {
		return nil
	}
	request := &provisioningv1alpha1.ProvisioningRequest{}
	if err := r.Client.Get(ctx, client.ObjectKey{Name: name}, request); err != nil {
		return nil
	}
	if string(request.UID) != uid || request.Status.Extensions.ClusterDetails == nil || request.Status.Extensions.ClusterDetails.Name != object.GetNamespace() {
		return nil
	}
	status := ibiPreparationStatus(request)
	if status != nil && status.ImageClusterInstallUID != "" && status.ImageClusterInstallUID != object.GetUID() {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: request.Name}}}
}
