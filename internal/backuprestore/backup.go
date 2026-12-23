/*
Copyright 2023.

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

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// reclaimPolicyUpdatedValue is the value of updatedReclaimPolicyAnnotation set on a PV
// whose reclaim policy LCA changed to Retain during pre-pivot, so the Idle (or recovery)
// cleanup can revert exactly those PVs.
const reclaimPolicyUpdatedValue = "true"

// +kubebuilder:rbac:groups=core,resources=persistentvolumes,verbs=get;list;watch;update

// PatchPVsReclaimPolicy - when LVMS is configured, we need to patch PVs with Retain as
// the persistentVolumeReclaimPolicy to prevent data loss during upgrade.
//
// The initial PV List is hardened against transient API failures (see listPVsWithRetry), and
// each PV update is hardened against short-lived failures (see updatePVReclaimPolicyWithRetry):
// an update conflict is retried after re-reading the PV, and a transient API failure is
// retried with a bounded backoff. Only a failure that persists after both retry layers is
// terminal. This runs at Upgrade pre-pivot where every error aborts the upgrade, so a single
// conflict, timeout, or throttle must not fail an otherwise recoverable patch.
//
// If the patch fails after any PV was already changed to Retain, those PVs would
// otherwise stay Retain until Idle cleanup; this attempts to restore their previous
// reclaim policy (bounded, in-operation recovery) before returning the terminal failure.
// The restore is attempted even when no PV was locally counted as patched, so a PV whose
// Update persisted server-side but returned a retryable error (and was therefore not
// counted) is still reverted. A cleanup failure is surfaced alongside — never replacing —
// the original patch failure.
func (h *BRHandler) PatchPVsReclaimPolicy(ctx context.Context) error {
	pvList, err := h.listPVsWithRetry(ctx)
	if err != nil {
		return fmt.Errorf("failed to list PersistentVolumes: %w", err)
	}

	if len(pvList.Items) == 0 {
		h.Log.Info("No PersistentVolumes found in the cluster, skipping.")
		return nil
	}

	var patched []string
	for i := range pvList.Items {
		pv := &pvList.Items[i]
		pvAnnotations := pv.GetAnnotations()
		if pvAnnotations == nil {
			continue
		}
		hasLvmsAnnotation := pvAnnotations[topolvmAnnotation] == topolvmValue
		if !hasLvmsAnnotation || pv.Spec.PersistentVolumeReclaimPolicy != corev1.PersistentVolumeReclaimDelete {
			continue
		}

		h.Log.Info("Patching persistentVolumeReclaimPolicy to Retain", "pv-name", pv.Name)
		updated, err := h.updatePVReclaimPolicyWithRetry(ctx, pv.Name, func(p *corev1.PersistentVolume) bool {
			// Re-check eligibility on the freshly fetched PV: its policy may have changed
			// between the List above and the Get inside the retry. Only patch a PV that is
			// still an LVMS volume with a Delete reclaim policy; otherwise leave it untouched
			// so we never stamp the marker on (and later revert to Delete) a PV another writer
			// deliberately moved to Retain.
			if p.GetAnnotations()[topolvmAnnotation] != topolvmValue ||
				p.Spec.PersistentVolumeReclaimPolicy != corev1.PersistentVolumeReclaimDelete {
				h.Log.Info("WARNING: PV reclaim policy was mutated between list and get; skipping patch to avoid data loss",
					"pv-name", p.Name, "reclaim-policy", p.Spec.PersistentVolumeReclaimPolicy)
				return false
			}
			p.Spec.PersistentVolumeReclaimPolicy = corev1.PersistentVolumeReclaimRetain
			if p.Annotations == nil {
				p.Annotations = map[string]string{}
			}
			p.Annotations[updatedReclaimPolicyAnnotation] = reclaimPolicyUpdatedValue
			return true
		})
		if err != nil {
			patchErr := fmt.Errorf("failed to update PersistentVolume %s: %w", pv.Name, err)
			// Attempt to restore any PVs already changed to Retain before returning the
			// terminal failure. This runs even when the local `patched` slice is empty: a
			// PV whose Update persisted server-side but returned a retryable error is
			// marked Retain on-cluster yet (correctly) not counted in `patched`, because
			// its fresh-read eligibility check fails when re-read (its policy is no longer
			// Delete). RestorePVsReclaimPolicy reverts exactly the PVs carrying
			// updatedReclaimPolicyAnnotation by re-listing the cluster — the on-cluster
			// marker is the real source of truth, not the local slice — so it reverts
			// those PVs too. Without this, such a PV would stay Retain until Idle cleanup,
			// contrary to the in-operation partial-failure recovery contract. When nothing
			// was actually marked, the restore is a harmless no-op (a single extra List).
			h.Log.Info("Patch failed; attempting to restore the reclaim policy of any already-changed PVs",
				"patched", patched, "error", patchErr.Error())
			if restoreErr := h.RestorePVsReclaimPolicy(ctx); restoreErr != nil {
				return fmt.Errorf("%w; additionally failed to restore reclaim policies of already-patched PVs: %w", patchErr, restoreErr)
			}
			return patchErr
		}
		if !updated {
			// The PV no longer qualified when re-read (another writer changed it between
			// list and get); it was left unchanged, so do not count it as patched.
			continue
		}
		patched = append(patched, pv.Name)
	}

	return nil
}

// RestorePVsReclaimPolicy restores the persistentVolumeReclaimPolicy field back to its original value,
// in PVs created by LVMS (this field was updated during pre-pivot by LCA).
//
// Each PV update is hardened the same way as PatchPVsReclaimPolicy
// (updatePVReclaimPolicyWithRetry): conflicts are retried after re-reading the PV and
// transient API failures are retried with a bounded backoff, so the recovery path and the
// Idle-cleanup path are equally resilient to short-lived failures.
func (h *BRHandler) RestorePVsReclaimPolicy(ctx context.Context) error {
	pvList, err := h.listPVsWithRetry(ctx)
	if err != nil {
		return fmt.Errorf("failed to list PersistentVolumes: %w", err)
	}

	if len(pvList.Items) == 0 {
		h.Log.Info("No PersistentVolumes found in the cluster, skipping.")
		return nil
	}

	for i := range pvList.Items {
		pv := &pvList.Items[i]
		pvAnnotations := pv.GetAnnotations()
		if pvAnnotations == nil || pvAnnotations[updatedReclaimPolicyAnnotation] != reclaimPolicyUpdatedValue {
			continue
		}

		h.Log.Info("Restoring back the persistentVolumeReclaimPolicy to Delete", "pv-name", pv.Name)
		if _, err := h.updatePVReclaimPolicyWithRetry(ctx, pv.Name, func(p *corev1.PersistentVolume) bool {
			// Re-check the marker on the freshly fetched PV: another writer may have removed
			// updatedReclaimPolicyAnnotation between the List above and the Get inside the
			// retry. Only revert PVs LCA actually patched; otherwise leave the PV unchanged so
			// we never force Delete onto a PV LCA no longer owns.
			if p.GetAnnotations()[updatedReclaimPolicyAnnotation] != reclaimPolicyUpdatedValue {
				h.Log.Info("WARNING: PV updated-reclaim-policy marker was removed between list and get; skipping restore",
					"pv-name", p.Name)
				return false
			}
			p.Spec.PersistentVolumeReclaimPolicy = corev1.PersistentVolumeReclaimDelete
			delete(p.Annotations, updatedReclaimPolicyAnnotation)
			return true
		}); err != nil {
			return fmt.Errorf("failed to update PersistentVolume %s: %w", pv.Name, err)
		}
	}

	return nil
}

// updatePVReclaimPolicyWithRetry updates a single PersistentVolume, applying mutate to the
// latest version of the object before each write. It combines two retry layers so a single
// short-lived failure does not fail the Upgrade:
//   - retry.RetryOnConflict re-reads the PV and re-applies mutate when the Update returns a
//     409 Conflict (another writer changed the PV between the read and the write);
//   - retryWithBackoff re-runs the whole update with a bounded backoff for transient API
//     errors (server timeout, throttling, service unavailable), matching the transient-error
//     handling used elsewhere on the backup/restore paths.
//
// The PV is always re-read from the API server (never taken from a stale list) so the write
// carries the latest resourceVersion and does not clobber a concurrent change.
//
// mutate re-checks eligibility on the freshly fetched PV and returns false when the PV no
// longer qualifies for the change (another writer mutated it between the caller's List and
// this Get). In that case the PV is left untouched, no Update is issued, and the returned
// bool is false so the caller can avoid counting it. Only a failure that persists after both
// retry layers is returned as an error.
func (h *BRHandler) updatePVReclaimPolicyWithRetry(ctx context.Context, name string, mutate func(pv *corev1.PersistentVolume) bool) (bool, error) {
	var updated bool
	err := retryWithBackoff(ctx, func() error {
		return retry.RetryOnConflict(retry.DefaultRetry, func() error {
			pv := &corev1.PersistentVolume{}
			if err := h.Get(ctx, client.ObjectKey{Name: name}, pv); err != nil {
				return err //nolint:wrapcheck
			}
			if !mutate(pv) {
				updated = false
				return nil
			}
			if err := h.Update(ctx, pv); err != nil {
				return err //nolint:wrapcheck
			}
			updated = true
			return nil
		})
	})
	if err != nil {
		return false, err
	}
	return updated, nil
}

// listPVsWithRetry lists all PersistentVolumes, retrying transient API errors (server
// timeout, throttling, service unavailable) with a bounded in-process backoff — the same
// policy that hardens the per-PV updates (see updatePVReclaimPolicyWithRetry) and the
// backup/restore paths. This runs at Upgrade pre-pivot (patch) and Idle/recovery cleanup
// (restore), where a single momentarily unavailable API server must not fail an otherwise
// recoverable operation. Only a failure that persists after the retries is returned; the
// list is re-read from scratch on every attempt so a partially populated result from a
// failed attempt is never returned.
func (h *BRHandler) listPVsWithRetry(ctx context.Context) (*corev1.PersistentVolumeList, error) {
	var pvList *corev1.PersistentVolumeList
	err := retryWithBackoff(ctx, func() error {
		list := &corev1.PersistentVolumeList{}
		if err := h.List(ctx, list); err != nil {
			return err //nolint:wrapcheck
		}
		pvList = list
		return nil
	})
	if err != nil {
		return nil, err //nolint:wrapcheck
	}
	return pvList, nil
}
