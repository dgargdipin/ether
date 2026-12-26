#!/usr/bin/env bash
# Source this file for a step with several independent checks, or run it
# directly with "run" for a single check and "summary" at the end of the job.

# Git Bash accepts the runner's native Windows path after slash normalization.
ci_report="${RUNNER_TEMP//\\/\/}/ci-check-failures.txt"
ci_checks_failed=0

run_ci_check() {
    local output command exit_code
    local -a pipeline_status
    output=$(mktemp "${ci_report%/*}/ci-check.XXXXXX") || return 1
    printf -v command '%q ' "$@"
    printf 'Running %s\n' "${command% }"

    # Keep live output and save both statuses before running another command.
    # The conditional lets later checks run under GitHub Actions' bash -e.
    if "$@" 2>&1 | tee "$output"; then
        rm -f "$output"
        return
    else
        pipeline_status=("${PIPESTATUS[@]}")
    fi

    ci_checks_failed=1
    exit_code=${pipeline_status[0]}
    if (( pipeline_status[1] != 0 )); then
        printf 'Could not capture all output from %s (tee exit %s)\n' "${command% }" "${pipeline_status[1]}" | tee -a "$ci_report"
    fi
    {
        printf 'Failed (exit %s): %s\n' "$exit_code" "${command% }"
        # Include Go package failures and panic headers even when the binary
        # exits before printing a --- FAIL line. Test reporters also indent
        # failed subtests and may color their output.
        awk '{
            gsub(/\033\[[0-9;]*m/, "")
            sub(/\r$/, "")
            if (/^[[:blank:]]*--- FAIL([ :]|$)/ ||
                /^FAIL[[:blank:]]/ || /^panic:/ ||
                /^[[:blank:]]+(Test|Fuzz|Example)[^[:space:]]* \([0-9]/ ||
                /^(FAIL|ERROR): / || /^not ok [0-9]+ - / ||
                /^[[:blank:]]*(FAIL|✖) +[^[:blank:]]/) {
                print "  " $0
            }
        }' "$output"
    } | tee -a "$ci_report"
    rm -f "$output"
}

finish_ci_checks() {
    return "$ci_checks_failed"
}

publish_ci_summary() {
    local work_path=${ETHER_TEST_WORK_REPORT_DIR:-}
    local file
    local -a work_reports
    {
        printf '### Test failure summary\n\n'
        if [[ -s "$ci_report" ]]; then
            # Indent captured lines as Markdown code, including test names
            # that contain Markdown syntax.
            sed 's/^/    /' "$ci_report"
        else
            printf 'No test command failures were recorded.\n'
        fi
        if [[ -n "$work_path" ]]; then
            # Git Bash needs slash-normalized paths from the runner.
            work_path=${work_path//\\/\/}
            work_reports=("$work_path"/work-*.txt)
            if [[ -f "${work_reports[0]}" ]]; then
                printf '\n### Report-only database work budgets\n\n'
                printf '%d findings. The work-budget artifact contains the full details.\n\n' "${#work_reports[@]}"
                for file in "${work_reports[@]:0:20}"; do
                    sed -n '1,6s/^/    /p' "$file"
                done
            fi
        fi
    } | tee -a "$GITHUB_STEP_SUMMARY"
}

if [[ ${BASH_SOURCE[0]} == "$0" ]]; then
    set -eo pipefail
    case "${1:-}" in
        run)
            shift
            run_ci_check "$@"
            finish_ci_checks
            ;;
        summary)
            publish_ci_summary
            ;;
        *)
            printf 'Usage: %s run command [args...] | summary\n' "$0" >&2
            exit 2
            ;;
    esac
fi
