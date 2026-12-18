#!/bin/bash
#
# bundle-run.sh installs the operator bundle using operator-sdk and works around
# an operator-sdk/OLM issue on IPv6 clusters where CatalogSource.spec.address
# may be rendered without brackets (e.g. "fd00::1:50051" instead of "[fd00::1]:50051"),
# which causes OLM resolution errors.
#
# Usage (typically via make):
#   OPERATOR_SDK=/path/to/operator-sdk BUNDLE_IMG=quay.io/... \
#     bash hack/bundle-run.sh
#
# Optional env vars:
#   INSTALL_MODE: ownnamespace (default) or allnamespaces
#   LCA_NAMESPACE: default install namespace (default: openshift-lifecycle-agent)
#   BUNDLE_NAMESPACE: override install namespace
#   OPERATORGROUP_NAME: OperatorGroup name for allnamespaces (default: global-operators)
#   OPERATOR_SDK: path to operator-sdk (default: <repo>/bin/operator-sdk)
#   BUNDLE_RUN_TIMEOUT: how long to wait for the CSV to install (default: 15m)
#   BUNDLE_RUN_RETRY_TIMEOUT_SECONDS: how long to keep retrying, 0 for one attempt (default: 900)
#   BUNDLE_RUN_RETRY_DELAY_SECONDS: pause between a failed attempt and the next one (default: 120)
#   CATALOGSOURCE_NAME: CatalogSource name created by operator-sdk (default: lifecycle-agent-catalog)
#   PATCH_TIMEOUT_SECONDS: how long to wait for CatalogSource/address to appear (default: 120)
#   BUNDLE_CLEAN_BEFORE_INSTALL: run hack/bundle-clean.sh first if true (default: false)

set -euo pipefail
if [[ "${TRACE:-0}" == "1" ]]; then
    set -x
fi

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PROJECT_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"

: "${INSTALL_MODE:=ownnamespace}"
: "${LCA_NAMESPACE:=openshift-lifecycle-agent}"
: "${OPERATORGROUP_NAME:=global-operators}"
: "${BUNDLE_RUN_TIMEOUT:=15m}"
: "${BUNDLE_RUN_RETRY_TIMEOUT_SECONDS:=900}"
: "${BUNDLE_RUN_RETRY_DELAY_SECONDS:=120}"
: "${CATALOGSOURCE_NAME:=lifecycle-agent-catalog}"
: "${PATCH_TIMEOUT_SECONDS:=120}"
: "${BUNDLE_CLEAN_BEFORE_INSTALL:=false}"
: "${OPERATOR_SDK:=${PROJECT_DIR}/bin/operator-sdk}"

case "${INSTALL_MODE}" in
    ownnamespace)
        OLM_INSTALL_MODE="OwnNamespace"
        ;;
    allnamespaces)
        OLM_INSTALL_MODE="AllNamespaces"
        ;;
    *)
        echo "ERROR: INSTALL_MODE must be 'ownnamespace' or 'allnamespaces', got: ${INSTALL_MODE}"
        exit 2
        ;;
esac

BUNDLE_NAMESPACE="${BUNDLE_NAMESPACE:-${LCA_NAMESPACE}}"

if [[ ! -x "${OPERATOR_SDK}" ]]; then
    echo "ERROR: OPERATOR_SDK is not executable: ${OPERATOR_SDK}"
    exit 2
fi

if [[ -z "${BUNDLE_IMG:-}" ]]; then
    echo "ERROR: BUNDLE_IMG is not set"
    exit 2
fi

if [[ ! "${PATCH_TIMEOUT_SECONDS}" =~ ^[1-9][0-9]*$ ]]; then
    echo "ERROR: PATCH_TIMEOUT_SECONDS must be a positive integer, got: ${PATCH_TIMEOUT_SECONDS}"
    exit 2
fi
for var in BUNDLE_RUN_RETRY_TIMEOUT_SECONDS BUNDLE_RUN_RETRY_DELAY_SECONDS; do
    if [[ ! "${!var}" =~ ^(0|[1-9][0-9]*)$ ]]; then
        echo "ERROR: ${var} must be a non-negative integer without leading zeros, got: ${!var}"
        exit 2
    fi
done

# True while there is still time to retry something that started at $1.
can_retry() {
    [[ $((SECONDS - $1)) -lt "${BUNDLE_RUN_RETRY_TIMEOUT_SECONDS}" ]]
}

# Remove an earlier install or a failed attempt.
clean_bundle() {
    INSTALL_MODE="${INSTALL_MODE}" \
        LCA_NAMESPACE="${LCA_NAMESPACE}" \
        CATALOGSOURCE_NAME="${CATALOGSOURCE_NAME}" \
        OPERATOR_SDK="${OPERATOR_SDK}" \
        BUNDLE_NAMESPACE="${BUNDLE_NAMESPACE}" \
        bash "${SCRIPT_DIR}/bundle-clean.sh"
}

# Returns 0 if lifecycle-agent is installed, 1 if it is not, and 2 if the
# cluster could not be asked. A failed lookup is never read as "not installed".
install_exists() {
    local catsrc subs

    catsrc="$(oc get "catalogsource/${CATALOGSOURCE_NAME}" -n "${BUNDLE_NAMESPACE}" --ignore-not-found -o name)" || return 2
    if [[ -n "${catsrc}" ]]; then
        return 0
    fi
    # Cleanup matches on the package as well as the name, so look at both.
    subs="$(oc get subscription -n "${BUNDLE_NAMESPACE}" \
        -o jsonpath='{range .items[*]}{.metadata.name}{" "}{.spec.name}{"\n"}{end}')" || return 2
    grep -q lifecycle-agent <<<"${subs}"
}

if [[ "${BUNDLE_CLEAN_BEFORE_INSTALL}" == "true" ]]; then
    clean_bundle
else
    # A retry would clean up an existing install, so go on only once the
    # cluster has answered that there is none.
    start="${SECONDS}"
    while true; do
        rc=0
        install_exists || rc=$?
        if [[ "${rc}" == "0" ]]; then
            echo "ERROR: found lifecycle-agent resources in ${BUNDLE_NAMESPACE}, from an earlier install or a failed run. Use 'make bundle-reinstall' to replace them."
            exit 1
        elif [[ "${rc}" == "1" ]]; then
            break
        fi
        if ! can_retry "${start}"; then
            echo "ERROR: could not check whether lifecycle-agent is installed in ${BUNDLE_NAMESPACE}"
            exit 1
        fi
        echo "Could not check for an existing install. Trying again in ${BUNDLE_RUN_RETRY_DELAY_SECONDS}s"
        sleep "${BUNDLE_RUN_RETRY_DELAY_SECONDS}"
    done
fi

echo "Installing lifecycle-agent bundle (INSTALL_MODE=${INSTALL_MODE}, olm=${OLM_INSTALL_MODE}, namespace=${BUNDLE_NAMESPACE})"

# One attempt. Called from a condition, where "set -e" is off, so failures return explicitly.
run_bundle() {
    local addr host port newaddr patch sdk_pid

    if ! oc get ns "${BUNDLE_NAMESPACE}" >/dev/null 2>&1; then
        oc create ns "${BUNDLE_NAMESPACE}" || echo "WARNING: could not create namespace ${BUNDLE_NAMESPACE}"
    fi

    "${OPERATOR_SDK}" --security-context-config restricted -n "${BUNDLE_NAMESPACE}" \
        run bundle --timeout="${BUNDLE_RUN_TIMEOUT}" "${BUNDLE_IMG}" --install-mode="${OLM_INSTALL_MODE}" &
    sdk_pid=$!

    for _i in $(seq 1 "${PATCH_TIMEOUT_SECONDS}"); do
        # Nothing left to patch once operator-sdk has exited.
        if ! kill -0 "${sdk_pid}" 2>/dev/null; then
            break
        fi

        if ! oc get "catalogsource/${CATALOGSOURCE_NAME}" -n "${BUNDLE_NAMESPACE}" >/dev/null 2>&1; then
            sleep 1
            continue
        fi

        addr="$(oc get "catalogsource/${CATALOGSOURCE_NAME}" -n "${BUNDLE_NAMESPACE}" -o jsonpath='{.spec.address}' 2>/dev/null || true)"
        if [[ -z "${addr}" ]]; then
            # CatalogSource can exist briefly before spec.address is populated.
            sleep 1
            continue
        fi

        # Already bracketed -> nothing to do.
        case "${addr}" in
            \[*\]*) break ;;
        esac

        # Patch unbracketed IPv6 "host:port" (port must be numeric).
        if [[ "${addr}" =~ ^([0-9A-Fa-f:]+):([0-9]+)$ ]]; then
            host="${BASH_REMATCH[1]}"
            port="${BASH_REMATCH[2]}"
            newaddr="[${host}]:${port}"
            echo "Patching catalogsource/${CATALOGSOURCE_NAME} in ${BUNDLE_NAMESPACE} spec.address: ${addr} -> ${newaddr}"
            patch="$(printf '{"spec":{"address":"%s"}}' "${newaddr}")"
            if ! oc patch "catalogsource/${CATALOGSOURCE_NAME}" -n "${BUNDLE_NAMESPACE}" --type=merge -p "${patch}"; then
                kill "${sdk_pid}" 2>/dev/null || true
                wait "${sdk_pid}" 2>/dev/null || true
                return 1
            fi
        fi
        break
    done

    wait "${sdk_pid}"
}

# A new cluster may not be ready for the bundle yet, so retry.
# Clean up between attempts and keep the namespace.
attempt=1
start="${SECONDS}"
while true; do
    echo "Running the bundle (attempt ${attempt})"
    if run_bundle; then
        break
    fi
    if ! can_retry "${start}"; then
        # No cleanup here, so the gather steps can still see the failed install.
        echo "ERROR: operator-sdk run bundle failed after ${attempt} attempt(s) in $((SECONDS - start))s"
        exit 1
    fi
    echo "Attempt ${attempt} failed. Cleaning up and trying again in ${BUNDLE_RUN_RETRY_DELAY_SECONDS}s"
    BUNDLE_CLEAN_KEEP_NAMESPACE=true clean_bundle || echo "WARNING: cleanup after the failed attempt did not finish"
    sleep "${BUNDLE_RUN_RETRY_DELAY_SECONDS}"
    attempt=$((attempt + 1))
done
