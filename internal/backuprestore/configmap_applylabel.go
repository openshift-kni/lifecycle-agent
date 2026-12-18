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

// This file is the OADP-specific apply-label validator for the deprecated
// spec.oadpContent path. Apply-label Backup CRs are excluded from the shared
// SelectionModel validator (see configmap_source.go) because apply-label overrides
// normal type-based capture: the backup scope is limited exclusively to the exact
// objects named in the lca.openshift.io/apply-label annotation, regardless of the
// resource-type lists. The shared validator's type-based rules (pooled LIST,
// labelSelector, exclusions) therefore do not apply, so apply-label backups get their
// own validation that enforces the documented apply-label contract
// (docs/backuprestore-with-oadp.md, "LCA apply label annotation").
//
// The two-layer, Prep/Upgrade-shared contract mirrors ValidateBackupSelection:
//   - Part 1 (structural) resolves each reference's exact group/version/resource via
//     discovery (no object reads), confirms its discovered scope matches the annotation
//     syntax, and confirms the reference is properly included in the spec. A violation
//     is a finding.
//   - Part 2 (live checks) runs ONLY when Part 1 produced zero findings across every
//     apply-label spec. It confirms every declared namespace and every exact apply-label
//     object exists. A missing namespace/object is a finding; a non-NotFound GET error
//     (transient or not) is returned for the caller to classify.
//
// Terminality is the caller's decision (requeue at Prep, terminal at Upgrade pre-pivot),
// exactly like the shared validator. Warnings are informational only: they are never
// findings or errors and never gate anything.

import (
	"context"
	"fmt"
	"strings"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// crdGroupResource is the canonical GroupResource of a CustomResourceDefinition.
// Apply-label references to a CRD are exempt from the includedClusterScopedResources
// inclusion requirement (see validateApplyLabelStructure).
var crdGroupResource = schema.GroupResource{Group: "apiextensions.k8s.io", Resource: "customresourcedefinitions"}.String()

// validateApplyLabelBackups validates the apply-label Backup CRs among the given specs
// (those carrying the lca.openshift.io/apply-label annotation). Type-based specs are
// ignored here; they are validated by the shared SelectionModel validator.
//
// It returns the findings (definite misconfigurations), the warnings (informational,
// e.g. included kinds unused under apply-label), and an error (a discovery/API failure,
// transient or not). The caller classifies findings and the error per stage: both
// requeue at Prep and are terminal at Upgrade pre-pivot; warnings are only logged.
func (h *BRHandler) validateApplyLabelBackups(ctx context.Context, specs []BackupSpec) ([]Finding, []string, error) {
	applySpecs := make([]*BackupSpec, 0, len(specs))
	for i := range specs {
		if specs[i].ApplyLabel != "" {
			applySpecs = append(applySpecs, &specs[i])
		}
	}
	if len(applySpecs) == 0 {
		// No apply-label backups: no discovery call, preserving the behavior for
		// purely type-based oadpContent.
		return nil, nil, nil
	}

	// Discover the server's preferred API resources once for the whole validation, the
	// same way the shared validator does. These drive the semantic (alias) matching of the
	// Backup spec resource lists; each reference is instead confirmed against its exact
	// group/version via targeted discovery (resolveApplyLabelRef). A full discovery failure
	// (transient or not) is returned as an error; a partial failure is tolerated per entry.
	apiResourceLists, _, err := h.getServerPreferredResources(ctx)
	if err != nil {
		return nil, nil, err
	}

	// Part 1: structural validation (discovery only, no object reads). Any finding from
	// any spec gates Part 2. Warnings are collected regardless. A discovery/API failure
	// while confirming a reference's exact group/version is returned as an error for
	// stage-specific classification.
	var structural []Finding
	var warnings []string
	refsPerSpec := make([][]ObjMetadata, len(applySpecs))
	for i, spec := range applySpecs {
		refs, findings, warns, err := h.validateApplyLabelStructure(ctx, spec, apiResourceLists)
		if err != nil {
			return nil, warnings, err
		}
		refsPerSpec[i] = refs
		structural = append(structural, findings...)
		warnings = append(warnings, warns...)
	}
	if len(structural) > 0 {
		return structural, warnings, nil
	}

	// Part 2: live checks, only after all structural checks passed.
	var live []Finding
	for i, spec := range applySpecs {
		findings, err := h.applyLabelDrill(ctx, spec, refsPerSpec[i])
		live = append(live, findings...)
		if err != nil {
			return live, warnings, err
		}
	}
	return live, warnings, nil
}

// validateApplyLabelStructure runs Part 1 for a single apply-label backup: it parses the
// annotation, rejects empty spec.includedNamespaces entries (reusing the backupContent
// rule), and for each reference confirms its exact group/version/resource is served by the
// cluster via discovery (exact group and version, case-sensitive resource name), confirms
// the discovered scope matches the annotation syntax, and confirms the reference is included
// in the spec (a namespaced reference needs its namespace in spec.includedNamespaces and its
// kind in spec.includedNamespaceScopedResources; a cluster-scoped reference needs its kind in
// spec.includedClusterScopedResources).
//
// It returns the parsed references (for the Part 2 live check, when Part 1 is clean), the
// findings, the warnings (included kinds declared but not referenced by the annotation, which
// are unused under apply-label), and an error when discovery itself failed and a reference
// could not be confirmed (requeue at Prep, terminal at Upgrade pre-pivot).
func (h *BRHandler) validateApplyLabelStructure(ctx context.Context, spec *BackupSpec, apiResourceLists []*metav1.APIResourceList) ([]ObjMetadata, []Finding, []string, error) {
	refs, err := getObjsFromApplyLabel(spec.ApplyLabel)
	if err != nil {
		// A malformed annotation is a definite misconfiguration (finding), not a
		// discovery/API error. No per-reference check is possible for this spec.
		return nil, []Finding{newFinding(spec.Name, applyLabelAnn, err.Error())}, nil, nil
	}

	var findings []Finding

	// Reject empty namespace entries before any live checks, reusing the backupContent
	// rule (validateNamespaceEntries) so both paths behave consistently: an empty entry is
	// never a valid namespace and the live drill would otherwise silently drop it.
	for _, ns := range spec.IncludedNamespaces {
		if ns == "" {
			findings = append(findings, newFinding(spec.Name, namespacesResource,
				"contains an empty namespace entry"))
		}
	}

	// referencedGRs collects the canonical GroupResource of every reference that resolved
	// and scope-matched, so included kinds that are not referenced can be warned as unused.
	referencedGRs := map[string]bool{}

	for _, obj := range refs {
		ref := applyLabelRefString(obj)
		refNamespaced := obj.Namespace != ""

		gr, discoveredNamespaced, found, err := h.resolveApplyLabelRef(ctx, obj)
		if err != nil {
			// The reference's exact group/version could not be confirmed via discovery
			// (a transient failure after retries, or another API error). Return it for
			// stage-specific classification: requeue at Prep, terminal at Upgrade.
			return refs, findings, nil, fmt.Errorf("cannot resolve apply-label reference %q for backup %q: %w", ref, spec.Name, err)
		}
		if !found {
			findings = append(findings, newFinding(spec.Name, applyLabelAnn,
				fmt.Sprintf("apply-label reference %q: resource %q is not served at %q per cluster API discovery "+
					"(the API group/version must be served and the resource name must match case-sensitively)",
					ref, obj.Resource, schema.GroupVersion{Group: obj.Group, Version: obj.Version}.String())))
			continue
		}

		// The discovered scope must match the annotation syntax: a namespaced reference
		// carries a namespace, a cluster-scoped reference does not.
		if refNamespaced != discoveredNamespaced {
			if refNamespaced {
				findings = append(findings, newFinding(spec.Name, applyLabelAnn,
					fmt.Sprintf("apply-label reference %q is written as namespace-scoped but resource %q is cluster-scoped per discovery",
						ref, obj.Resource)))
			} else {
				findings = append(findings, newFinding(spec.Name, applyLabelAnn,
					fmt.Sprintf("apply-label reference %q is written as cluster-scoped but resource %q is namespace-scoped per discovery",
						ref, obj.Resource)))
			}
			continue
		}

		referencedGRs[gr] = true

		if refNamespaced {
			if !containsString(spec.IncludedNamespaces, obj.Namespace) {
				findings = append(findings, newFinding(spec.Name, "includedNamespaces",
					fmt.Sprintf("apply-label reference %q namespace %q is not listed in spec.includedNamespaces", ref, obj.Namespace)))
			}
			if !specIncludesGR(spec.IncludedNamespaceScopedResources, gr, apiResourceLists) {
				findings = append(findings, newFinding(spec.Name, "includedNamespaceScopedResources",
					fmt.Sprintf("apply-label reference %q resource %q is not listed in spec.includedNamespaceScopedResources", ref, obj.Resource)))
			}
		} else if gr != crdGroupResource && !specIncludesGR(spec.IncludedClusterScopedResources, gr, apiResourceLists) {
			// CustomResourceDefinitions are exempt from the includedClusterScopedResources
			// requirement. The documented ACM example references a CRD via apply-label
			// (apiextensions.k8s.io/v1/customresourcedefinitions/klusterlets...) without
			// listing customresourcedefinitions in the spec: Velero may include the CRD
			// automatically after backing up a CR instance, and the local backup path
			// fetches the CRD directly from the annotation. The discovery (API version),
			// scope-match, and live object-existence checks still apply to CRD references.
			findings = append(findings, newFinding(spec.Name, "includedClusterScopedResources",
				fmt.Sprintf("apply-label reference %q resource %q is not listed in spec.includedClusterScopedResources", ref, obj.Resource)))
		}
	}

	return refs, findings, unusedKindWarnings(spec, referencedGRs, apiResourceLists), nil
}

// resolveApplyLabelRef confirms that an apply-label reference's exact group, version, and
// (plural) resource are served by the cluster, and returns its canonical GroupResource
// string and the discovered scope. Unlike the Backup spec resource lists — which are matched
// semantically (alias-aware) — a reference is matched against discovery for its exact group
// and version, with a case-sensitive resource-name match: the capture path passes the
// reference verbatim to the dynamic client (which requires the exact plural resource name at
// the requested group/version), so an unsupported version or a wrongly cased resource must
// be reported as an invalid reference before the live object lookup.
//
// found is false (with a nil error) when the group/version is not served or the resource is
// genuinely absent from it; err is non-nil when discovery itself failed (transient after
// retries, or another API error) and the reference could not be confirmed.
func (h *BRHandler) resolveApplyLabelRef(ctx context.Context, obj ObjMetadata) (string, bool, bool, error) {
	gv := schema.GroupVersion{Group: obj.Group, Version: obj.Version}.String()
	list, served, err := h.getServerResourcesForGroupVersion(ctx, gv)
	if err != nil {
		return "", false, false, err
	}
	if !served || list == nil {
		// The exact group/version is not served by the cluster: capture would fail, so the
		// reference is invalid (e.g. an unsupported or misspelled API version).
		return "", false, false, nil
	}
	for _, apiResource := range list.APIResources {
		if strings.Contains(apiResource.Name, "/") {
			continue // skip subresources such as "pods/status"
		}
		if apiResource.Name == obj.Resource { // exact, case-sensitive: capture uses it verbatim
			gr := schema.GroupResource{Group: obj.Group, Resource: apiResource.Name}.String()
			return gr, apiResource.Namespaced, true, nil
		}
	}
	return "", false, false, nil
}

// specIncludesGR reports whether any entry in a spec resource list refers, semantically
// (bare, singular, Kind-like, short-name, or group-qualified), to the canonical
// GroupResource gr. Entries that cannot be resolved are skipped (they cannot match).
func specIncludesGR(entries []string, gr string, apiResourceLists []*metav1.APIResourceList) bool {
	for _, entry := range entries {
		gvr, _, found, err := resolveResourceGVR(entry, apiResourceLists)
		if err != nil || !found {
			continue
		}
		if gvr.GroupResource().String() == gr {
			return true
		}
	}
	return false
}

// unusedKindWarnings returns a warning for each included resource-type entry that is not
// referenced by the apply-label annotation. Under apply-label the backup is limited to
// the annotated objects, so these entries have no effect at capture time. They are only
// warnings, never findings or errors, and are never live-checked. An entry that does not
// resolve is also reported as unused (it cannot match any reference).
func unusedKindWarnings(spec *BackupSpec, referencedGRs map[string]bool, apiResourceLists []*metav1.APIResourceList) []string {
	var warnings []string
	warnUnused := func(entries []string, field string) {
		for _, entry := range entries {
			gvr, _, found, err := resolveResourceGVR(entry, apiResourceLists)
			if err == nil && found && referencedGRs[gvr.GroupResource().String()] {
				continue
			}
			warnings = append(warnings, fmt.Sprintf(
				"backup %q: %s entry %q is not referenced by the %s annotation and is unused under apply-label "+
					"(apply-label limits the backup to the annotated objects)", spec.Name, field, entry, applyLabelAnn))
		}
	}
	warnUnused(spec.IncludedNamespaceScopedResources, "includedNamespaceScopedResources")
	warnUnused(spec.IncludedClusterScopedResources, "includedClusterScopedResources")
	return warnings
}

// applyLabelDrill runs Part 2 (live checks) for a single apply-label backup. Every
// declared namespace must exist (the capture path backs up their Namespace objects,
// regardless of the annotation), and every exact apply-label object must exist
// (apply-label captures exactly the annotated objects). A missing namespace or object is
// a finding; a non-NotFound GET error (transient or not) is returned to the caller for
// stage-specific classification. labelSelector and exclusion semantics are never applied
// to the exact references, and no type-based pooled LIST is performed.
func (h *BRHandler) applyLabelDrill(ctx context.Context, spec *BackupSpec, refs []ObjMetadata) ([]Finding, error) {
	var findings []Finding

	nsGVR := schema.GroupVersionResource{Version: "v1", Resource: namespacesResource}
	for _, ns := range nonEmptyNamespaces(spec.IncludedNamespaces) {
		if _, err := h.getResourceWithRetry(ctx, h.DynamicClient.Resource(nsGVR), ns); err != nil {
			if k8serrors.IsNotFound(err) {
				findings = append(findings, newFinding(spec.Name, "includedNamespaces",
					fmt.Sprintf("declared namespace %q does not exist", ns)))
				continue
			}
			return findings, fmt.Errorf("failed to check namespace %q for backup %q: %w", ns, spec.Name, err)
		}
	}

	for _, obj := range refs {
		ref := applyLabelRefString(obj)
		gvr := obj.GroupVersionResource()
		if _, err := h.getResourceWithRetry(ctx, h.resourceInterface(gvr, obj.Namespace), obj.Name); err != nil {
			if k8serrors.IsNotFound(err) {
				findings = append(findings, newFinding(spec.Name, applyLabelAnn,
					fmt.Sprintf("apply-label object %q does not exist", ref)))
				continue
			}
			return findings, fmt.Errorf("failed to check apply-label object %q for backup %q: %w", ref, spec.Name, err)
		}
	}

	return findings, nil
}

// applyLabelRefString renders an apply-label reference back to its canonical annotation
// form (group/version/resource[/namespace]/name) for finding and warning messages.
func applyLabelRefString(obj ObjMetadata) string {
	parts := make([]string, 0, 5)
	if obj.Group != "" {
		parts = append(parts, obj.Group)
	}
	parts = append(parts, obj.Version, obj.Resource)
	if obj.Namespace != "" {
		parts = append(parts, obj.Namespace)
	}
	parts = append(parts, obj.Name)
	return strings.Join(parts, "/")
}

// containsString reports whether s is present in list.
func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
