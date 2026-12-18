/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package backuprestore

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	ibuv1 "github.com/openshift-kni/lifecycle-agent/api/imagebasedupgrade/v1"
	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

// applyLabelDiscovery advertises the kinds the apply-label validation tests reference,
// each with its correct namespaced scope: core v1 namespaces (cluster), configmaps,
// secrets and serviceaccounts (namespaced); apps/v1 deployments (namespaced); rbac
// clusterroles and clusterrolebindings (cluster); scheduling priorityclasses (cluster);
// apiextensions customresourcedefinitions (cluster); and the ACM operator klusterlets
// (cluster) used by the documented ACM example regression test.
func applyLabelDiscovery() *fakeDiscovery {
	return &fakeDiscovery{byGV: map[string]*metav1.APIResourceList{
		"v1": {GroupVersion: "v1", APIResources: []metav1.APIResource{
			{Name: "namespaces", SingularName: "namespace", Namespaced: false, Kind: "Namespace"},
			{Name: "configmaps", SingularName: "configmap", Namespaced: true, Kind: "ConfigMap"},
			{Name: "secrets", SingularName: "secret", Namespaced: true, Kind: "Secret"},
			{Name: "serviceaccounts", SingularName: "serviceaccount", Namespaced: true, Kind: "ServiceAccount", ShortNames: []string{"sa"}},
		}},
		"apps/v1": {GroupVersion: "apps/v1", APIResources: []metav1.APIResource{
			{Name: "deployments", SingularName: "deployment", Namespaced: true, Kind: "Deployment", ShortNames: []string{"deploy"}},
		}},
		"rbac.authorization.k8s.io/v1": {GroupVersion: "rbac.authorization.k8s.io/v1", APIResources: []metav1.APIResource{
			{Name: "clusterroles", SingularName: "clusterrole", Namespaced: false, Kind: "ClusterRole"},
			{Name: "clusterrolebindings", SingularName: "clusterrolebinding", Namespaced: false, Kind: "ClusterRoleBinding"},
		}},
		"scheduling.k8s.io/v1": {GroupVersion: "scheduling.k8s.io/v1", APIResources: []metav1.APIResource{
			{Name: "priorityclasses", SingularName: "priorityclass", Namespaced: false, Kind: "PriorityClass", ShortNames: []string{"pc"}},
		}},
		"apiextensions.k8s.io/v1": {GroupVersion: "apiextensions.k8s.io/v1", APIResources: []metav1.APIResource{
			{Name: "customresourcedefinitions", SingularName: "customresourcedefinition", Namespaced: false, Kind: "CustomResourceDefinition", ShortNames: []string{"crd", "crds"}},
		}},
		"operator.open-cluster-management.io/v1": {GroupVersion: "operator.open-cluster-management.io/v1", APIResources: []metav1.APIResource{
			{Name: "klusterlets", SingularName: "klusterlet", Namespaced: false, Kind: "Klusterlet"},
		}},
	}}
}

// applyLabelDynScheme registers the GVKs the apply-label live checks GET so the fake
// dynamic client can serve them.
func applyLabelDynScheme() *runtime.Scheme {
	s := runtime.NewScheme()
	reg := func(gvk schema.GroupVersionKind) {
		s.AddKnownTypeWithName(gvk, &unstructured.Unstructured{})
		s.AddKnownTypeWithName(schema.GroupVersionKind{Group: gvk.Group, Version: gvk.Version, Kind: gvk.Kind + "List"}, &unstructured.UnstructuredList{})
	}
	reg(schema.GroupVersionKind{Version: "v1", Kind: "Namespace"})
	reg(schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"})
	reg(schema.GroupVersionKind{Version: "v1", Kind: "Secret"})
	reg(schema.GroupVersionKind{Version: "v1", Kind: "ServiceAccount"})
	reg(schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"})
	reg(schema.GroupVersionKind{Group: "rbac.authorization.k8s.io", Version: "v1", Kind: "ClusterRole"})
	reg(schema.GroupVersionKind{Group: "rbac.authorization.k8s.io", Version: "v1", Kind: "ClusterRoleBinding"})
	reg(schema.GroupVersionKind{Group: "scheduling.k8s.io", Version: "v1", Kind: "PriorityClass"})
	reg(schema.GroupVersionKind{Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinition"})
	reg(schema.GroupVersionKind{Group: "operator.open-cluster-management.io", Version: "v1", Kind: "Klusterlet"})
	return s
}

// newApplyLabelHandler builds a BRHandler wired to a fake dynamic client holding the given
// live objects and the apply-label discovery.
func newApplyLabelHandler(liveObjs ...runtime.Object) *BRHandler {
	dc := dynamicfake.NewSimpleDynamicClient(applyLabelDynScheme(), liveObjs...)
	return &BRHandler{DynamicClient: dc, DiscoveryClient: applyLabelDiscovery(), Log: logr.Discard()}
}

// applyLabelObj builds an unstructured cluster/namespaced object for the dynamic fake.
func applyLabelObj(apiVersion, kind, namespace, name string) *unstructured.Unstructured {
	meta := map[string]interface{}{"name": name, "resourceVersion": "1"}
	if namespace != "" {
		meta["namespace"] = namespace
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": apiVersion, "kind": kind, "metadata": meta,
	}}
}

func applyLabelNamespace(name string) *unstructured.Unstructured {
	return applyLabelObj("v1", "Namespace", "", name)
}

// findingFields returns the Field of every finding, for assertions.
func findingFields(findings []Finding) []string {
	fields := make([]string, 0, len(findings))
	for _, f := range findings {
		fields = append(fields, f.Field)
	}
	return fields
}

// TestValidateApplyLabelBackupsValid verifies a fully valid apply-label backup (namespaced
// and cluster references properly included, all live objects present) produces no findings,
// no error, and — because every included kind is referenced — no warnings.
func TestValidateApplyLabelBackupsValid(t *testing.T) {
	h := newApplyLabelHandler(
		applyLabelNamespace("app-ns"),
		applyLabelObj("apps/v1", "Deployment", "app-ns", "dep1"),
		applyLabelObj("rbac.authorization.k8s.io/v1", "ClusterRole", "", "cr1"),
	)
	specs := []BackupSpec{{
		Name:                             "b1",
		ApplyLabel:                       "apps/v1/deployments/app-ns/dep1,rbac.authorization.k8s.io/v1/clusterroles/cr1",
		IncludedNamespaces:               []string{"app-ns"},
		IncludedNamespaceScopedResources: []string{"deployments"},
		IncludedClusterScopedResources:   []string{"clusterroles"},
	}}

	findings, warnings, err := h.validateApplyLabelBackups(context.Background(), specs)
	assert.NoError(t, err)
	assert.Empty(t, findings, "a fully valid apply-label backup must produce no findings")
	assert.Empty(t, warnings, "every included kind is referenced, so there must be no unused-kind warnings")
}

// TestValidateApplyLabelBackupsNoApplyLabelSpecs verifies that specs without the annotation
// are ignored (no discovery call, no findings), so purely type-based oadpContent is
// unaffected by the apply-label validator.
func TestValidateApplyLabelBackupsNoApplyLabelSpecs(t *testing.T) {
	// No DiscoveryClient is set: if the validator attempted discovery it would fail, so a
	// nil return proves it short-circuited for a non-apply-label spec.
	h := &BRHandler{Log: logr.Discard()}
	findings, warnings, err := h.validateApplyLabelBackups(context.Background(), []BackupSpec{{
		Name:                             "b1",
		IncludedNamespaces:               []string{"app-ns"},
		IncludedNamespaceScopedResources: []string{"configmaps"},
	}})
	assert.NoError(t, err)
	assert.Empty(t, findings)
	assert.Empty(t, warnings)
}

// TestValidateApplyLabelBackupsStructuralFindings covers the Part 1 structural checks:
// inclusion requirements, wrong-list placement, scope mismatch against discovery, unknown
// resources, and a malformed annotation. Each case is structural, so the live drill never
// runs; the validator uses a nil dynamic client to prove Part 2 is skipped.
func TestValidateApplyLabelBackupsStructuralFindings(t *testing.T) {
	testcases := []struct {
		name        string
		spec        BackupSpec
		wantField   string
		wantMessage string
	}{
		{
			name: "namespaced reference namespace not included",
			spec: BackupSpec{
				Name:                             "b1",
				ApplyLabel:                       "apps/v1/deployments/app-ns/dep1",
				IncludedNamespaces:               []string{"other-ns"},
				IncludedNamespaceScopedResources: []string{"deployments"},
			},
			wantField:   "includedNamespaces",
			wantMessage: "not listed in spec.includedNamespaces",
		},
		{
			name: "namespaced reference kind not included",
			spec: BackupSpec{
				Name:               "b1",
				ApplyLabel:         "apps/v1/deployments/app-ns/dep1",
				IncludedNamespaces: []string{"app-ns"},
			},
			wantField:   "includedNamespaceScopedResources",
			wantMessage: "not listed in spec.includedNamespaceScopedResources",
		},
		{
			name: "cluster reference kind not included",
			spec: BackupSpec{
				Name:       "b1",
				ApplyLabel: "rbac.authorization.k8s.io/v1/clusterroles/cr1",
			},
			wantField:   "includedClusterScopedResources",
			wantMessage: "not listed in spec.includedClusterScopedResources",
		},
		{
			name: "namespaced reference kind placed in cluster list (wrong scope placement)",
			spec: BackupSpec{
				Name:                           "b1",
				ApplyLabel:                     "apps/v1/deployments/app-ns/dep1",
				IncludedNamespaces:             []string{"app-ns"},
				IncludedClusterScopedResources: []string{"deployments"},
			},
			wantField:   "includedNamespaceScopedResources",
			wantMessage: "not listed in spec.includedNamespaceScopedResources",
		},
		{
			name: "cluster resource written as namespaced (scope mismatch)",
			spec: BackupSpec{
				Name:                             "b1",
				ApplyLabel:                       "rbac.authorization.k8s.io/v1/clusterroles/some-ns/cr1",
				IncludedNamespaces:               []string{"some-ns"},
				IncludedNamespaceScopedResources: []string{"clusterroles"},
			},
			wantField:   applyLabelAnn,
			wantMessage: "is cluster-scoped per discovery",
		},
		{
			name: "namespaced resource written as cluster-scoped (scope mismatch)",
			spec: BackupSpec{
				Name:                           "b1",
				ApplyLabel:                     "apps/v1/deployments/dep1",
				IncludedClusterScopedResources: []string{"deployments"},
			},
			wantField:   applyLabelAnn,
			wantMessage: "is namespace-scoped per discovery",
		},
		{
			name: "unknown resource not found in discovery",
			spec: BackupSpec{
				Name:                             "b1",
				ApplyLabel:                       "apps/v1/widgets/app-ns/w1",
				IncludedNamespaces:               []string{"app-ns"},
				IncludedNamespaceScopedResources: []string{"widgets"},
			},
			wantField:   applyLabelAnn,
			wantMessage: "is not served",
		},
		{
			name: "malformed annotation",
			spec: BackupSpec{
				Name:       "b1",
				ApplyLabel: "not-a-valid-reference",
			},
			wantField:   applyLabelAnn,
			wantMessage: "invalid apply-label value",
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			// Nil dynamic client: a structural finding must gate Part 2, so the live drill
			// (which would dereference the dynamic client) must never run.
			h := &BRHandler{DiscoveryClient: applyLabelDiscovery(), Log: logr.Discard()}
			findings, _, err := h.validateApplyLabelBackups(context.Background(), []BackupSpec{tc.spec})
			assert.NoError(t, err)
			assert.NotEmpty(t, findings, "a structural violation must produce a finding")
			assert.Contains(t, findingFields(findings), tc.wantField)
			assert.Contains(t, findingsMessage(findings), tc.wantMessage)
			assert.NotContains(t, findingsMessage(findings), "does not exist",
				"the live drill must not run while a structural finding is present")
		})
	}
}

// TestValidateApplyLabelBackupsEmptyNamespaceEntry verifies that an empty string entry in
// spec.includedNamespaces is rejected during structural validation (reusing the backupContent
// rule), before any live checks: it is a finding on the "namespaces" field with the shared
// message, and it gates the live drill (a nil dynamic client proves Part 2 never runs).
func TestValidateApplyLabelBackupsEmptyNamespaceEntry(t *testing.T) {
	h := &BRHandler{DiscoveryClient: applyLabelDiscovery(), Log: logr.Discard()}
	spec := BackupSpec{
		Name:                           "b1",
		ApplyLabel:                     "rbac.authorization.k8s.io/v1/clusterroles/cr1",
		IncludedClusterScopedResources: []string{"clusterroles"},
		IncludedNamespaces:             []string{""}, // empty entry is never valid
	}

	findings, _, err := h.validateApplyLabelBackups(context.Background(), []BackupSpec{spec})
	assert.NoError(t, err)
	assert.Len(t, findings, 1)
	assert.Equal(t, namespacesResource, findings[0].Field)
	assert.Contains(t, findings[0].Cause, "contains an empty namespace entry")
}

// TestValidateApplyLabelBackupsUnsupportedVersion verifies that a reference whose exact
// API group/version is not served by the cluster is reported as an invalid reference during
// structural validation (before the live object lookup), because capture uses the version
// verbatim. A nil dynamic client proves the structural finding gates Part 2.
func TestValidateApplyLabelBackupsUnsupportedVersion(t *testing.T) {
	h := &BRHandler{DiscoveryClient: applyLabelDiscovery(), Log: logr.Discard()}
	spec := BackupSpec{
		Name:                             "b1",
		ApplyLabel:                       "apps/v2/deployments/app-ns/dep1", // only apps/v1 is served
		IncludedNamespaces:               []string{"app-ns"},
		IncludedNamespaceScopedResources: []string{"deployments"},
	}

	findings, _, err := h.validateApplyLabelBackups(context.Background(), []BackupSpec{spec})
	assert.NoError(t, err)
	assert.NotEmpty(t, findings)
	assert.Contains(t, findingFields(findings), applyLabelAnn)
	assert.Contains(t, findingsMessage(findings), "is not served")
	assert.Contains(t, findingsMessage(findings), "apps/v2")
}

// TestValidateApplyLabelBackupsCaseSensitiveResource verifies that the reference resource
// name is matched case-sensitively against discovery (capture passes it verbatim to the
// dynamic client): a wrongly cased resource is an invalid reference, even though the Backup
// spec resource lists keep alias (case-insensitive) matching.
func TestValidateApplyLabelBackupsCaseSensitiveResource(t *testing.T) {
	h := &BRHandler{DiscoveryClient: applyLabelDiscovery(), Log: logr.Discard()}
	spec := BackupSpec{
		Name:                             "b1",
		ApplyLabel:                       "apps/v1/Deployments/app-ns/dep1", // served name is "deployments"
		IncludedNamespaces:               []string{"app-ns"},
		IncludedNamespaceScopedResources: []string{"Deployments"}, // alias match still accepts this in the spec list
	}

	findings, _, err := h.validateApplyLabelBackups(context.Background(), []BackupSpec{spec})
	assert.NoError(t, err)
	assert.NotEmpty(t, findings)
	assert.Contains(t, findingFields(findings), applyLabelAnn)
	assert.Contains(t, findingsMessage(findings), "is not served")
}

// TestValidateApplyLabelBackupsUnusedKindWarning verifies that an included resource kind not
// referenced by the annotation yields an informational warning (never a finding or error)
// and does not prevent the backup from validating cleanly.
func TestValidateApplyLabelBackupsUnusedKindWarning(t *testing.T) {
	h := newApplyLabelHandler(
		applyLabelNamespace("app-ns"),
		applyLabelObj("apps/v1", "Deployment", "app-ns", "dep1"),
	)
	specs := []BackupSpec{{
		Name:                             "b1",
		ApplyLabel:                       "apps/v1/deployments/app-ns/dep1",
		IncludedNamespaces:               []string{"app-ns"},
		IncludedNamespaceScopedResources: []string{"deployments", "configmaps"}, // configmaps unused
	}}

	findings, warnings, err := h.validateApplyLabelBackups(context.Background(), specs)
	assert.NoError(t, err)
	assert.Empty(t, findings, "an unused included kind must not be a finding")
	assert.Len(t, warnings, 1)
	assert.Contains(t, warnings[0], "configmaps")
	assert.Contains(t, warnings[0], "unused under apply-label")
}

// TestValidateApplyLabelBackupsLiveNamespaceMissing verifies the live drill reports a
// finding when a declared namespace does not exist (the capture path backs up the Namespace
// object). The referenced object itself exists, isolating the missing-namespace finding.
func TestValidateApplyLabelBackupsLiveNamespaceMissing(t *testing.T) {
	h := newApplyLabelHandler(
		applyLabelObj("apps/v1", "Deployment", "app-ns", "dep1"), // object exists, namespace object does not
	)
	specs := []BackupSpec{{
		Name:                             "b1",
		ApplyLabel:                       "apps/v1/deployments/app-ns/dep1",
		IncludedNamespaces:               []string{"app-ns"},
		IncludedNamespaceScopedResources: []string{"deployments"},
	}}

	findings, _, err := h.validateApplyLabelBackups(context.Background(), specs)
	assert.NoError(t, err)
	assert.Len(t, findings, 1)
	assert.Equal(t, "includedNamespaces", findings[0].Field)
	assert.Contains(t, findings[0].Cause, "app-ns")
	assert.Contains(t, findings[0].Cause, "does not exist")
}

// TestValidateApplyLabelBackupsLiveObjectMissing verifies the live drill reports a finding
// when an exact apply-label object does not exist, even though its namespace does.
func TestValidateApplyLabelBackupsLiveObjectMissing(t *testing.T) {
	h := newApplyLabelHandler(
		applyLabelNamespace("app-ns"), // namespace exists, deployment does not
	)
	specs := []BackupSpec{{
		Name:                             "b1",
		ApplyLabel:                       "apps/v1/deployments/app-ns/dep1",
		IncludedNamespaces:               []string{"app-ns"},
		IncludedNamespaceScopedResources: []string{"deployments"},
	}}

	findings, _, err := h.validateApplyLabelBackups(context.Background(), specs)
	assert.NoError(t, err)
	assert.Len(t, findings, 1)
	assert.Equal(t, applyLabelAnn, findings[0].Field)
	assert.Contains(t, findings[0].Cause, "dep1")
	assert.Contains(t, findings[0].Cause, "does not exist")
}

// TestValidateApplyLabelBackupsPrepRequeue verifies an apply-label validation finding at Prep
// (via ValidateBackupConfigmaps) is returned as a plain, requeueable error — not a terminal
// BRStatusError — matching the type-based oadpContent path.
func TestValidateApplyLabelBackupsPrepRequeue(t *testing.T) {
	backupYAML := `apiVersion: velero.io/v1
kind: Backup
metadata:
  name: b1
  annotations:
    lca.openshift.io/apply-label: rbac.authorization.k8s.io/v1/clusterroles/cr1
spec: {}
`
	cm := oadpBackupConfigMap("backup-cm", "openshift-adp", backupYAML, oadpRestoreYAML)
	c, err := getFakeClientFromObjects(cm)
	assert.NoError(t, err)
	dc := dynamicfake.NewSimpleDynamicClient(applyLabelDynScheme())
	h := &BRHandler{Client: c, DynamicClient: dc, DiscoveryClient: applyLabelDiscovery(), Log: logr.Discard()}

	err = h.ValidateBackupConfigmaps(context.Background(), []ibuv1.ConfigMapRef{
		{Name: "backup-cm", Namespace: "openshift-adp"},
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "includedClusterScopedResources")
	assert.False(t, IsBRFailedValidationError(err), "a Prep apply-label finding must be a plain, requeueable error")
	assert.False(t, IsBRFailedError(err), "a Prep apply-label finding must be a plain, requeueable error")
}

// TestValidateApplyLabelBackupsUpgradeTerminal verifies the same invalid apply-label backup
// re-validated at Upgrade pre-pivot (via StartBackup) is terminal: a BRFailedValidationError,
// so the upgrade aborts without requeuing.
func TestValidateApplyLabelBackupsUpgradeTerminal(t *testing.T) {
	backupYAML := `apiVersion: velero.io/v1
kind: Backup
metadata:
  name: b1
  annotations:
    lca.openshift.io/apply-label: rbac.authorization.k8s.io/v1/clusterroles/cr1
spec: {}
`
	cm := oadpBackupConfigMap("backup-cm", "openshift-adp", backupYAML, oadpRestoreYAML)
	c, err := getFakeClientFromObjects(cm)
	assert.NoError(t, err)
	dc := dynamicfake.NewSimpleDynamicClient(applyLabelDynScheme())
	h := &BRHandler{Client: c, DynamicClient: dc, DiscoveryClient: applyLabelDiscovery(), Log: logr.Discard()}

	_, err = h.StartBackup(context.Background(), []ibuv1.ConfigMapRef{
		{Name: "backup-cm", Namespace: "openshift-adp"},
	}, nil)
	assert.Error(t, err)
	assert.True(t, IsBRFailedValidationError(err),
		"an apply-label finding at Upgrade pre-pivot must be terminal, got: %v", err)
	assert.Contains(t, err.Error(), "includedClusterScopedResources")
}

// acmKlusterletApplyLabel is the apply-label annotation from the documented ACM
// acm-klusterlet example (docs/backuprestore-with-oadp.md, "Platform backup and restore
// CRs"). It references a CustomResourceDefinition
// (apiextensions.k8s.io/v1/customresourcedefinitions/klusterlets.operator.open-cluster-management.io)
// even though the spec below does not list customresourcedefinitions in
// includedClusterScopedResources.
const acmKlusterletApplyLabel = "apps/v1/deployments/open-cluster-management-agent/klusterlet," +
	"v1/secrets/open-cluster-management-agent/bootstrap-hub-kubeconfig," +
	"rbac.authorization.k8s.io/v1/clusterroles/klusterlet," +
	"v1/serviceaccounts/open-cluster-management-agent/klusterlet," +
	"scheduling.k8s.io/v1/priorityclasses/klusterlet-critical," +
	"rbac.authorization.k8s.io/v1/clusterroles/open-cluster-management:klusterlet-admin-aggregate-clusterrole," +
	"rbac.authorization.k8s.io/v1/clusterrolebindings/klusterlet," +
	"operator.open-cluster-management.io/v1/klusterlets/klusterlet," +
	"apiextensions.k8s.io/v1/customresourcedefinitions/klusterlets.operator.open-cluster-management.io," +
	"v1/secrets/open-cluster-management-agent/open-cluster-management-image-pull-credentials"

// acmKlusterletSpec builds the BackupSpec from the documented ACM acm-klusterlet example:
// it references a CRD via apply-label but intentionally omits customresourcedefinitions
// from includedClusterScopedResources.
func acmKlusterletSpec() BackupSpec {
	return BackupSpec{
		Name:               "acm-klusterlet",
		ApplyLabel:         acmKlusterletApplyLabel,
		IncludedNamespaces: []string{"open-cluster-management-agent"},
		IncludedClusterScopedResources: []string{
			"klusterlets.operator.open-cluster-management.io",
			"clusterroles.rbac.authorization.k8s.io",
			"clusterrolebindings.rbac.authorization.k8s.io",
			"priorityclasses.scheduling.k8s.io",
			// Note: customresourcedefinitions is intentionally NOT listed here.
		},
		IncludedNamespaceScopedResources: []string{"deployments", "serviceaccounts", "secrets"},
	}
}

// acmKlusterletLiveObjects returns every object the ACM acm-klusterlet example references,
// so the Part 2 live drill finds them all present.
func acmKlusterletLiveObjects() []runtime.Object {
	return []runtime.Object{
		applyLabelNamespace("open-cluster-management-agent"),
		applyLabelObj("apps/v1", "Deployment", "open-cluster-management-agent", "klusterlet"),
		applyLabelObj("v1", "Secret", "open-cluster-management-agent", "bootstrap-hub-kubeconfig"),
		applyLabelObj("v1", "Secret", "open-cluster-management-agent", "open-cluster-management-image-pull-credentials"),
		applyLabelObj("v1", "ServiceAccount", "open-cluster-management-agent", "klusterlet"),
		applyLabelObj("rbac.authorization.k8s.io/v1", "ClusterRole", "", "klusterlet"),
		applyLabelObj("rbac.authorization.k8s.io/v1", "ClusterRole", "", "open-cluster-management:klusterlet-admin-aggregate-clusterrole"),
		applyLabelObj("rbac.authorization.k8s.io/v1", "ClusterRoleBinding", "", "klusterlet"),
		applyLabelObj("scheduling.k8s.io/v1", "PriorityClass", "", "klusterlet-critical"),
		applyLabelObj("operator.open-cluster-management.io/v1", "Klusterlet", "", "klusterlet"),
		applyLabelObj("apiextensions.k8s.io/v1", "CustomResourceDefinition", "", "klusterlets.operator.open-cluster-management.io"),
	}
}

// TestValidateApplyLabelBackupsACMExampleCRDNotIncluded is the regression test for the
// documented ACM acm-klusterlet example: an apply-label reference to a CRD must validate
// cleanly even though customresourcedefinitions is not listed in
// includedClusterScopedResources. All other references remain subject to the normal
// inclusion checks, and the CRD still goes through discovery (group/version), scope, and
// live object-existence checks.
func TestValidateApplyLabelBackupsACMExampleCRDNotIncluded(t *testing.T) {
	h := newApplyLabelHandler(acmKlusterletLiveObjects()...)

	findings, warnings, err := h.validateApplyLabelBackups(context.Background(), []BackupSpec{acmKlusterletSpec()})
	assert.NoError(t, err)
	assert.Empty(t, findings,
		"the ACM example references a CRD without listing customresourcedefinitions; that must not be a finding")
	assert.Empty(t, warnings,
		"every included kind in the ACM example is referenced by the annotation, so there must be no unused-kind warnings")
}

// TestValidateApplyLabelBackupsCRDChecksPreserved verifies that exempting a CRD reference
// from the includedClusterScopedResources requirement does not weaken the other checks:
// a missing CRD object is still a live finding, and a CRD written with the wrong scope is
// still a scope-mismatch finding.
func TestValidateApplyLabelBackupsCRDChecksPreserved(t *testing.T) {
	t.Run("missing CRD object is a live finding", func(t *testing.T) {
		// Every ACM object except the CRD exists, isolating the missing-CRD finding.
		objs := acmKlusterletLiveObjects()[:len(acmKlusterletLiveObjects())-1]
		h := newApplyLabelHandler(objs...)

		findings, _, err := h.validateApplyLabelBackups(context.Background(), []BackupSpec{acmKlusterletSpec()})
		assert.NoError(t, err)
		assert.Len(t, findings, 1)
		assert.Equal(t, applyLabelAnn, findings[0].Field)
		assert.Contains(t, findings[0].Cause, "klusterlets.operator.open-cluster-management.io")
		assert.Contains(t, findings[0].Cause, "does not exist")
	})

	t.Run("CRD written as namespace-scoped is a scope-mismatch finding", func(t *testing.T) {
		// A nil dynamic client proves the structural scope check gates Part 2.
		h := &BRHandler{DiscoveryClient: applyLabelDiscovery(), Log: logr.Discard()}
		spec := BackupSpec{
			Name:                             "b1",
			ApplyLabel:                       "apiextensions.k8s.io/v1/customresourcedefinitions/some-ns/klusterlets.operator.open-cluster-management.io",
			IncludedNamespaces:               []string{"some-ns"},
			IncludedNamespaceScopedResources: []string{"customresourcedefinitions"},
		}

		findings, _, err := h.validateApplyLabelBackups(context.Background(), []BackupSpec{spec})
		assert.NoError(t, err)
		assert.NotEmpty(t, findings)
		assert.Contains(t, findingFields(findings), applyLabelAnn)
		assert.Contains(t, findingsMessage(findings), "is cluster-scoped per discovery")
	})
}
