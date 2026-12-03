/*
SPDX-FileCopyrightText: Red Hat

SPDX-License-Identifier: Apache-2.0
*/

package controllers

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"text/template"

	metal3v1alpha1 "github.com/metal3-io/baremetal-operator/apis/metal3.io/v1alpha1"
	. "github.com/onsi/gomega"
	provisioningv1alpha1 "github.com/openshift-kni/oran-o2ims/api/provisioning/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8sptr "k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"
)

// This test uses the generated PR CRD to catch status pruning, and minimal
// external schemas to exercise API concurrency and field ownership. It does
// not replace IBI-O admission tests or the actual SiteConfig/Metal3 lab run.
func TestIBIPreparationAPIDeliveryAndTemplateOwnership(t *testing.T) {
	assets := os.Getenv("KUBEBUILDER_ASSETS")
	if assets == "" {
		t.Skip("requires envtest binaries, run make test-envtest")
	}
	g := NewWithT(t)
	environment := &envtest.Environment{
		BinaryAssetsDirectory: assets, UseExistingCluster: k8sptr.To(false),
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
		CRDs: []*apiextensionsv1.CustomResourceDefinition{
			ibiPreparationTestCRD(ibiImageClusterInstallGVK, "imageclusterinstalls"),
			ibiPreparationTestCRD(metal3v1alpha1.GroupVersion.WithKind("BareMetalHost"), "baremetalhosts"),
		},
	}
	config, err := environment.Start()
	g.Expect(err).ToNot(HaveOccurred())
	t.Cleanup(func() { g.Expect(environment.Stop()).To(Succeed()) })
	f := newIBIPreparationTestFixture(t)
	c, err := client.New(config, client.Options{Scheme: f.client.Scheme()})
	g.Expect(err).ToNot(HaveOccurred())
	ctx := t.Context()
	for _, name := range []string{"target", "inventory"} {
		g.Expect(c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}})).To(Succeed())
	}
	request := f.task.object.DeepCopy()
	request.UID = ""
	request.ResourceVersion = ""
	request.Spec = provisioningv1alpha1.ProvisioningRequestSpec{TemplateName: "preparation", TemplateVersion: "v1", TemplateParameters: runtime.RawExtension{Raw: []byte(`{}`)}}
	savedStatus := request.Status.DeepCopy()
	g.Expect(c.Create(ctx, request)).To(Succeed())
	request.Status = *savedStatus
	request.Status.Extensions.ClusterDetails.IBIPreProvisioningStatus.TargetHostUID = "allocated-host-uid"
	g.Expect(c.Status().Update(ctx, request)).To(Succeed())
	g.Expect(c.Get(ctx, client.ObjectKeyFromObject(request), request)).To(Succeed())
	g.Expect(string(ibiPreparationStatus(request).TargetHostUID)).To(Equal("allocated-host-uid"), "the generated PR CRD must retain the allocated identity")
	f.task.object, f.task.client, f.task.noncachedClient = request, c, c
	ici := f.ici.DeepCopy()
	ici.SetUID("")
	ici.SetResourceVersion("")
	g.Expect(c.Create(ctx, ici, client.FieldOwner("siteconfig-controller"))).To(Succeed())
	stale := ici.DeepCopy()
	annotations := ici.GetAnnotations()
	annotations["example.com/concurrent"] = "update"
	ici.SetAnnotations(annotations)
	g.Expect(c.Update(ctx, ici)).To(Succeed())
	g.Expect(f.task.deliverPreparationConfig(ctx, stale)).To(HaveOccurred(), "the real API must reject a stale configuration patch")
	g.Expect(c.Get(ctx, client.ObjectKeyFromObject(ici), ici)).To(Succeed())
	_, found, err := unstructured.NestedMap(ici.Object, "spec", "preProvisioning")
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(found).To(BeFalse())
	g.Expect(f.task.deliverPreparationConfig(ctx, ici)).To(Succeed())
	desired, found, err := unstructured.NestedMap(ici.Object, "spec", "preProvisioning")
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(found).To(BeTrue())
	for _, dryRun := range []bool{true, false} {
		rendered := f.ici.DeepCopy()
		rendered.SetUID("")
		rendered.SetResourceVersion("")
		rendered.SetLabels(map[string]string{"example.com/metadata-update": "retained"})
		options := []client.PatchOption{client.FieldOwner("siteconfig-controller"), client.ForceOwnership}
		if dryRun {
			options = append(options, client.DryRunAll)
		}
		g.Expect(c.Patch(ctx, rendered, client.Apply, options...)).To(Succeed())
		g.Expect(c.Get(ctx, client.ObjectKeyFromObject(ici), ici)).To(Succeed())
		actual, _, err := unstructured.NestedMap(ici.Object, "spec", "preProvisioning")
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(actual).To(Equal(desired), "SiteConfig-style SSA must retain separately managed preparation configuration")
	}
	verifyIBIPreparationTemplateOwnership(t, ctx, c, f)
}

func ibiPreparationTestCRD(gvk schema.GroupVersionKind, plural string) *apiextensionsv1.CustomResourceDefinition {
	return &apiextensionsv1.CustomResourceDefinition{ObjectMeta: metav1.ObjectMeta{Name: plural + "." + gvk.Group},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{Group: gvk.Group, Names: apiextensionsv1.CustomResourceDefinitionNames{Kind: gvk.Kind, ListKind: gvk.Kind + "List", Plural: plural},
			Scope: apiextensionsv1.NamespaceScoped, Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{Name: gvk.Version, Served: true, Storage: true,
				Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{Type: "object", Properties: map[string]apiextensionsv1.JSONSchemaProps{
					"spec":   {Type: "object", XPreserveUnknownFields: k8sptr.To(true)},
					"status": {Type: "object", XPreserveUnknownFields: k8sptr.To(true)},
				}}}, Subresources: &apiextensionsv1.CustomResourceSubresources{Status: &apiextensionsv1.CustomResourceSubresourceStatus{}},
			}},
		}}
}

func verifyIBIPreparationTemplateOwnership(t *testing.T, ctx context.Context, c client.Client, f *ibiPreparationTestFixture) {
	t.Helper()
	g := NewWithT(t)
	data, err := os.ReadFile(filepath.Join("..", "..", "docs", "samples", "git-setup", "clustertemplates", "version_4.Y.Z", "sno-ran-du", "ibi-preparation-node-templates.yaml"))
	g.Expect(err).ToNot(HaveOccurred())
	configMap := &corev1.ConfigMap{}
	g.Expect(yaml.Unmarshal(data, configMap)).To(Succeed())
	functions := template.FuncMap{
		"toYaml": func(value any) (string, error) {
			data, err := yaml.Marshal(value)
			return strings.TrimSuffix(string(data), "\n"), err
		},
		"indent": func(count int, value string) string {
			prefix := strings.Repeat(" ", count)
			return prefix + strings.ReplaceAll(value, "\n", "\n"+prefix)
		},
	}
	tmpl, err := template.New("BareMetalHost").Funcs(functions).Parse(configMap.Data["BareMetalHost"])
	g.Expect(err).ToNot(HaveOccurred())
	var output bytes.Buffer
	g.Expect(tmpl.Execute(&output, map[string]any{"Spec": f.ci.Spec, "SpecialVars": map[string]any{"CurrentNode": f.ci.Spec.Nodes[0]}})).To(Succeed())
	rendered := &unstructured.Unstructured{}
	g.Expect(yaml.Unmarshal(output.Bytes(), &rendered.Object)).To(Succeed())
	for _, field := range []string{"online", "externallyProvisioned", "image"} {
		_, found, err := unstructured.NestedFieldNoCopy(rendered.Object, "spec", field)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(found).To(BeFalse(), "the preparation template must leave %s to IBI-O", field)
	}
	inventory := f.host.DeepCopy()
	inventory.UID, inventory.ResourceVersion = "", ""
	g.Expect(c.Create(ctx, inventory, client.FieldOwner("inventory"))).To(Succeed())
	g.Expect(c.Patch(ctx, rendered.DeepCopy(), client.Apply, client.FieldOwner("siteconfig-controller"), client.ForceOwnership)).To(Succeed())
	for _, preparing := range []bool{true, false} {
		g.Expect(c.Get(ctx, client.ObjectKeyFromObject(inventory), inventory)).To(Succeed())
		patch := client.MergeFrom(inventory.DeepCopy())
		inventory.Spec.Online = preparing
		inventory.Spec.ExternallyProvisioned = !preparing
		inventory.Spec.Image = nil
		if preparing {
			inventory.Spec.Image = &metal3v1alpha1.Image{URL: "https://images.example.com/boot.iso", DiskFormat: k8sptr.To("live-iso")}
		}
		g.Expect(c.Patch(ctx, inventory, patch, client.FieldOwner("imageclusterinstall-controller"))).To(Succeed())
		for _, dryRun := range []bool{true, false} {
			update := rendered.DeepCopy()
			update.SetLabels(map[string]string{"example.com/metadata-update": "retained"})
			options := []client.PatchOption{client.FieldOwner("siteconfig-controller"), client.ForceOwnership}
			if dryRun {
				options = append(options, client.DryRunAll)
			}
			g.Expect(c.Patch(ctx, update, client.Apply, options...)).To(Succeed())
			actual := &metal3v1alpha1.BareMetalHost{}
			g.Expect(c.Get(ctx, client.ObjectKeyFromObject(inventory), actual)).To(Succeed())
			g.Expect(actual.Spec.Online).To(Equal(inventory.Spec.Online))
			g.Expect(actual.Spec.ExternallyProvisioned).To(Equal(inventory.Spec.ExternallyProvisioned))
			g.Expect(actual.Spec.Image).To(Equal(inventory.Spec.Image))
			if !dryRun {
				g.Expect(actual.Labels).To(HaveKeyWithValue("example.com/metadata-update", "retained"))
			}
		}
	}
}
