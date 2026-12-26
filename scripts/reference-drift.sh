#!/usr/bin/env bash
# Explicit reference recording; default check mode has no network operations.
set -euo pipefail
mode=${1:-check}
protocol=${2:?usage: reference-drift.sh check|record jellyfin|emby|silo CANDIDATE_DIR}
candidate=${3:?candidate directory required}
case "$protocol" in jellyfin|emby|silo) ;; *) echo 'unsupported protocol' >&2; exit 2;; esac
bin=${CONFORMDIFF:-conformdiff}
case "$mode" in
  check)
    exec "$bin" drift -protocol "$protocol" -fixtures "testdata/conform/$protocol" -candidate "$candidate"
    ;;
  record)
    # The caller supplies the reference address.
    [[ ${CONFORM_ALLOW_RECORD:-0} == 1 ]] || { echo 'record requires CONFORM_ALLOW_RECORD=1' >&2; exit 2; }
    : "${CONFORM_REFERENCE_URL:?reference URL required}"
    [[ ! -e "$candidate" ]] || { echo 'candidate directory must not exist; preserve previous recordings' >&2; exit 2; }
    mkdir -p "$candidate"
    # Credentials are read by conformdiff from the environment, not argv.
    # CONFORM_REFERENCE_VARS is an optional JSON file path; its contents are not printed.
    record_args=(-protocol "$protocol" -reference "$CONFORM_REFERENCE_URL" -out "$candidate" -format json)
    if [[ -n "${CONFORM_REFERENCE_VARS:-}" ]]; then
      [[ -f "$CONFORM_REFERENCE_VARS" ]] || { echo 'CONFORM_REFERENCE_VARS is not a file' >&2; exit 2; }
      record_args+=(-reference-vars "$CONFORM_REFERENCE_VARS")
    fi
    "$bin" record "${record_args[@]}" > "$candidate/record-report.json"
    "$bin" drift -protocol "$protocol" -fixtures "testdata/conform/$protocol" -candidate "$candidate" > "$candidate/drift-report.json"
    ;;
  *) echo 'mode must be check or record' >&2; exit 2;;
esac
