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

// This file is the ConfigMap/Velero (oadpContent) adapter onto the source-independent
// selection model and validator (selection.go), mirroring backupcontent_source.go. It is
// the only part of the oadpContent validation layer that references the parsed Velero
// BackupSpec, so the deprecated spec.oadpContent path reuses every rule in
// ValidateBackupSelection by supplying its own adapter.

// backupSpecToSelectionModel maps a parsed Velero Backup spec (BackupSpec) into the
// source-independent SelectionModel: includedNamespaces becomes Namespaces, the
// namespaced/cluster-scoped included and excluded resource-type lists collapse into
// tagged ResourceEntry slices, and the top-level labelSelector is carried as-is (the
// validator applies it only to unnamed includes).
//
// Every entry is unnamed: the oadpContent path expresses whole-type selection through the
// resource-type lists and per-object selection through the apply-label annotation, which
// has no SelectionModel equivalent and stays validated by the oadp-specific checks
// (getObjsFromApplyLabel). ApplyLabel/ApplyWave are therefore not represented here.
func backupSpecToSelectionModel(spec BackupSpec) SelectionModel {
	m := SelectionModel{
		SourceName:    spec.Name,
		Namespaces:    spec.IncludedNamespaces,
		LabelSelector: spec.LabelSelector,
	}
	for _, kind := range spec.IncludedNamespaceScopedResources {
		m.Included = append(m.Included, ResourceEntry{Kind: kind, Scope: ScopeNamespaced})
	}
	for _, kind := range spec.IncludedClusterScopedResources {
		m.Included = append(m.Included, ResourceEntry{Kind: kind, Scope: ScopeClusterScoped})
	}
	for _, kind := range spec.ExcludedNamespaceScopedResources {
		m.Excluded = append(m.Excluded, ResourceEntry{Kind: kind, Scope: ScopeNamespaced})
	}
	for _, kind := range spec.ExcludedClusterScopedResources {
		m.Excluded = append(m.Excluded, ResourceEntry{Kind: kind, Scope: ScopeClusterScoped})
	}
	return m
}

// backupSpecsToSelectionModels builds selection models for the Velero Backup specs that
// use the type-based selection, i.e. those without the apply-label annotation. An
// apply-label backup is scoped exclusively to the annotated objects (the resource-type
// lists are ignored at fetch time), so it has no SelectionModel equivalent and is
// validated only by the oadp-specific apply-label checks; including it here would produce
// a spurious "no resource selection configured" finding.
func backupSpecsToSelectionModels(specs []BackupSpec) []SelectionModel {
	models := make([]SelectionModel, 0, len(specs))
	for _, spec := range specs {
		if spec.ApplyLabel != "" {
			continue
		}
		models = append(models, backupSpecToSelectionModel(spec))
	}
	return models
}
