#!/usr/bin/env bash
set -euo pipefail

check="$(cd "$(dirname "$0")" && pwd)/check.sh"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
failed=0

# expect NAME pass|hold|pending|usage STDIN ARGS...
expect() {
  local name=$1 want=$2 stdin=$3 got=0 result
  shift 3
  "$check" "$@" <<< "$stdin" > /dev/null 2>&1 || got=$?
  case $got in
    0) result=pass ;;
    2) result=usage ;;
    75) result=pending ;;
    *) result=hold ;;
  esac
  if [ "$result" = "$want" ]; then
    echo "ok   $name"
  else
    echo "FAIL $name: got $result (exit $got), want $want"
    failed=1
  fi
}

gomod() {
  local file=$tmp/$1
  printf "module example.com/app\n\ngo %s\n\nrequire (\n" "$2" > "$file"
  printf "\t%s\n" "${@:3}" >> "$file"
  echo ")" >> "$file"
}

gomod base.mod 1.26.11 "github.com/stretchr/testify v1.12.1" "google.golang.org/grpc v1.86.0" "golang.org/x/net v0.40.0 // indirect"
gomod named.mod 1.26.11 "github.com/stretchr/testify v1.12.2" "google.golang.org/grpc v1.86.0" "golang.org/x/net v0.40.0 // indirect"
gomod transitive.mod 1.26.11 "github.com/stretchr/testify v1.12.2" "google.golang.org/grpc v1.86.0" "golang.org/x/net v0.41.0 // indirect"
gomod added.mod 1.26.11 "github.com/stretchr/testify v1.12.2" "google.golang.org/grpc v1.86.0" "golang.org/x/net v0.40.0 // indirect" "golang.org/x/sys v0.30.0 // indirect"
gomod go-bump.mod 1.27 "github.com/stretchr/testify v1.12.2" "google.golang.org/grpc v1.86.0" "golang.org/x/net v0.40.0 // indirect"
gomod downgrade.mod 1.26.11 "github.com/stretchr/testify v1.12.0" "google.golang.org/grpc v1.86.0" "golang.org/x/net v0.40.0 // indirect"
gomod minor.mod 1.26.11 "github.com/stretchr/testify v1.13.2" "google.golang.org/grpc v1.86.0" "golang.org/x/net v0.40.0 // indirect"
gomod pseudo.mod 1.26.11 "github.com/stretchr/testify v1.12.2-0.20260101000000-abcdefabcdef" "google.golang.org/grpc v1.86.0" "golang.org/x/net v0.40.0 // indirect"
gomod v0.mod 1.26.11 "github.com/stretchr/testify v0.12.1" "google.golang.org/grpc v1.86.0" "golang.org/x/net v0.40.0 // indirect"
gomod twice.mod 1.26.11 "github.com/stretchr/testify v1.12.2" "github.com/stretchr/testify v1.12.2" "google.golang.org/grpc v1.86.0" "golang.org/x/net v0.40.0 // indirect"
cp "$tmp/named.mod" "$tmp/replace.mod"
echo 'replace github.com/evmos/ethermint => github.com/crypto-org-chain/ethermint v0.24.1' >> "$tmp/replace.mod"

built='{"go.mod":"aaa","go.sum":"bbb","gone.txt":""}'

expect "module: allowed module auto-merges" pass "" module github.com/gorilla/mux
expect "module: node config parser needs review" hold "" module github.com/spf13/cast
expect "module: node flag parser needs review" hold "" module github.com/spf13/cobra
expect "module: tx validation needs review" hold "" module filippo.io/age
expect "module: cosmos sdk module needs review" hold "" module cosmossdk.io/math
expect "module: evm module needs review" hold "" module github.com/ethereum/go-ethereum
expect "module: metrics module in keepers needs review" hold "" module github.com/hashicorp/go-metrics
expect "module: mempool hash needs review" hold "" module github.com/cespare/xxhash/v2
expect "module: prefix of an allowed module needs review" hold "" module github.com/gorilla/mux/v2
expect "module: several modules need review" hold "" module "github.com/gorilla/mux, github.com/stretchr/testify"

repo=$tmp/repo
git init -q "$repo"
printf 'a\n' > "$repo/keep"
printf 'b\n' > "$repo/gone"
git -C "$repo" add .
git -C "$repo" -c user.name=t -c user.email=t@t -c commit.gpgsign=false commit -qm base
printf 'c\n' > "$repo/keep"
printf 'd\n' > "$repo/with space"
rm "$repo/gone"
git -C "$repo" add -A
want=$(jq -nc --arg keep "$(git -C "$repo" rev-parse :keep)" --arg new "$(git -C "$repo" rev-parse ":with space")" \
  '{gone: "", keep: $keep, "with space": $new}')
got=$(git -C "$repo" diff --cached --raw -z --no-renames --no-abbrev | "$check" staged-files | jq -cS .)
if [ "$got" = "$(jq -cS . <<< "$want")" ]; then
  echo "ok   staged-files: added, modified and deleted paths"
else
  echo "FAIL staged-files: got $got, want $want"
  failed=1
fi
got=$("$check" staged-files < /dev/null)
if [ "$got" = "{}" ]; then
  echo "ok   staged-files: nothing staged"
else
  echo "FAIL staged-files: nothing staged gave $got"
  failed=1
fi

expect "go-mod-scope: patch bump of the named module" pass "" go-mod-scope github.com/stretchr/testify "$tmp/base.mod" "$tmp/named.mod"
expect "go-mod-scope: named module unchanged" hold "" go-mod-scope github.com/stretchr/testify "$tmp/base.mod" "$tmp/base.mod"
expect "go-mod-scope: downgrade" hold "" go-mod-scope github.com/stretchr/testify "$tmp/base.mod" "$tmp/downgrade.mod"
expect "go-mod-scope: minor bump" hold "" go-mod-scope github.com/stretchr/testify "$tmp/base.mod" "$tmp/minor.mod"
expect "go-mod-scope: major bump" hold "" go-mod-scope github.com/stretchr/testify "$tmp/v0.mod" "$tmp/named.mod"
expect "go-mod-scope: module required twice" hold "" go-mod-scope github.com/stretchr/testify "$tmp/base.mod" "$tmp/twice.mod"
expect "go-mod-scope: pseudo-version" hold "" go-mod-scope github.com/stretchr/testify "$tmp/base.mod" "$tmp/pseudo.mod"
expect "go-mod-scope: module not required" hold "" go-mod-scope github.com/gorilla/mux "$tmp/base.mod" "$tmp/base.mod"
expect "go-mod-scope: transitive bump" hold "" go-mod-scope github.com/stretchr/testify "$tmp/base.mod" "$tmp/transitive.mod"
expect "go-mod-scope: new requirement" hold "" go-mod-scope github.com/stretchr/testify "$tmp/base.mod" "$tmp/added.mod"
expect "go-mod-scope: go directive bump" hold "" go-mod-scope github.com/stretchr/testify "$tmp/base.mod" "$tmp/go-bump.mod"
expect "go-mod-scope: ethermint replace bump" hold "" go-mod-scope github.com/stretchr/testify "$tmp/base.mod" "$tmp/replace.mod"
expect "go-mod-scope: unreadable go.mod" hold "" go-mod-scope github.com/stretchr/testify "$tmp/base.mod" "$tmp/missing.mod"

expect "go-files: built blobs" pass '{"files":[{"filename":"go.mod","status":"modified","sha":"aaa"},{"filename":"gone.txt","status":"removed","sha":"old"}]}' go-files "$built"
expect "go-files: different blob" hold '{"files":[{"filename":"go.mod","status":"modified","sha":"evil"}]}' go-files "$built"
expect "go-files: extra file" hold '{"files":[{"filename":"main.go","status":"modified","sha":"ccc"}]}' go-files "$built"
expect "go-files: file kept that update-all deleted" hold '{"files":[{"filename":"gone.txt","status":"modified","sha":"old"}]}' go-files "$built"
expect "go-files: rename" hold '{"files":[{"filename":"go.mod","previous_filename":"x.mod","status":"renamed","sha":"aaa"}]}' go-files "$built"
expect "go-files: malformed compare" hold 'not json' go-files "$built"

no_classic='"protection":{"required_status_checks":{"contexts":[]}}'
expect "required-checks: a ruleset check" pass '{"rules":[{"type":"pull_request"},{"type":"required_status_checks","parameters":{"required_status_checks":[{"context":"build"}]}}],'"$no_classic"'}' required-checks
expect "required-checks: a classic protection check" pass '{"rules":[],"protection":{"required_status_checks":{"contexts":["build"]}}}' required-checks
expect "required-checks: no status check rule" hold '{"rules":[{"type":"pull_request"},{"type":"required_signatures"}],'"$no_classic"'}' required-checks
expect "required-checks: empty status check rule" hold '{"rules":[{"type":"required_status_checks","parameters":{"required_status_checks":[]}}],'"$no_classic"'}' required-checks
expect "required-checks: unprotected branch" hold '{"rules":[],"protection":{"enabled":false}}' required-checks
expect "required-checks: malformed input" hold 'not json' required-checks

review_ok='{"app":{"slug":"github-actions"},"name":"dependency-review","status":"completed","conclusion":"success"}'
socket_ok='{"app":{"slug":"socket-security"},"name":"Socket Security: Pull Request Alerts","status":"completed","conclusion":"success"}'
socket_running='{"app":{"slug":"socket-security"},"name":"Socket Security: Pull Request Alerts","status":"in_progress","conclusion":null}'
socket_alerts='{"app":{"slug":"socket-security"},"name":"Socket Security: Pull Request Alerts","status":"completed","conclusion":"failure"}'
review_spoofed='{"app":{"slug":"other-app"},"name":"dependency-review","status":"completed","conclusion":"success"}'
review_neutral='{"app":{"slug":"github-actions"},"name":"dependency-review","status":"completed","conclusion":"neutral"}'
build_ok='{"app":{"slug":"github-actions"},"name":"build","status":"completed","conclusion":"success"}'
socket_report='{"app":{"slug":"socket-security"},"name":"Socket Security: Project Report","status":"completed","conclusion":"success"}'
expect "scans: both passed" pass "{\"check_runs\":[$review_ok]} {\"check_runs\":[$socket_ok]}" scans
expect "scans: one still running" pending "{\"check_runs\":[$review_ok,$socket_running]}" scans
expect "scans: one not started" pending "{\"check_runs\":[$review_ok]}" scans
expect "scans: no check runs" pending '{"check_runs":[]}' scans
expect "scans: empty response" hold "" scans
expect "scans: alerts" hold "{\"check_runs\":[$review_ok,$socket_alerts]}" scans
expect "scans: failure while another runs" hold "{\"check_runs\":[$review_neutral,$socket_running]}" scans
expect "scans: other checks from the same apps" pending "{\"check_runs\":[$build_ok,$socket_report]}" scans
expect "scans: later check failed while earlier missing" hold "{\"check_runs\":[$socket_alerts]}" scans
expect "scans: same name from another app" pending "{\"check_runs\":[$review_spoofed,$socket_ok]}" scans
expect "scans: one of two runs failed" hold "{\"check_runs\":[$review_ok,$socket_ok,$socket_alerts]}" scans
expect "scans: malformed check runs" hold "not json" scans
expect "scans: extra argument" usage "" scans x

expect "unknown subcommand" usage "" usage
expect "missing argument" usage "" go-files

exit "$failed"
