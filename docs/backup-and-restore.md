# Backup and restore

- [Backup and restore](#backup-and-restore)
  - [Overview](#overview)
  - [Pre-Requisites](#pre-requisites)
  - [Backup and restore with BackupContent](#backup-and-restore-with-backupcontent)
    - [Two gated validation layers](#two-gated-validation-layers)
    - [Additional rules for BackupContent](#additional-rules-for-backupcontent)
    - [Worked examples](#worked-examples)
    - [Hub-driven upgrades with IBGU](#hub-driven-upgrades-with-ibgu)
  - [Deprecated: backup and restore with oadpContent](#deprecated-backup-and-restore-with-oadpcontent)
    - [LCA apply wave annotation](#lca-apply-wave-annotation)
    - [LCA apply label annotation](#lca-apply-label-annotation)
    - [oadpContent ConfigMap generation](#oadpcontent-configmap-generation)
      - [Platform backup and restore CRs](#platform-backup-and-restore-crs)
      - [Application backup and restore CRs](#application-backup-and-restore-crs)
      - [Create the oadpContent ConfigMap](#create-the-oadpcontent-configmap)
    - [Reference the oadpContent ConfigMap in the IBU CR](#reference-the-oadpcontent-configmap-in-the-ibu-cr)
  - [Monitoring backup or restore progress](#monitoring-backup-or-restore-progress)
  - [Debugging a failed backup or restore](#debugging-a-failed-backup-or-restore)

## Overview

The Lifecycle Agent operator (LCA) provides built-in, local backup and restore of platform and
application resources during image-based upgrades. The backup is captured on the SNO's own disk
under `/var/lib/containers/lca-backups` and reused after the pivot. **LCA does not require the OADP
operator, Velero, a `DataProtectionApplication` CR, or any S3-compatible object storage.**

There are two ways to declare what gets backed up and restored. They are mutually exclusive on a single IBU:

- **`spec.backupContent`** (recommended) — references `BackupContent` CRs (`lca.openshift.io/v1`, namespaced) by name. This is the native input format; see [Backup and restore with BackupContent](#backup-and-restore-with-backupcontent).
- **`spec.oadpContent`** (deprecated, still honoured) — references ConfigMaps that wrap Velero
  `Backup`/`Restore` CRs, as before, but processed by LCA's local backup engine with no OADP operator,
  object storage, or `DataProtectionApplication`. See
  [Deprecated: backup and restore with oadpContent](#deprecated-backup-and-restore-with-oadpcontent).
  The release that removes it is TBD.

Both formats are consumed by the same local backup/restore engine and produce the **same on-disk backup layout**. When **neither** `spec.backupContent` nor `spec.oadpContent` is configured, the upgrade proceeds with **no application backup**.

Moving an existing deployment from `oadpContent` to `backupContent` is a customer migration choice. This document describes how each format works; for when and how to migrate (including seed rebuilds and rollout order) see the migration guide tracked in CNF-28772.

During the Upgrade stage, before the cluster is rebooted to the new stateroot, LCA reads the configured
backup content, validates it, and captures the selected resources into the local backup directory.
After the cluster is rebooted to the new stateroot, LCA restores the captured resources from that same
directory. There is no object storage to clean up and no Velero `Restore` CRs to apply post-pivot.

## Pre-Requisites

- No OADP operator, object storage, or `DataProtectionApplication` CR is required.
- The target SNO must have a dedicated partition for `/var/lib/containers`, where the local backup directory lives. This is already a general IBU prerequisite (see [image-based-upgrade.md](image-based-upgrade.md#target-sno-prerequisites)).
- To use `spec.backupContent`, the target's LCA must support `BackupContent` and the upgrade must use a
  **new-format seed image**. An LCA from before this release drops the field, and the upgrade would
  proceed with no application backup. See [Additional rules for BackupContent](#additional-rules-for-backupcontent)
  and [Published capability information](image-based-upgrade.md#published-capability-information).

## Backup and restore with BackupContent

> **Note:** `spec.oadpContent` (the Velero `Backup`/`Restore` CRs wrapped in
> ConfigMaps, described in the [deprecated section](#deprecated-backup-and-restore-with-oadpcontent)
> of this document) is **deprecated**.
> The replacement is the `BackupContent` CRD, referenced by name from
> `spec.backupContent`. The two are mutually exclusive on a single IBU. Both are
> honoured by the same local backup/restore engine and produce the **same on-disk
> backup layout** (`layoutVersion 1.0.0`), consumed post-pivot by the same reader.
> LCA no longer requires the OADP operator for either path.

A `BackupContent` CR is inert, declarative input (it has no status and nothing
reconciles it). An IBU references one or more by name:

```yaml
spec:
  backupContent:
  - name: my-backup-content
```

The referenced `BackupContent` CRs are resolved **by name in LCA's install
namespace** (`openshift-lifecycle-agent` by default; the references carry no
namespace), the same way `seedImageRef.pullSecretRef` is resolved. A reference
that does not resolve there is a terminal Upgrade failure before the pivot — which
also makes a hub/spoke namespace mismatch loud.

LCA validates `spec.backupContent` in two places with the **same implementation**, so
the two stages apply **identical rules** and cannot diverge. What differs is how the
result is handled per stage. During **Prep** the referenced CRs are resolved and
validated so misconfiguration is caught before the upgrade window; Prep reports every
finding it can determine in a single pass rather than one per reconcile, and **any
finding or error requeues Prep rather than failing it**, because a misconfiguration can
still be corrected before the upgrade window. During **Upgrade pre-pivot** the CRs are
read again and re-validated with the same implementation (the referenced CRs and the
objects they select can change after Prep), and there **any finding or error is terminal**
and aborts the upgrade before the pivot. There are no Prep-only warnings and no
`BackupContent` annotations.

### Two gated validation layers

Validation runs in two layers, and **Part 2 runs only when Part 1 produced no
findings**:

- **Part 1 — structural spec validation.** A pure structural check over the spec.
  It uses API discovery to resolve and scope-check kinds, but performs no object
  `GET`/`LIST`. Every Part 1 violation is terminal.
- **Part 2 — live backup drill.** The live cluster checks (namespace/object
  existence and the pooled `LIST` for unnamed selections). Every Part 2 violation is
  terminal.

A **scope** (namespaced or cluster-scoped) is *configured* if it declares at least one
include. A scope with zero includes is *unused* and is not an error on its own —
namespaced-only and cluster-only `BackupContent`s are both valid. An include
*survives* exclusions unless they remove it: a kind-only exclusion removes the whole
kind; a named include survives if at least one of its names is not excluded.

**Part 1 (structural):**

- A `spec.backupContent[].name` that does not resolve to an existing `BackupContent`
  in LCA's install namespace.
- An included or excluded kind that does not resolve to exactly one API resource:
  an unknown kind, a bare name that is ambiguous across API groups (the error names
  the groups and asks for `<resource>.<group>`), or a kind that cannot be confirmed
  because discovery is incomplete.
- A kind listed under the wrong scope: a cluster-scoped kind in
  `namespacedResources`/`excludedNamespacedResources`, or a namespaced kind in
  `clusterScopedResources`/`excludedClusterScopedResources`.
- A syntactically invalid `spec.labelSelector`, or an empty namespace/object-name
  entry.
- A misspelled, unresolvable, or ambiguous exclusion. An exclusion is never silently
  dropped.
- A structural scope mismatch: `namespacedResources` set but `namespaces` empty (and
  vice versa); an excluded list set while its corresponding included list is empty; a
  scope whose every declared include is removed by exclusions; or no scope configured
  at all.

**Part 2 (live drill)** (only runs when Part 1 is clean):

- A declared namespace in `spec.namespaces` that does not exist.
- A surviving, explicitly named included object that does not exist in any declared
  namespace (namespaced scope) or in cluster scope.
- A scope with at least one surviving *unnamed* include whose pooled live `LIST`
  (across the declared namespaces, with the top-level `labelSelector` applied and
  name-based exclusions removed, deduplicated and summed across the unnamed kinds)
  matches **zero** objects. The pool is an OR across kinds: any one unnamed kind with
  at least one live object satisfies it. A `labelSelector` that matches zero objects
  therefore fails this check (for the `BackupContent` path). A scope with only named
  includes skips this rule.

A discovery or API failure during validation (whether transient or not) is handled by
stage, not treated as a configuration finding: Prep requeues (it does not fail), while
Upgrade pre-pivot treats it as terminal (so it does not requeue forever and leave the
node stuck in the pre-pivot window). In-process bounded retry still absorbs momentary
API blips at both stages before the error surfaces.

When neither `spec.backupContent` nor `spec.oadpContent` is configured, Prep completes
and the `PrepCompleted` message ends with `no application backup configured`. When
`spec.backupContent` is configured and valid, the message instead ends with
`validated BackupContent: <names>` (and `validated oadpContent: <names>` on the
deprecated path); the validated CR names are listed, truncated with `(and N more)`
when the list is long.

The engine honours the `BackupContent` field semantics as follows:

- **Per-entry names.** Each entry in `namespacedResources` / `clusterScopedResources`
  specifies a kind and an optional list of `names`. An entry without names selects
  all objects of that kind in scope; an entry with names selects exactly those
  objects. A single `BackupContent` may mix named and unnamed entries, and each
  entry is handled independently.
- **labelSelector scope.** The top-level `labelSelector` is applied **only** to the
  unnamed included entries. It never applies to named entries, and never to the
  excluded lists.
- **Kind-and-name exclusions.** `excludedNamespacedResources` /
  `excludedClusterScopedResources` are applied independently of the `labelSelector`.
  An excluded entry without names excludes the whole kind; an excluded entry with
  names excludes only those objects (including objects that were explicitly named in
  the included lists). Exclusions work for both namespaced and cluster-scoped
  resources.
- **Independent backup and restore waves.** `backupWave` orders backup capture and
  `restoreWave` orders restore, independently of each other. Both are optional, range
  0..100, and an omitted wave is processed last, after all explicitly numbered waves.
  The restore order on disk is derived solely from `restoreWave`.
- **Always-on restorePVs / restoreStatus.** On the `BackupContent` path the
  PersistentVolume `claimRef` is always removed (so a PV can rebind to its restored
  PVC) and `logicalvolumes` status is always restored. There are no per-entry knobs
  for these; they are always on.

The namespaces listed in `spec.namespaces` are always backed up first so they are
recreated (in restore wave 0) before their contained resources. If
`spec.backupContent` is set and the backup directory is missing post-pivot, the
restore fails terminally, exactly as it does for `oadpContent`.

Conversely, if neither `spec.backupContent` nor `spec.oadpContent` is configured
but a local backup directory is left behind on disk (for example, from a failed
Idle cleanup of a previous upgrade), the restore fails terminally rather than
silently applying the leftover backup.

### Additional rules for BackupContent

- **Hooks are not supported.** Unlike Velero, `BackupContent` has no backup or
  restore hooks. There is no field for them and none run; the engine only captures
  and re-applies the selected resources.
- **Apply BackupContent CRs with strict field validation.** `BackupContent` is a CRD
  with a structural schema, so the API server **silently prunes unknown or misspelled
  fields** on apply. A typo in a field name is dropped without error and that part of
  your selection is silently lost. Apply BackupContent CRs with strict field
  validation so a typo surfaces as an error instead:

  ```console
  oc apply --server-side --validate=strict -f my-backup-content.yaml
  # or
  oc create --validate=strict -f my-backup-content.yaml
  ```

- **Use `spec.backupContent` only with a new-format seed image.** An LCA from before
  this release does not understand the field and drops it; with an old-format seed the
  upgrade would proceed with **no application backup**. This is a hard user-facing
  rule, not only a hub-side early warning. LCA publishes the seed format version it
  expects via `status.seedFormatVersion` and the `seedformatversion.lca.openshift.io`
  ClusterClaim; see [Published capability information](image-based-upgrade.md#published-capability-information).
- **Do not edit or delete the referenced BackupContent CRs or ConfigMaps between Prep
  and Upgrade.** LCA re-reads and re-validates them at Upgrade pre-pivot, so changes
  made after Prep take effect — or cause a terminal pre-pivot failure — at that
  re-read rather than being ignored.

### Worked examples

The examples below are spoke-side `lca.openshift.io/v1` `BackupContent` CRs. The
telco-reference repo publishes the hub-side equivalents used on the IBGU path, from
which TALM creates these (see [Hub-driven upgrades with IBGU](#hub-driven-upgrades-with-ibgu)).
They are the native equivalents of the deprecated Velero `Backup`/`Restore`
examples shown later in this document. Because `BackupContent` can select objects by
name, the scoping that previously required the `lca.openshift.io/apply-label`
annotation is expressed directly through per-entry `names`.

Platform artifacts (ACM klusterlet, RHACM environments only):

```yaml
apiVersion: lca.openshift.io/v1
kind: BackupContent
metadata:
  name: acm-klusterlet
  namespace: openshift-lifecycle-agent
spec:
  backupWave: 1
  restoreWave: 1
  namespaces:
  - open-cluster-management-agent
  namespacedResources:
  - kind: deployments.apps
    names:
    - klusterlet
  - kind: serviceaccounts
    names:
    - klusterlet
  - kind: secrets
    names:
    - bootstrap-hub-kubeconfig
    - open-cluster-management-image-pull-credentials
  clusterScopedResources:
  - kind: klusterlets.operator.open-cluster-management.io
    names:
    - klusterlet
  - kind: clusterroles.rbac.authorization.k8s.io
    names:
    - klusterlet
    - open-cluster-management:klusterlet-admin-aggregate-clusterrole
  - kind: clusterrolebindings.rbac.authorization.k8s.io
    names:
    - klusterlet
  - kind: priorityclasses.scheduling.k8s.io
    names:
    - klusterlet-critical
  - kind: customresourcedefinitions.apiextensions.k8s.io
    names:
    - klusterlets.operator.open-cluster-management.io
```

> [!NOTE]
>
> 1. Keep the `open-cluster-management-image-pull-credentials` secret. ACM creates it for every managed cluster
>    imported in the default (non-hosted) mode on ACM 2.9 / MCE 2.4 and later, even when the `multiclusterhub` CR
>    sets no `.spec.imagePullSecret` (the secret then holds an empty docker config). Remove that name only if the
>    secret is absent from the `open-cluster-management-agent` namespace on the managed cluster, as it can be with an
>    older hub: LCA fails validation on a named object that does not exist.
> 2. If ACM is below 2.10 and MCE is below 2.5.0, remove the `priorityclasses.scheduling.k8s.io` entry.
> 3. On IBGU-managed spokes, add `open-cluster-management:klusterlet-work:ibu-role` to the `clusterroles.rbac.authorization.k8s.io` names.

There are two local storage implementations for SNO: Local Storage Operator (LSO) and Logical Volume
Manager Storage (LVMS). The persistent volumes must be provided by either LSO or LVMS on a given target
cluster, not both. When **LSO** is used, LCA automatically backs up the `LocalVolumes` CRs and their
`StorageClasses` and restores them post-pivot — no `BackupContent` is needed for them, and application
`BackupContent` must **not** include `persistentvolumes` (the PVs are static). When **LVMS** is used,
add the following platform `BackupContent`:

```yaml
apiVersion: lca.openshift.io/v1
kind: BackupContent
metadata:
  name: lvmcluster
  namespace: openshift-lifecycle-agent
spec:
  backupWave: 2
  restoreWave: 2
  namespaces:
  - openshift-storage
  namespacedResources:
  - kind: lvmclusters
  - kind: lvmvolumegroups
  - kind: lvmvolumegroupnodestatuses
```

> [!IMPORTANT]
> Give platform content a lower `restoreWave` than your application content, so the `LVMCluster` operand is up and running before the application resources are restored.

Application content. On the `BackupContent` path, PV `claimRef` clearing and
`logicalvolumes` status restore are **always on**, so there are no `restorePVs` /
`restoreStatus` knobs to set: for an LVMS-backed application you only need to include
the right kinds (`persistentvolumes` and `logicalvolumes.topolvm.io`, plus
`volumesnapshotcontents` if volume snapshots are used):

```yaml
apiVersion: lca.openshift.io/v1
kind: BackupContent
metadata:
  name: test-app
  namespace: openshift-lifecycle-agent
spec:
  backupWave: 3
  restoreWave: 3
  namespaces:
  - test
  namespacedResources:
  - kind: secrets
  - kind: persistentvolumeclaims
  - kind: deployments
  - kind: statefulsets
  - kind: configmaps
  - kind: cronjobs
  - kind: services
  - kind: jobs
  - kind: poddisruptionbudgets
  # - kind: <application custom resource>
  clusterScopedResources:
  - kind: persistentvolumes
  - kind: logicalvolumes.topolvm.io
```

> [!NOTE]
>
> 1. Add any custom resources created by your application under `namespacedResources` or `clusterScopedResources` as appropriate.
> 2. For an **LSO**-backed application, omit the `persistentvolumes` and `logicalvolumes.topolvm.io` entries.

### Hub-driven upgrades with IBGU

For hub-driven, fleet-wide upgrades, use the `ImageBasedGroupUpgrade` (IBGU) flow
rather than editing per-spoke IBUs. On that path you author the backup content on the
hub and the Topology Aware Lifecycle Manager (TALM) copies each `BackupContent` CR to
the spoke's install namespace before driving the spoke IBU, which then references it by
name exactly as described above. The hub-side reference CRs (CNF-28676) carry the same
`BackupContentSpec`; TALM applies the spoke-side `lca.openshift.io/v1` `BackupContent`
form shown in [Worked examples](#worked-examples).

## Deprecated: backup and restore with oadpContent

> **Note:** `spec.oadpContent` is **deprecated** (use [`spec.backupContent`](#backup-and-restore-with-backupcontent)
> instead), but it remains honoured for backward compatibility; the removal release is
> TBD. The ConfigMaps still wrap Velero-format `Backup`/`Restore` CRs, but they are
> processed by LCA's **local backup engine** — there is no OADP operator, no object
> storage, no `DataProtectionApplication`, and nothing is created in an `openshift-adp`
> namespace. LCA reads only the subset of each Velero `Backup`/`Restore` CR that it
> understands and ignores the rest.

> **Note:** `spec.oadpContent` shares the same two-place, same-implementation
> validation contract as `spec.backupContent` described above. Its Velero `Backup` CRs
> are validated through the same two gated layers (structural validation, then the live
> backup drill), re-validated at Upgrade pre-pivot, and handled the same way per stage:
> **non-terminal at Prep** (any finding or API/discovery error requeues Prep rather than
> failing it) and **terminal at Upgrade pre-pivot** (any finding or error aborts the
> upgrade without requeuing). The `oadpContent`-specific checks (Backup/Restore pairing,
> apply-wave, and the apply-label annotation) continue to run in addition to the shared
> validation.

### LCA apply wave annotation

The annotation `lca.openshift.io/apply-wave` is supported in the backup or restore CR to define the order in which the backup or restore CRs are applied by LCA. The value of the annotation should be a string number, for example:

```yaml
annotations:
  lca.openshift.io/apply-wave: "1"
```

If the annotation is provided in the backup or restore CRs, they are applied in increasing order based on the annotation value. LCA moves on to the next group of CRs only after completing the previous group with the same wave number.
If no `lca.openshift.io/apply-wave` annotation is defined in a backup or restore CR, that CR is applied **last**, after all explicitly numbered waves (the default wave is the maximum `int32` value). Unannotated CRs are not applied "all together" with the numbered ones.

### LCA apply label annotation

The deprecated Velero `Backup` format scopes a backup by label selector and cannot back up specific CRs
by object name. The `lca.openshift.io/apply-label` annotation provides a way for users to pass in specific
resources so the backup picks up exactly those objects. (On the
[`spec.backupContent`](#backup-and-restore-with-backupcontent) path this is unnecessary — list the object
`names` directly in the CR.)

The resources are passed using the `lca.openshift.io/apply-label` annotation. The value should be a list of comma
separated objects in `group/version/resource/name` format for cluster-scoped resources or
`group/version/resource/namespace/name` format for namespace-scoped resources, and it should be attached to the related
Backup CR. For example:

```yaml
apiVersion: velero.io/v1
kind: Backup
metadata:
  name: acm-klusterlet
  namespace: openshift-lifecycle-agent
  annotations:
    lca.openshift.io/apply-label: rbac.authorization.k8s.io/v1/clusterroles/klusterlet,apps/v1/deployments/open-cluster-management-agent/klusterlet
spec:
  includedNamespaces:
   - open-cluster-management-agent
  includedClusterScopedResources:
   - clusterroles
  includedNamespaceScopedResources:
   - deployments
```

By adding this annotation, LCA limits the backup scope exclusively to the objects named in it. LCA reads those objects by name directly.

> [!IMPORTANT]
> Please note that to use the `apply-label` annotation for backing up specific resources, the resources listed in the annotation should also be properly included in the spec.
> Additionally, if the `apply-label` annotation is used in the backup CR, only the resources listed in the annotation will be backed up, regardless of whether other resource types are specified in the spec or not.

LCA validates the `apply-label` annotation against this contract. For every reference it confirms the requested group/version/resource exists and that its discovered scope matches the annotation syntax (a namespace-scoped reference carries a namespace, a cluster-scoped one does not).
It also requires a namespaced reference's namespace to be listed in `spec.includedNamespaces` and its kind in `spec.includedNamespaceScopedResources`, and a cluster-scoped reference's kind to be listed in `spec.includedClusterScopedResources`.
A `CustomResourceDefinition` referenced via `apply-label` is exempt from the `spec.includedClusterScopedResources` requirement
(as in the ACM `acm-klusterlet` example in the Platform backup and restore CRs section, which references
`apiextensions.k8s.io/v1/customresourcedefinitions/klusterlets.operator.open-cluster-management.io` without listing `customresourcedefinitions`);
its group/version, scope, and live object existence are still validated.
The spec resource entries are matched by meaning (bare, singular, Kind-like, short-name, and group-qualified forms are all accepted).
Once those structural checks pass, LCA also verifies live that every included namespace and every referenced object exists.
Included kinds that are not referenced by the annotation are reported as warnings (they are unused under `apply-label`), not errors.
As with `backupContent`, a validation finding or an API/discovery error requeues during `Prep` and fails the `Upgrade` terminally at pre-pivot.

### oadpContent ConfigMap generation

The required backup and restore CRs for the upgrade are wrapped within ConfigMaps. These ConfigMaps should
only contain backup and restore CRs in YAML format or multiple-document YAML format. Any other type of CR
is unrecognized by LCA and is disregarded. The ConfigMap can live in any namespace (for example,
`openshift-lifecycle-agent`); it is referenced from the IBU by name and namespace.

#### Platform backup and restore CRs

`PlatformBackupRestore.yaml` defines the ACM artifacts that must be backed up and restored over the upgrade. This is for RHACM environments only.

```yaml
apiVersion: velero.io/v1
kind: Backup
metadata:
  name: acm-klusterlet
  namespace: openshift-lifecycle-agent
  annotations:
    lca.openshift.io/apply-label: "apps/v1/deployments/open-cluster-management-agent/klusterlet,v1/secrets/open-cluster-management-agent/bootstrap-hub-kubeconfig,rbac.authorization.k8s.io/v1/clusterroles/klusterlet,v1/serviceaccounts/open-cluster-management-agent/klusterlet,scheduling.k8s.io/v1/priorityclasses/klusterlet-critical,rbac.authorization.k8s.io/v1/clusterroles/open-cluster-management:klusterlet-admin-aggregate-clusterrole,rbac.authorization.k8s.io/v1/clusterrolebindings/klusterlet,operator.open-cluster-management.io/v1/klusterlets/klusterlet,apiextensions.k8s.io/v1/customresourcedefinitions/klusterlets.operator.open-cluster-management.io,v1/secrets/open-cluster-management-agent/open-cluster-management-image-pull-credentials"
spec:
  includedNamespaces:
  - open-cluster-management-agent
  includedClusterScopedResources:
  - klusterlets.operator.open-cluster-management.io
  - clusterroles.rbac.authorization.k8s.io
  - clusterrolebindings.rbac.authorization.k8s.io
  - priorityclasses.scheduling.k8s.io
  includedNamespaceScopedResources:
  - deployments
  - serviceaccounts
  - secrets
---
apiVersion: velero.io/v1
kind: Restore
metadata:
  name: acm-klusterlet
  namespace: openshift-lifecycle-agent
  annotations:
    lca.openshift.io/apply-wave: "1"
spec:
  backupName:
    acm-klusterlet
```

> [!IMPORTANT]
>
> 1. Keep `v1/secrets/open-cluster-management-agent/open-cluster-management-image-pull-credentials` in the
>    `apply-label` annotation. ACM creates this secret for every managed cluster imported in the default (non-hosted)
>    mode on ACM 2.9 / MCE 2.4 and later, even when the `multiclusterhub` CR sets no `.spec.imagePullSecret`. Remove it
>    only if the secret is absent from the `open-cluster-management-agent` namespace on the managed cluster, as it can
>    be with an older hub: every `apply-label` object must exist.
> 2. If ACM is below 2.10, and MCE is below 2.5.0, the `scheduling.k8s.io/v1/priorityclasses/klusterlet-critical` must be excluded from `lca.openshift.io/apply-label`, along with `priorityclasses.scheduling.k8s.io` from `spec.includedClusterScopedResources`.

There are two local storage implementations for SNO. One is provided by Local Storage Operator (LSO), and the other is provided by Logical Volume Manager Storage (LVMS). The persistent volumes must be provided by either LSO or LVMS on a given target cluster for IBU, not both.
When LSO is used to create persistent storage in the target cluster, LCA automatically backs up all the `LocalVolumes` CRs along with their associated `StorageClasses` CRs at the pre-pivot and restores them at the post-pivot upgrade. No backup and restore CRs are needed.

However, when LVMS is used, the following `PlatformBackupRestoreLvms.yaml` defining the LVMS artifacts must be added in the ConfigMap. These objects ensure the proper / expected functioning of this feature when using LVMS.

```yaml
apiVersion: velero.io/v1
kind: Backup
metadata:
  name: lvmcluster
  namespace: openshift-lifecycle-agent
spec:
  includedNamespaces:
    - openshift-storage
  includedNamespaceScopedResources:
    - lvmclusters
    - lvmvolumegroups
    - lvmvolumegroupnodestatuses
---
apiVersion: velero.io/v1
kind: Restore
metadata:
  name: lvmcluster
  namespace: openshift-lifecycle-agent
  annotations:
    lca.openshift.io/apply-wave: "2"
spec:
  backupName:
    lvmcluster
```

> [!IMPORTANT]
> Mind that `apply-wave` annotation for the above platform restore objects should be numerically lower than the app's one, in this way
> when the app resources are restored, the platform will be ready and the `LVMCluster` operand will be already up and running in the cluster.

#### Application backup and restore CRs

A separate backup and restore CR must be created to scope the backup to the specific cluster scoped resources created by the application. Here is an example:

`ApplicationClusterScopedBackupRestore.yaml`

```yaml
apiVersion: velero.io/v1
kind: Backup
metadata:
  name: backup-app-cluster-resources
  namespace: openshift-lifecycle-agent
  annotations:
    lca.openshift.io/apply-label: "apiextensions.k8s.io/v1/customresourcedefinitions/test.example.com,security.openshift.io/v1/securitycontextconstraints/test,rbac.authorization.k8s.io/v1/clusterroles/test-role,rbac.authorization.k8s.io/v1/clusterrolebindings/system:openshift:scc:test" # <1>
spec:
  includedClusterScopedResources:
  - customresourcedefinitions
  - securitycontextconstraints
  - clusterrolebindings
  - clusterroles
  excludedClusterScopedResources:
  - Namespace
---
apiVersion: velero.io/v1
kind: Restore
metadata:
  name: test-app-cluster-resources
  namespace: openshift-lifecycle-agent
  annotations:
    lca.openshift.io/apply-wave: "3"
spec:
  backupName:
    test-app-cluster-resources
```

> [!NOTE]
>
> 1. As mentioned in above section **LCA apply label annotation**, the annotation `lca.openshift.io/apply-label` offers a method to back up specific resources exclusively. You are required to replace the example resource names in the `lca.openshift.io/apply-label` with your actual resources.

When LSO is used to create persistent volumes, the `persistentVolumes` must be excluded in the application backup CR. Here is an example:

`ApplicationBackupRestoreLso.yaml`

```yaml
apiVersion: velero.io/v1
kind: Backup
metadata:
  name: test-app
  namespace: openshift-lifecycle-agent
spec:
  includedNamespaces:
  - test
  includedNamespaceScopedResources:
  - secrets
  - persistentvolumeclaims
  - deployments
  - statefulsets
  - configmaps
  - cronjobs
  - services
  - job
  - poddisruptionbudgets
  - <application custom resources>   # <1>
  excludedClusterScopedResources:
  - persistentVolumes
---
apiVersion: velero.io/v1
kind: Restore
metadata:
  name: test-app
  namespace: openshift-lifecycle-agent
  annotations:
    lca.openshift.io/apply-wave: "4"
spec:
  backupName:
    test-app
```

> [!NOTE]
>
> 1. Custom resources created by the application if any

When LVMS is used to create persistent volumes, ensure that the following required fields are included to guarantee the preservation of each PV content during IBU. Here is an example:

`ApplicationBackupRestoreLvms.yaml`

```yaml
apiVersion: velero.io/v1
kind: Backup
metadata:
  name: test-app
  namespace: openshift-lifecycle-agent
spec:
  includedNamespaces:
  - test
  includedNamespaceScopedResources:
  - secrets
  - persistentvolumeclaims
  - deployments
  - statefulsets
  - configmaps
  - cronjobs
  - services
  - job
  - poddisruptionbudgets
  - <application custom resources>  # <1>
  includedClusterScopedResources:
  - persistentVolumes              # <- required field
  - logicalvolumes.topolvm.io      # <- required field
---
apiVersion: velero.io/v1
kind: Restore
metadata:
  name: test-app
  namespace: openshift-lifecycle-agent
  annotations:
    lca.openshift.io/apply-wave: "4"
spec:
  backupName:
    test-app
  restorePVs: true               # <- required field
  restoreStatus:                 # <- required field
    includedResources:           # <- required field
    - logicalvolumes             # <- required field
```

> [!NOTE]
>
> 1. Custom resources created by the application if any
> 2. If volume snapshots are used, ensure to include `volumesnapshotcontents` in the `includedClusterScopedResources` as well

> [!IMPORTANT]
> Adjust the examples for application backup and restore CRs based on your application.

#### Create the oadpContent ConfigMap

Create the ConfigMap with `oc create configmap` on the target cluster with the above backup and restore YAMLs, for example:

```console
oc create configmap oadp-cm -n openshift-lifecycle-agent \
--from-file=PlatformBackupRestore.yaml=PlatformBackupRestore.yaml \
--from-file=ApplicationClusterScopedBackupRestore.yaml \
--from-file=ApplicationBackupRestoreLso.yaml
```

### Reference the oadpContent ConfigMap in the IBU CR

To enable backup and restore during the upgrade stage using the deprecated path, update the IBU CR with the ConfigMap in the `spec.oadpContent` field.

```yaml
apiVersion: lca.openshift.io/v1
kind: ImageBasedUpgrade
metadata:
  name: upgrade
spec:
  ...
  oadpContent:
  - name: oadp-cm
    namespace: openshift-lifecycle-agent
```

## Monitoring backup or restore progress

Backup and restore run inside LCA; there are no Velero `Backup`/`Restore` objects and no `openshift-adp` namespace to watch. Monitor progress through LCA logs and the IBU status conditions.

Monitor the LCA logs:

```console
oc logs -n openshift-lifecycle-agent -l app.kubernetes.io/component=lifecycle-agent -c manager -f | grep BackupRestore
```

Watch the IBU conditions for backup/restore progress and failures:

```console
oc get imagebasedupgrade upgrade -o jsonpath='{range .status.conditions[*]}{.type}{"\t"}{.status}{"\t"}{.reason}{"\t"}{.message}{"\n"}{end}'
```

## Debugging a failed backup or restore

When a backup or restore fails, the terminal error is reported on the IBU status conditions and in the LCA logs (there is no Velero CLI or Velero pod). Inspect both, then examine the local backup directory on the node.

The captured backup is stored on the SNO's disk under `/var/lib/containers/lca-backups`. Pre-pivot it holds the resources captured from the current stateroot; post-pivot the same directory is read to restore them. Inspect it from the LCA manager pod:

```console
oc exec -n openshift-lifecycle-agent -c manager "$(oc get pods -n openshift-lifecycle-agent -l app.kubernetes.io/name=lifecycle-agent-operator -o jsonpath='{.items[0].metadata.name}')" \
  -- chroot /host /bin/bash -c "ls -R /var/lib/containers/lca-backups"
```

The directory is organized by restore ordinal group (derived from `restoreWave`); each group also carries
a `restore-config.json` describing the restore-time configuration, and a `restore-completed` marker is
written once a restore has fully completed. If the backup directory is missing post-pivot while backup
content was configured, the restore fails terminally.
