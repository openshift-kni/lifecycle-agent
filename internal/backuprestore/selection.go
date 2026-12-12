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
	"fmt"
	"strings"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// This file holds the source-independent backup-selection model and the two-layer
// validator shared, identically, by Prep and Upgrade pre-pivot.
//
// Validation is split into two gated layers so Prep and Upgrade share one
// implementation and cannot diverge:
//
//   - Part 1 (structural spec validation) is a pure structural check over the spec.
//     It uses API discovery to resolve and scope-check kinds but performs no object
//     GET/LIST. A structural violation is reported as a finding; a discovery failure
//     (transient or not) is returned as an error for the caller to classify.
//   - Part 2 (live backup drill) runs ONLY when Part 1 produced zero findings. It
//     performs the live cluster checks (namespace/object existence and the unnamed
//     pooled LIST). A live violation is reported as a finding; a non-NotFound GET/LIST
//     error (transient or not) is returned as an error for the caller to classify.
//
// The validator deliberately never references BackupContentSpec: it operates on
// SelectionModel so the deprecated spec.oadpContent path (and any future source) can
// reuse every rule by supplying its own adapter. The BackupContent adapter lives in
// backupcontent_source.go.
//
// The validator never decides terminality: it only distinguishes a finding (a definite
// misconfiguration) from a returned error (a discovery/API failure that may or may not
// be transient). How each is handled is stage-specific and lives in the callers: at
// Prep any finding or error requeues (the misconfiguration can still be corrected
// before the upgrade window); at Upgrade pre-pivot any finding or error is terminal (so
// a persistent failure does not requeue forever and strand the node in the pre-pivot
// window).

// ResourceScope classifies a resource entry's scope. Modelling scope explicitly
// collapses a source's namespaced/cluster-scoped (and excluded) lists into a
// single typed list each, and lets the included/excluded scope-match rules confirm
// the declared scope against discovery with one shared check.
type ResourceScope int

const (
	// ScopeNamespaced marks an entry declared as namespace-scoped.
	ScopeNamespaced ResourceScope = iota
	// ScopeClusterScoped marks an entry declared as cluster-scoped.
	ScopeClusterScoped
)

// namespacesResource is the core v1 resource name for Namespace objects, used for
// the declared-namespace existence check and when capturing namespaces.
const namespacesResource = "namespaces"

// ResourceEntry is one included or excluded resource selector in the
// source-independent model. Kind may be bare ("configmaps") or group-qualified
// ("deployments.apps"); Names optionally restricts the entry to specific objects.
type ResourceEntry struct {
	Kind  string
	Names []string
	Scope ResourceScope
}

// SelectionModel is the source-independent representation of a single backup
// source's selection. A source adapter (e.g. backupContentToSelectionModel)
// populates it; the validator consumes only this type.
type SelectionModel struct {
	// SourceName identifies the source for findings and logs (e.g. the
	// BackupContent CR name).
	SourceName string
	// Namespaces is the set of namespaces in scope for the namespaced entries.
	Namespaces []string
	// Included and Excluded carry the included and excluded resource entries,
	// each tagged with its declared scope.
	Included []ResourceEntry
	Excluded []ResourceEntry
	// LabelSelector applies only to unnamed included entries and never to the
	// excluded lists.
	LabelSelector *metav1.LabelSelector
}

// Finding is a single terminal validation result. Source/Field/Cause identify the
// source, the offending field or reference, and the cause (per the error-reporting
// requirement that every entry be self-describing). Every finding is terminal in
// both stages, so there is no severity field.
type Finding struct {
	Source string
	Field  string
	Cause  string
}

// String renders a finding for a condition message or log line.
func (f Finding) String() string {
	var b strings.Builder
	if f.Source != "" {
		fmt.Fprintf(&b, "source %q", f.Source)
	}
	if f.Field != "" {
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(f.Field)
	}
	if b.Len() > 0 {
		b.WriteString(": ")
	}
	b.WriteString(f.Cause)
	return b.String()
}

// newFinding builds a Finding. A finding is a definite misconfiguration; the caller
// decides how to handle it per stage (requeue at Prep, terminal at Upgrade pre-pivot).
func newFinding(source, field, cause string) Finding {
	return Finding{Source: source, Field: field, Cause: cause}
}

// includedField/excludedField name the source field a scoped entry came from, for
// finding messages.
func includedField(scope ResourceScope) string {
	if scope == ScopeNamespaced {
		return "namespacedResources"
	}
	return "clusterScopedResources"
}

func excludedField(scope ResourceScope) string {
	if scope == ScopeNamespaced {
		return "excludedNamespacedResources"
	}
	return "excludedClusterScopedResources"
}

// resolveEntryGVR is the single shared implementation of the kind-resolution and
// scope rules: every included or excluded kind must resolve to exactly one API
// resource (a missing, ambiguous, or unconfirmable kind is an error), and the
// resolved scope must match the list the kind was declared under (namespaced vs
// cluster-scoped). Both the Prep/Upgrade validator and the pre-pivot capture call
// it, so the rule is never duplicated. A resolution or scope mismatch is a terminal
// configuration error; a partial discovery failure in an unrelated group does not
// fail a kind that still resolves (the semantics of resolveRequiredGVR).
func resolveEntryGVR(kind string, scope ResourceScope, apiResourceLists []*metav1.APIResourceList, failedGroups map[string]bool) (schema.GroupVersionResource, error) {
	gvr, namespaced, err := resolveRequiredGVR(kind, apiResourceLists, failedGroups)
	if err != nil {
		return schema.GroupVersionResource{}, err
	}
	switch scope {
	case ScopeNamespaced:
		if !namespaced {
			return schema.GroupVersionResource{}, fmt.Errorf(
				"resource %q is declared as namespaced but is cluster-scoped per discovery", kind)
		}
	case ScopeClusterScoped:
		if namespaced {
			return schema.GroupVersionResource{}, fmt.Errorf(
				"resource %q is declared as cluster-scoped but is namespace-scoped per discovery", kind)
		}
	}
	return gvr, nil
}

// resolvedInclude is an included entry that resolved to a GVR during Part 1, carried
// to the Part 2 live drill (named-object existence and the unnamed pooled LIST) so
// resolution is never repeated.
type resolvedInclude struct {
	entry ResourceEntry
	gvr   schema.GroupVersionResource
	gr    string
}

// resolvedModel carries a model's Part 1 resolution results (per-scope resolved
// includes and exclusion sets) into the Part 2 live drill.
type resolvedModel struct {
	namespacedIncludes []resolvedInclude
	clusterIncludes    []resolvedInclude
	namespacedExcluded exclusionSet
	clusterExcluded    exclusionSet
}

// ValidateBackupSelection runs the two-layer validation shared by Prep and Upgrade
// over the given source-independent models. Part 1 (structural spec validation, no live
// object reads) gates Part 2 (live backup drill): Part 2 runs only when Part 1 produced
// zero findings across all models. The caller classifies
// the results by stage: a returned finding is a definite misconfiguration and a returned
// error is a discovery/API failure (transient or not). At Prep both requeue; at Upgrade
// pre-pivot both are terminal.
//
// Reference resolution (every name-only source reference must resolve to an existing
// CR) is source-specific and handled by the adapter before this runs.
func (h *BRHandler) ValidateBackupSelection(ctx context.Context, models []SelectionModel) ([]Finding, error) {
	// Discover the server's preferred API resources once for the whole validation. A
	// full discovery failure is retried in-process when transient and then returned as
	// an error (transient or not); a partial failure yields failedGroups and is handled
	// per-kind by resolveRequiredGVR. Part 1 returns an error only for this discovery
	// failure.
	apiResourceLists, failedGroups, err := h.getServerPreferredResources(ctx)
	if err != nil {
		return nil, err
	}

	// Part 1: structural spec validation. Any finding (from any model) gates Part 2.
	var structural []Finding
	resolved := make([]resolvedModel, len(models))
	for i := range models {
		rm, findings := validateSpecStructure(&models[i], apiResourceLists, failedGroups)
		resolved[i] = rm
		structural = append(structural, findings...)
	}
	if len(structural) > 0 {
		return structural, nil
	}

	// Part 2: live backup drill. Runs only when Part 1 produced zero findings.
	var live []Finding
	for i := range models {
		findings, err := h.backupDrill(ctx, &models[i], resolved[i])
		live = append(live, findings...)
		if err != nil {
			return live, err
		}
	}
	return live, nil
}

// validateSpecStructure runs Part 1 (structural spec validation) against a single
// model: label-selector validity, empty namespace/object-name entries, kind
// resolution and scope (via discovery, no object reads), the symmetric non-empty
// rules, the surviving-include rules, and the global "at least one scope configured"
// rule. It returns the model's resolution results (for Part 2) and its findings.
func validateSpecStructure(m *SelectionModel, apiResourceLists []*metav1.APIResourceList, failedGroups map[string]bool) (resolvedModel, []Finding) {
	var findings []Finding

	findings = append(findings, validateLabelSelector(m)...)    // label-selector validity
	findings = append(findings, validateNamespaceEntries(m)...) // no empty namespace entries
	findings = append(findings, validateIncludedNames(m)...)    // no empty object names

	// Resolve and scope-check every excluded and included kind, per scope.
	nsExcl, nsExclFindings := resolveScopedExclusions(m, ScopeNamespaced, apiResourceLists, failedGroups)
	csExcl, csExclFindings := resolveScopedExclusions(m, ScopeClusterScoped, apiResourceLists, failedGroups)
	nsInc, nsIncFindings := resolveScopedIncludes(m, ScopeNamespaced, apiResourceLists, failedGroups)
	csInc, csIncFindings := resolveScopedIncludes(m, ScopeClusterScoped, apiResourceLists, failedGroups)
	findings = append(findings, nsExclFindings...)
	findings = append(findings, csExclFindings...)
	findings = append(findings, nsIncFindings...)
	findings = append(findings, csIncFindings...)

	rm := resolvedModel{
		namespacedIncludes: nsInc,
		clusterIncludes:    csInc,
		namespacedExcluded: nsExcl,
		clusterExcluded:    csExcl,
	}

	// The surviving-include rule depends on resolved includes/exclusions, so run it
	// only when that scope's kinds all resolved cleanly: otherwise a resolution error
	// would also be reported as a spurious "no surviving include" finding.
	nsResolveClean := len(nsExclFindings) == 0 && len(nsIncFindings) == 0
	csResolveClean := len(csExclFindings) == 0 && len(csIncFindings) == 0
	findings = append(findings, validateStructuralScopeRules(m, rm, nsResolveClean, csResolveClean)...)

	return rm, findings
}

// validateLabelSelector enforces label-selector validity: the labelSelector must be
// syntactically valid. It applies only to unnamed includes.
func validateLabelSelector(m *SelectionModel) []Finding {
	if m.LabelSelector == nil {
		return nil
	}
	if _, err := metav1.LabelSelectorAsSelector(m.LabelSelector); err != nil {
		return []Finding{newFinding(m.SourceName, "labelSelector",
			fmt.Sprintf("invalid label selector: %s", err.Error()))}
	}
	return nil
}

// validateNamespaceEntries rejects an empty namespace entry, which is never valid.
func validateNamespaceEntries(m *SelectionModel) []Finding {
	var findings []Finding
	for _, ns := range m.Namespaces {
		if ns == "" {
			findings = append(findings, newFinding(m.SourceName, namespacesResource,
				"contains an empty namespace entry"))
		}
	}
	return findings
}

// validateIncludedNames rejects an empty object name in an included entry. An empty
// name is a configuration error: the dynamic client rejects it locally ("name is
// required") as a non-NotFound API error, so catching it structurally in Part 1 reports
// it as a clear finding instead of a generic API error.
func validateIncludedNames(m *SelectionModel) []Finding {
	var findings []Finding
	for _, e := range m.Included {
		for _, name := range e.Names {
			if name == "" {
				findings = append(findings, newFinding(m.SourceName, includedField(e.Scope),
					fmt.Sprintf("%s contains an empty object name", e.Kind)))
			}
		}
	}
	return findings
}

// resolveScopedIncludes resolves every included kind declared under the given scope
// and confirms its scope, returning the resolved entries (for Part 2) and the
// findings for the ones that fail to resolve.
func resolveScopedIncludes(m *SelectionModel, scope ResourceScope, apiResourceLists []*metav1.APIResourceList, failedGroups map[string]bool) ([]resolvedInclude, []Finding) {
	var resolved []resolvedInclude
	var findings []Finding
	for _, e := range m.Included {
		if e.Scope != scope {
			continue
		}
		gvr, err := resolveEntryGVR(e.Kind, e.Scope, apiResourceLists, failedGroups)
		if err != nil {
			findings = append(findings, newFinding(m.SourceName, includedField(e.Scope), err.Error()))
			continue
		}
		resolved = append(resolved, resolvedInclude{entry: e, gvr: gvr, gr: gvr.GroupResource().String()})
	}
	return resolved, findings
}

// resolveScopedExclusions resolves the excluded kinds declared under the given scope
// (and their scope) and builds the exclusion set from the ones that resolve. An
// unresolvable, ambiguous, or wrongly-scoped exclusion is terminal and must not be
// silently skipped (fail closed so an intended exclusion is never silently dropped).
func resolveScopedExclusions(m *SelectionModel, scope ResourceScope, apiResourceLists []*metav1.APIResourceList, failedGroups map[string]bool) (exclusionSet, []Finding) {
	var findings []Finding
	excluded := exclusionSet{kinds: map[string]bool{}, names: map[string]map[string]bool{}}
	for _, e := range m.Excluded {
		if e.Scope != scope {
			continue
		}
		gvr, err := resolveEntryGVR(e.Kind, e.Scope, apiResourceLists, failedGroups)
		if err != nil {
			findings = append(findings, newFinding(m.SourceName, excludedField(e.Scope),
				fmt.Sprintf("cannot apply exclusion for %q: %s", e.Kind, err.Error())))
			continue
		}
		gr := gvr.GroupResource().String()
		if len(e.Names) == 0 {
			excluded.kinds[gr] = true
			continue
		}
		if excluded.names[gr] == nil {
			excluded.names[gr] = map[string]bool{}
		}
		for _, name := range e.Names {
			excluded.names[gr][name] = true
		}
	}
	return excluded, findings
}

// scopeCounts returns the number of declared included and excluded entries for a
// scope, used by the structural non-empty rules (which depend only on what is
// declared, not on what resolves).
func scopeCounts(m *SelectionModel, scope ResourceScope) (includes, excludes int) {
	for _, e := range m.Included {
		if e.Scope == scope {
			includes++
		}
	}
	for _, e := range m.Excluded {
		if e.Scope == scope {
			excludes++
		}
	}
	return includes, excludes
}

// validateStructuralScopeRules enforces the Part 1 structural scope rules:
//
//	Namespaced scope:
//	  - namespacedResources non-empty          => namespaces non-empty
//	  - namespaces non-empty                    => namespacedResources non-empty
//	  - excludedNamespacedResources non-empty   => namespacedResources non-empty
//	  - a namespaced scope that declares >=1 include must keep >=1 surviving include
//	Cluster-scoped scope:
//	  - excludedClusterScopedResources non-empty => clusterScopedResources non-empty
//	  - a cluster scope that declares >=1 include must keep >=1 surviving include
//	Global:
//	  - at least one scope must be configured (>=1 declared include)
//
// A scope with zero declared includes is "unused" and is not an error on its own
// (namespaced-only and cluster-only selections are valid); the global rule only
// fails when BOTH scopes are unused.
func validateStructuralScopeRules(m *SelectionModel, rm resolvedModel, nsResolveClean, csResolveClean bool) []Finding {
	var findings []Finding
	nsInc, nsExcl := scopeCounts(m, ScopeNamespaced)
	csInc, csExcl := scopeCounts(m, ScopeClusterScoped)
	nsCount := len(m.Namespaces)

	// Namespaced scope symmetry.
	if nsInc > 0 && nsCount == 0 {
		findings = append(findings, newFinding(m.SourceName, "namespacedResources",
			"namespacedResources declares an include but namespaces is empty"))
	}
	if nsCount > 0 && nsInc == 0 {
		findings = append(findings, newFinding(m.SourceName, "namespaces",
			"namespaces is set but namespacedResources declares no include"))
	}
	if nsExcl > 0 && nsInc == 0 {
		findings = append(findings, newFinding(m.SourceName, "excludedNamespacedResources",
			"excludedNamespacedResources is set but namespacedResources declares no include"))
	}

	// Cluster-scoped scope symmetry.
	if csExcl > 0 && csInc == 0 {
		findings = append(findings, newFinding(m.SourceName, "excludedClusterScopedResources",
			"excludedClusterScopedResources is set but clusterScopedResources declares no include"))
	}

	// Global: at least one scope must be configured.
	if nsInc == 0 && csInc == 0 {
		findings = append(findings, newFinding(m.SourceName, "",
			"no resource selection configured: at least one of namespacedResources or clusterScopedResources must declare an include"))
	}

	// Surviving-include rule per scope (only when that scope resolved cleanly).
	if nsInc > 0 && nsResolveClean && !hasSurvivingInclude(rm.namespacedIncludes, rm.namespacedExcluded) {
		findings = append(findings, newFinding(m.SourceName, "namespacedResources",
			"every namespaced include is removed by exclusions: no surviving include remains"))
	}
	if csInc > 0 && csResolveClean && !hasSurvivingInclude(rm.clusterIncludes, rm.clusterExcluded) {
		findings = append(findings, newFinding(m.SourceName, "clusterScopedResources",
			"every cluster-scoped include is removed by exclusions: no surviving include remains"))
	}

	return findings
}

// hasSurvivingInclude reports whether at least one resolved include survives the
// exclusions.
func hasSurvivingInclude(includes []resolvedInclude, excluded exclusionSet) bool {
	for i := range includes {
		if includeSurvives(includes[i], excluded) {
			return true
		}
	}
	return false
}

// includeSurvives reports whether an include survives the exclusions: a kind-only
// exclusion removes the whole kind; a named include survives if at least one of its
// names is not excluded; an unnamed include survives unless its whole kind is
// excluded.
func includeSurvives(r resolvedInclude, excluded exclusionSet) bool {
	if excluded.excludesKind(r.gr) {
		return false
	}
	if len(r.entry.Names) == 0 {
		return true
	}
	for _, name := range r.entry.Names {
		if !excluded.excludesName(r.gr, name) {
			return true
		}
	}
	return false
}

// backupDrill runs Part 2 (live backup drill) against a single model, using the
// Part 1 resolution results. It returns the model's findings and an error (if a live
// GET/LIST failed for a reason other than NotFound; the error may be transient or not).
// Each scope is evaluated independently.
func (h *BRHandler) backupDrill(ctx context.Context, m *SelectionModel, rm resolvedModel) ([]Finding, error) {
	var findings []Finding

	// Namespaced scope: declared namespaces must exist; subsequent checks search only
	// the namespaces that do exist (a missing namespace is already a finding).
	nsFindings, existing, err := h.drillNamespacesExist(ctx, m)
	findings = append(findings, nsFindings...)
	if err != nil {
		return findings, err
	}
	scopeFindings, err := h.drillScope(ctx, m, ScopeNamespaced, rm.namespacedIncludes, rm.namespacedExcluded, existing)
	findings = append(findings, scopeFindings...)
	if err != nil {
		return findings, err
	}

	// Cluster scope: the single cluster scope (the empty namespace).
	scopeFindings, err = h.drillScope(ctx, m, ScopeClusterScoped, rm.clusterIncludes, rm.clusterExcluded, []string{""})
	findings = append(findings, scopeFindings...)
	if err != nil {
		return findings, err
	}

	return findings, nil
}

// drillNamespacesExist checks that every declared namespace exists (live GET),
// returning a finding per missing namespace and the subset that exists (to search in
// the named/pool checks). A non-NotFound error (transient or not) is returned to the
// caller for stage-specific classification.
func (h *BRHandler) drillNamespacesExist(ctx context.Context, m *SelectionModel) ([]Finding, []string, error) {
	var findings []Finding
	var existing []string
	nsGVR := schema.GroupVersionResource{Version: "v1", Resource: namespacesResource}
	for _, ns := range nonEmptyNamespaces(m.Namespaces) {
		if _, err := h.getResourceWithRetry(ctx, h.DynamicClient.Resource(nsGVR), ns); err != nil {
			if k8serrors.IsNotFound(err) {
				findings = append(findings, newFinding(m.SourceName, namespacesResource,
					fmt.Sprintf("declared namespace %q does not exist", ns)))
				continue
			}
			return findings, existing, fmt.Errorf("failed to check namespace %q for source %q: %w", ns, m.SourceName, err)
		}
		existing = append(existing, ns)
	}
	return findings, existing, nil
}

// drillScope runs the Part 2 live checks for one scope: every surviving named include
// must exist in at least one of the given scopes, and (if the scope has at least one
// surviving unnamed include) the pooled live LIST must match at least one object.
// scopes is the set of existing namespaces for the namespaced scope, or {""} for the
// cluster scope.
func (h *BRHandler) drillScope(ctx context.Context, m *SelectionModel, scope ResourceScope,
	includes []resolvedInclude, excluded exclusionSet, scopes []string) ([]Finding, error) {

	var findings []Finding

	namedFindings, err := h.drillNamedIncludes(ctx, m, includes, excluded, scopes)
	findings = append(findings, namedFindings...)
	if err != nil {
		return findings, err
	}

	poolFindings, err := h.drillUnnamedPool(ctx, m, scope, includes, excluded, scopes)
	findings = append(findings, poolFindings...)
	if err != nil {
		return findings, err
	}

	return findings, nil
}

// drillNamedIncludes checks that every surviving named include (kind+name) exists in
// at least one of the given scopes. Excluded names (and names whose whole kind is
// excluded) are skipped; named entries are checked independently of the unnamed pool.
// A non-NotFound error (transient or not) is returned to the caller.
func (h *BRHandler) drillNamedIncludes(ctx context.Context, m *SelectionModel,
	includes []resolvedInclude, excluded exclusionSet, scopes []string) ([]Finding, error) {

	var findings []Finding
	if len(scopes) == 0 {
		// No scope to search (every declared namespace is missing); the missing
		// namespaces are already reported.
		return nil, nil
	}
	for _, r := range includes {
		if len(r.entry.Names) == 0 || excluded.excludesKind(r.gr) {
			continue
		}
		for _, name := range r.entry.Names {
			if excluded.excludesName(r.gr, name) {
				continue
			}
			found, err := h.namedObjectExists(ctx, r.gvr, scopes, name)
			if err != nil {
				return findings, fmt.Errorf("failed to check %s %q for source %q: %w", r.entry.Kind, name, m.SourceName, err)
			}
			if !found {
				findings = append(findings, newFinding(m.SourceName, includedField(r.entry.Scope),
					fmt.Sprintf("named %s %q does not exist in any declared scope", r.entry.Kind, name)))
			}
		}
	}
	return findings, nil
}

// drillUnnamedPool enforces the unnamed-pool rule for one scope: if the scope has at
// least one surviving unnamed include, LIST every such kind across the scopes, apply
// the top-level labelSelector, drop name-based exclusions, deduplicate, and sum the
// live objects across all those kinds. The pool must contain at least one object;
// zero (including when the labelSelector matches nothing) is terminal. The count is an
// OR across kinds: any one unnamed kind with a matching object satisfies the pool. A
// scope with only named includes skips this rule. A non-NotFound error (transient or
// not) is returned to the caller.
func (h *BRHandler) drillUnnamedPool(ctx context.Context, m *SelectionModel, scope ResourceScope,
	includes []resolvedInclude, excluded exclusionSet, scopes []string) ([]Finding, error) {

	// Collect the surviving unnamed kinds, deduplicated by GroupResource.
	seen := map[string]bool{}
	var kinds []resolvedInclude
	for _, r := range includes {
		if len(r.entry.Names) != 0 || excluded.excludesKind(r.gr) {
			continue
		}
		if seen[r.gr] {
			continue
		}
		seen[r.gr] = true
		kinds = append(kinds, r)
	}
	if len(kinds) == 0 {
		return nil, nil // scope has only named includes (or none): the pool rule does not apply
	}
	if len(scopes) == 0 {
		// Namespaced scope with every declared namespace missing: the missing
		// namespaces are already reported, so do not also report an empty pool.
		return nil, nil
	}

	selectorString, err := labelSelectorString(m.LabelSelector)
	if err != nil {
		// The selector was already validated structurally in Part 1, so this is
		// defensive; return it as an error rather than silently treating the pool as empty.
		return nil, fmt.Errorf("failed to render label selector for source %q: %w", m.SourceName, err)
	}

	deduped := map[string]bool{}
	count := 0
	for _, k := range kinds {
		for _, sc := range scopes {
			list, err := h.listResourcesWithRetry(ctx, h.resourceInterface(k.gvr, sc), metav1.ListOptions{LabelSelector: selectorString})
			if err != nil {
				return nil, fmt.Errorf("failed to list %s for source %q: %w", k.entry.Kind, m.SourceName, err)
			}
			for i := range list.Items {
				item := &list.Items[i]
				if excluded.excludesName(k.gr, item.GetName()) {
					continue
				}
				key := k.gr + "/" + item.GetNamespace() + "/" + item.GetName()
				if deduped[key] {
					continue
				}
				deduped[key] = true
				count++
			}
		}
	}
	if count == 0 {
		return []Finding{newFinding(m.SourceName, includedField(scope),
			"unnamed selection matches no live objects after exclusions and labelSelector")}, nil
	}
	return nil, nil
}

// namedObjectExists reports whether a named object exists in any of the given
// scopes. A NotFound in a scope is not an error; any other error (transient or not)
// is returned to the caller.
func (h *BRHandler) namedObjectExists(ctx context.Context, gvr schema.GroupVersionResource, scopes []string, name string) (bool, error) {
	for _, scope := range scopes {
		if _, err := h.getResourceWithRetry(ctx, h.resourceInterface(gvr, scope), name); err != nil {
			if k8serrors.IsNotFound(err) {
				continue
			}
			return false, err
		}
		return true, nil
	}
	return false, nil
}

// nonEmptyNamespaces returns the namespaces with empty entries dropped (empty
// entries are reported separately by the namespace-entry structural check).
func nonEmptyNamespaces(namespaces []string) []string {
	out := make([]string, 0, len(namespaces))
	for _, ns := range namespaces {
		if ns != "" {
			out = append(out, ns)
		}
	}
	return out
}

// findingStrings renders findings to their string form.
func findingStrings(findings []Finding) []string {
	out := make([]string, 0, len(findings))
	for _, f := range findings {
		out = append(out, f.String())
	}
	return out
}

// maxFindingsMessageLen bounds the aggregated finding message carried in a
// condition. The full list is always logged; if the joined message would exceed
// this, it is summarised with an omitted count so the condition stays within the
// condition message limit.
const maxFindingsMessageLen = 1024

// findingsMessage joins findings into a single message suitable for a condition.
// If the joined message would exceed maxFindingsMessageLen it is truncated to the
// findings that fit, with a trailing summary of how many were omitted; callers
// log the full list separately.
func findingsMessage(findings []Finding) string {
	msgs := findingStrings(findings)
	full := strings.Join(msgs, "; ")
	if len(full) <= maxFindingsMessageLen {
		return full
	}
	var b strings.Builder
	included := 0
	for _, m := range msgs {
		// Reserve room for the trailing summary.
		if b.Len()+len(m)+2 > maxFindingsMessageLen-64 {
			break
		}
		if b.Len() > 0 {
			b.WriteString("; ")
		}
		b.WriteString(m)
		included++
	}
	fmt.Fprintf(&b, " (and %d more; see controller log for the full list)", len(msgs)-included)
	return b.String()
}
