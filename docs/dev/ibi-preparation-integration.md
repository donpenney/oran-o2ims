<!--
SPDX-FileCopyrightText: Red Hat

SPDX-License-Identifier: Apache-2.0
-->

# ProvisioningRequest integration for automated IBI preparation

This development workflow prepares an allocated SNO from an IBI live ISO, then
continues through ordinary IBI configuration and O-Cloud Manager provisioning.
It requires the matching IBI-O, BMO, and Ironic development changes. It does not
change ordinary provisioning requests that omit `ibiPreProvisioning`.

## Compatibility with existing hubs

O-Cloud Manager must start and handle ordinary provisioning requests when
IBI-O, BMO, and Ironic have none of these preparation changes. Their independent
deployment must not force coordinated upgrades for unrelated provisioning.
The ICI event watch is optional when its CRD is absent and uses unstructured
objects when it is present, including older ICI schemas. Requests without
preparation input skip the new capability probes and preparation side effects.

Template validation currently checks the input schema and defaults. Opted-in
requests additionally probe running IBI-O admission before allocation,
including the case of a newer CRD with an older controller. This confirms
IBI-O's gate and allocated-host binding; it does not prove BMO or Ironic runtime
support. A complete preflight, potentially at template validation, needs a
reliable capability contract for those components. Image tags or versions
alone cannot establish that contract. Qualifying ordinary provisioning with
stock components remains part of the lab regression matrix.

## Deployment and artifact prerequisites

Install the updated O-Cloud Manager ClusterTemplate and ProvisioningRequest CRDs
and generated RBAC with the new manager. Install the updated IBI-O
ImageClusterInstall CRD **before** deploying its new controller. The ICI
`spec.preProvisioning.expectedHostUID` field binds preparation to the allocated
BMH object. BMO's preparation ownership uses annotations and requires no BMO CRD
extension.

From the IBI-O repository, apply the rendered CRD configuration when updating
an existing deployment:

```bash
bin/kustomize build config/crd | \
  oc --kubeconfig /path/to/hub-kubeconfig apply -f -
```

This includes `config/crd/patches/hive_contract_label.yaml`, which registers
`ImageClusterInstall` with Hive. Applying the generated file under
`config/crd/bases` directly can remove that label and cause Hive to reject the
rendered ClusterDeployment. Verify that the CRD has
`contracts.hive.openshift.io/clusterinstall: "true"` and that Hive's
`hive-supported-contracts` ConfigMap includes `ImageClusterInstall` before
starting a target request.

Configure IBI-O's opt-in preparation overlay, callback endpoint and TLS trust,
ISO origin allowlist, and network policies as described in its development
`docs/pre-provisioning.md`. The ISO must have been generated with the
seed template's `liveISO.preProvisioning: true`. Copy `isoURL`, `isoDigest`, and
`isoPreProvisioning` together from the producer ProvisioningRequest's
`status.extensions.clusterDetails.seedGenerationStatus` after it completes.
Regenerating the ISO requires updating this complete artifact reference for the
next target request.

The target BMH must already exist in the hardware inventory, be inspected and
available for allocation, and be offline without another installation's image,
management annotation, or preparation claim. A previously installed test server
must first be released through its existing workflow. Although BMO now permits
clearing `externallyProvisioned`, changing that field alone does not release an
existing installation or make a running server safe to overwrite.

Normal agent inspection can leave its ISO mounted for Ironic fast-track reuse.
The development Ironic build records its published agent media and retires
those exact media, after confirming power-off, before attaching the live ISO
and preparation configuration. Unrecorded or unrelated media are preserved.
For the inspection-to-preparation lab case, recreate and inspect the target
BMH after deploying the updated Ironic build so that this ownership record
exists. An inspection performed by an older build does not create that record.

## Preparation-specific templates

Use a separate ClusterTemplate and ClusterInstance defaults ConfigMap for this
workflow. Reference the
[preparation node-template example](../samples/git-setup/clustertemplates/version_4.Y.Z/sno-ran-du/ibi-preparation-node-templates.yaml)
in each target node's `templateRefs`, while retaining the regular
`ibi-cluster-templates-v1` cluster templates:

```yaml
nodeGroups:
  - name: master
    role: master
    templateRefs:
      - name: ibi-preparation-node-templates-v1
        namespace: sno-ran-du-v4-Y-Z
```

This provisional template choice avoids a SiteConfig API change. Its BMH
manifest deliberately omits `online`, `externallyProvisioned`, and `image`:
O-Cloud Manager allocates an existing inventory host, and IBI-O controls those
fields during preparation and installation. SiteConfig continues to apply BMH
metadata, credentials references, and networking. Do not combine this ConfigMap
with the stock `ibi-node-templates-v1` node templates: those templates reassert
`online: false` and `externallyProvisioned: true`, which can interrupt a live
preparation deployment. Reassess this ownership contract before adopting a
different node template or reinstall workflow. The example is a snapshot of the
current IBI node templates and should be checked against future SiteConfig
updates.

Add defaults to the preparation ClusterTemplate:

```yaml
spec:
  templateDefaults:
    hwMgmtDefaults:
      ibiPreProvisioning:
        isoURL: https://iso.example.com/liveiso/seedgen/run-id/rhcos-ibi.iso
        isoDigest: sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
        isoPreProvisioning:
          protocolVersion: 1
          bootstrapDigest: sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
        isoServerCACertRef:
          name: ibi-iso-server-ca
        preProvisioningTimeout: 60m
        maxRetries: 0
        retryBackoff: 5m
```

The digests above are placeholders; use the producer's actual values. The
optional CA reference identifies a ConfigMap in the **ClusterTemplate
namespace**, with a PEM `ca-bundle.crt` entry. O-Cloud Manager copies the bundle
into an immutable ConfigMap in the target namespace and binds its digest to the
operation. Rotating the source bundle does not change an active attempt.

Overrides use `templateParameters.hwMgmtParameters.ibiPreProvisioning` and must
be explicitly allowed by the ClusterTemplate's parameter schema, with
`type: object`, `additionalProperties: false`, and only the supported fields.
If artifact fields are omitted from defaults, the schema must require them,
including their enclosing objects. The complete merged input is validated
before allocation. Preparation cannot be added to a provisioned cluster, and
its configuration becomes immutable once the target is created.

## Reconciliation and recovery

1. Validate merged configuration, artifact protocol metadata and CA trust.
   Probe the running IBI-O admission webhook using dry-run requests; an older
   controller or a CRD that would prune the allocated-host identity fails
   before hardware allocation.
2. Allocate the target and create the ClusterInstance with a creation-time
   preparation gate on its rendered ICI. IBI-O waits without touching the host
   until O-Cloud Manager delivers complete preparation configuration.
3. Pin the ClusterInstance, ICI, and allocated BMH UIDs. Deliver configuration
   using a patch guarded by ICI UID and resource version. A same-name
   replacement cannot take over the operation.
4. Follow IBI-O's durable preparation progress, retry attempts, and deadline.
   Start the normal cluster-installation clock only after
   `PreProvisioningCompleted=True`, which acknowledges host-claim release as
   well as media and power cleanup. A `Completed` phase alone is insufficient.
5. Continue ordinary IBI installation, cluster registration, policy application,
   and ProvisioningRequest fulfillment.

Inspect `status.extensions.clusterDetails.ibiPreProvisioningStatus`, the
`IBIPreProvisioningCompleted` condition, and `status.provisioningStatus` to
follow progress. Restarts reuse the recorded target identities, accepted
configuration, deadlines, and completion time.

On cancellation or PR deletion, wait for SiteConfig to acknowledge the current
ClusterInstance generation, then apply its pause annotation with the request
UID as ownership information. SiteConfig skips rendering an already observed
generation, and the optimistic metadata patch protects against a concurrent
spec change. This avoids changing `suppressedManifests`, which stock SiteConfig
admission rejects while provisioning is active. An existing pause owned by
another actor is preserved.

Delete the pinned ICI and wait for its finalizer to finish while SiteConfig
remains paused. Only afterwards may O-Cloud Manager release allocated hardware
and credentials. Start ClusterInstance deletion before removing our pause, so
SiteConfig resumes only its finalizer, after hardware deallocation has removed
its ownership of the inventory BMH. Timeout uses the same preparation cleanup
ordering; its pause remains until request deletion releases the allocation.
A cleanup failure retains the resources needed to finish safely.

An initial render that never reaches `observedGeneration` remains an open
recovery case: cleanup keeps allocation held rather than treating an
unacknowledged render as fenced. This case needs further qualification before
the preparation recovery work is complete.

The admission probe confirms the creation-gate and host-binding API contract;
it does not certify BMO/Ironic compatibility, callback reachability, or ISO
server connectivity. Qualify the matched development stack in the lab. Local
API-server tests cover guarded configuration delivery and template-style SSA
updates; they do not emulate a complete SiteConfig, BMO, or Ironic controller.
