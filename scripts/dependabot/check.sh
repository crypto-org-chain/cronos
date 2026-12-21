#!/usr/bin/env bash
# Checks that decide whether a Dependabot PR may merge without human review.
# Each check exits 0 only when the PR may auto-merge, so any error holds it; staged-files only
# formats data for go-files.
set -euo pipefail

# Modules that shape no consensus input: not state machine or EVM code, or node config (cobra,
# pflag and cast read halt and upgrade-skip settings). Any other module can reach consensus, even
# indirectly, so it waits for a human. Each one still compiles into the binary.
AUTO_MERGE_MODULES=(
  github.com/gorilla/mux
  github.com/grpc-ecosystem/grpc-gateway
  github.com/stretchr/testify
)

# Checks that must pass on the PR head before an update is approved, as APP_SLUG/CHECK_NAME.
SCAN_CHECKS=(
  "github-actions/dependency-review"
  "socket-security/Socket Security: Pull Request Alerts"
)

usage() {
  cat >&2 <<'EOF'
usage: check.sh module NAME
       check.sh staged-files < GIT_DIFF_RAW_Z
       check.sh go-mod-scope NAME OLD_GO_MOD NEW_GO_MOD
       check.sh go-files EXPECTED_JSON < COMPARE_JSON
       check.sh required-checks < BRANCH_CHECKS_JSON
       check.sh scans < CHECK_RUNS_PAGES
EOF
  exit 2
}

# NAME is exactly one module that may auto-merge.
module() {
  local allowed
  for allowed in "${AUTO_MERGE_MODULES[@]}"; do
    [ "$1" = "$allowed" ] && return
  done
  echo "$1 needs human review" >&2
  return 1
}

# Maps each path in `git diff --cached --raw -z --no-renames --no-abbrev` (stdin) to its new blob,
# "" when deleted.
staged-files() {
  jq -Rsc 'split("\u0000") | .[:-1] | [range(0; length; 2) as $i |
    {key: .[$i + 1], value: (.[$i] | split(" ")[3] | if test("^0+$") then "" else . end)}] | from_entries'
}

# The new go.mod raises NAME to a later patch of the same minor version and changes nothing else.
go-mod-scope() {
  local old new
  old=$(go mod edit -json "$2")
  new=$(go mod edit -json "$3")
  # Through stdin, not argv, which caps one argument at 128 KiB.
  printf '%s\n%s\n' "$old" "$new" | jq -es --arg name "$1" '
    def others: del(.Require[]? | select(.Path == $name));
    def version: [.Require[]? | select(.Path == $name) | .Version] |
      if length == 1 then .[0] else error("\($name) is not required once") end |
      capture("^v(?<major>[0-9]+)[.](?<minor>[0-9]+)[.](?<patch>[0-9]+)$") | map_values(tonumber);
    (.[0] | others) == (.[1] | others) and
    ((.[0] | version) as $old | (.[1] | version) as $new |
      $old.major == $new.major and $old.minor == $new.minor and $new.patch > $old.patch)' > /dev/null || {
    echo "$3 is not a patch bump of $1 alone" >&2
    return 1
  }
}

# Every file in the compare result (stdin) has the blob update-all built ("" when it deleted it).
# EXPECTED_JSON maps each path to that blob.
go-files() {
  local unexpected
  unexpected=$(jq -r --argjson want "$1" '.files[] |
    select(.previous_filename != null or
      $want[.filename] != (if .status == "removed" then "" else .sha end)) | .filename')
  if [ -n "$unexpected" ]; then
    echo "files update-all did not build: $unexpected" >&2
    return 1
  fi
}

# The base branch requires at least one status check, through a ruleset or classic protection;
# without one, arming auto-merge merges at once, before CI has run. Stdin is {rules, protection}:
# GET /repos/{repo}/rules/branches/{branch} and .protection of GET /repos/{repo}/branches/{branch}.
required-checks() {
  jq -e 'any(.rules[]?; .type == "required_status_checks" and
    (.parameters.required_status_checks | length) > 0) or
    (.protection.required_status_checks.contexts | length) > 0' > /dev/null || {
    echo "the base branch requires no status checks" >&2
    return 1
  }
}

# Every SCAN_CHECKS check in the check-runs pages (stdin) succeeded. Exits 75 (EX_TEMPFAIL), meaning
# retry later, while any is missing or running and none has failed.
scans() {
  local result
  result=$(jq -rs 'if length == 0 then error("no check-runs pages") else . end |
    [.[].check_runs[]] as $runs | $ARGS.positional[] |
    index("/") as $i | .[:$i] as $app | .[$i + 1:] as $name |
    [$runs[] | select(.app.slug == $app and .name == $name)] as $got |
    if any($got[]; .status == "completed" and .conclusion != "success") then "failed: \($name)"
    elif ($got | length) == 0 or any($got[]; .status != "completed") then "pending: \($name)"
    else empty end' --args "${SCAN_CHECKS[@]}")
  [ -z "$result" ] && return
  echo "$result" >&2
  if grep -q '^failed' <<< "$result"; then
    return 1
  fi
  return 75
}

case "${1:-}" in
  module) [ $# = 2 ] || usage ;;
  staged-files) [ $# = 1 ] || usage ;;
  go-mod-scope) [ $# = 4 ] || usage ;;
  go-files) [ $# = 2 ] || usage ;;
  required-checks) [ $# = 1 ] || usage ;;
  scans) [ $# = 1 ] || usage ;;
  *) usage ;;
esac
"$@"
