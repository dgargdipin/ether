# shellcheck shell=bash
# Sourced by the lab scripts. Prints one setting from the environment, or from
# the untracked scripts/lab/lab.env, and fails when neither has it.
lab_setting() {
  local name="$1" file value
  file="$(dirname "${BASH_SOURCE[0]}")/lab.env"
  value="${!name:-}"
  if [[ -z "$value" && -f "$file" ]]; then
    value="$(sed -n "s/^${name}=//p" "$file" | tail -n 1)"
  fi
  [[ -n "$value" ]] || {
    echo "set $name in the environment or in scripts/lab/lab.env" >&2
    return 1
  }
  printf '%s\n' "$value"
}
