#!/usr/bin/env bash
# Runs the model checker on each model and compares the result with the
# expected result. Needs Node.js and Java 21 or later. The first run
# downloads Quint and the Apalache distribution (it contains TLC).
#
#   ./check.sh             all models
#   ./check.sh matchmaker  the models whose module name contains "matchmaker"
#
# JOBS (default 4) is the number of checks that run at the same time.
# tlc.json gives each check a heap of 2 GB and 2 worker threads, so that the
# checks fit in 8 cores and 10 GB.
set -u
cd "$(dirname "$0")" || exit 1

export QUINT="${QUINT:-npx --yes @informalsystems/quint@0.35.0}"
FILTER="${1:-}"
JOBS="${JOBS:-4}"

# file | module | expected result | invariants
# "ok": the invariants hold in every reachable state of the model.
# "violation": the checker must find a counterexample. These lines record the
# open findings of README.md, the design decisions that it lists, the gaps
# that the code had before a fix, and the states that a model must reach.
# template.qnt is the example of WORKFLOW.md, not a model of the server.
CHECKS='
template.qnt|template_current|ok|storeUnderLimit
template.qnt|template_current|violation|storeMatchesWorkerAfterGoodCall
template.qnt|template_fixed|ok|storeUnderLimit storeMatchesWorkerAfterGoodCall
connection_cap.qnt|connection_cap_current|ok|noFaultNoOverAdmission emergencyBounded
connection_cap.qnt|connection_cap_current|violation|leaseCoversLocalGrant
connection_cap.qnt|connection_cap_current|violation|storeKnowsHoldersAfterHeal
connection_cap.qnt|connection_cap_fixed|ok|leaseCoversLocalGrant storeKnowsHoldersAfterHeal noFaultNoOverAdmission emergencyBounded
player_sessions.qnt|player_sessions_no_generation|violation|revokeAllEndsOlderSessions
player_sessions.qnt|player_sessions_logout_before|violation|logoutEndsFamily
player_sessions.qnt|player_sessions_current|ok|revokeAllEndsOlderSessions oneUsableSessionPerFamily logoutEndsFamily
player_sessions.qnt|player_sessions_current|violation|revokeAllEndsOlderAccessTokens
player_sessions.qnt|player_sessions_fixed|ok|revokeAllEndsOlderSessions oneUsableSessionPerFamily revokeAllEndsOlderAccessTokens logoutEndsFamily
matchmaker.qnt|matchmaker_current|ok|matchedTicketsHaveServer matchesAreWhole noOrphanServer attemptsBounded
matchmaker.qnt|matchmaker_current|violation|neverMatches
matchmaker.qnt|matchmaker_ambiguous|violation|matchedTicketsHaveServer
matchmaker.qnt|matchmaker_fixed|ok|matchedTicketsHaveServer matchesAreWhole noOrphanServer attemptsBounded
credential_budget.qnt|credential_budget_open_tickets|ok|gatedLookupsInBudget
credential_budget.qnt|credential_budget_open_tickets|violation|lookupsInBudget
credential_budget.qnt|credential_budget_serial|ok|lookupsInBudget validKeyNotRefused tokensInRange
credential_budget.qnt|credential_budget_serial|violation|noValidKeyAdmitted
credential_budget.qnt|credential_budget_serial|violation|noUnknownRefused
credential_budget.qnt|credential_budget_serial_fault|ok|validKeyNotRefused tokensInRange lookupsInFlightBoundAlways
credential_budget.qnt|credential_budget_serial_fault|violation|lookupsInBudget
credential_budget.qnt|credential_budget_at_budget|ok|validKeyNotRefused lookupsInFlightBound neverFreeLookups tokensInRange
credential_budget.qnt|credential_budget_at_budget|violation|lookupsInBudget
credential_budget.qnt|credential_budget_at_budget|violation|lookupLimitNotReached
credential_budget.qnt|credential_budget_current|ok|lookupsInFlightBound tokensInRange
credential_budget.qnt|credential_budget_current|violation|lookupsInBudget
credential_budget.qnt|credential_budget_current|violation|inFlightBoundNotReached
credential_budget.qnt|credential_budget_current|violation|lookupsInFlightBoundAlways
credential_budget.qnt|credential_budget_current|violation|neverFreeLookups
credential_budget.qnt|credential_budget_current|violation|validKeyNotRefused
'

# Checks one line of CHECKS that has its number in front. Each check starts
# its own Apalache server, and the number gives the port of that server.
check_line() {
  local number file module want invariants output got
  if [ -z "$1" ]; then return 0; fi
  IFS='|' read -r number file module want invariants <<< "$1"
  # shellcheck disable=SC2086 # QUINT and invariants hold more than one word.
  output="$($QUINT verify "$file" --main="$module" --backend=tlc --tlc-config=tlc.json \
    --server-endpoint="localhost:$((8822 + number))" --invariants $invariants 2>&1)"
  case "$output" in
    *"[ok]"*) got=ok ;;
    *"[violation]"*) got=violation ;;
    *) got=error ;;
  esac
  if [ "$got" = "$want" ]; then
    echo "pass  $module: $invariants ($got)"
    return 0
  fi
  output="$(tail -n 40 <<< "$output")"
  echo "FAIL  $module: $invariants (expected $want, got $got)"$'\n'"$output"
  return 1
}
export -f check_line

lines="$(awk -F'|' -v filter="$FILTER" 'NF && index($2, filter) { print ++n "|" $0 }' <<< "$CHECKS")"
if [ -z "$lines" ]; then
  echo "no module name contains \"$FILTER\""
  exit 1
fi

failed=0
# The first check runs alone, because the first run downloads the tools.
check_line "$(head -n 1 <<< "$lines")" || failed=1
tail -n +2 <<< "$lines" | tr '\n' '\0' |
  xargs -0 -n 1 -P "$JOBS" bash -c 'check_line "${1:-}"' _ || failed=1

exit "$failed"
