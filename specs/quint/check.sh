#!/usr/bin/env bash
# Runs the model checker on each model and compares the result with the
# expected result. Needs Node.js and Java 21 or later. The first run
# downloads Quint and the Apalache distribution (it contains TLC).
#
#   ./check.sh             all models
#   ./check.sh matchmaker  the models whose module name contains "matchmaker"
set -u
cd "$(dirname "$0")" || exit 1

QUINT="${QUINT:-npx --yes @informalsystems/quint@0.35.0}"
FILTER="${1:-}"

# file | module | expected result | invariants
# "ok": the invariants hold in every reachable state of the model.
# "violation": the checker must find a counterexample. These lines record the
# open findings of README.md and the design decisions that it lists.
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
player_sessions.qnt|player_sessions_current|ok|revokeAllEndsOlderSessions oneUsableSessionPerFamily
player_sessions.qnt|player_sessions_current|violation|revokeAllEndsOlderAccessTokens
player_sessions.qnt|player_sessions_current|violation|logoutEndsFamily
player_sessions.qnt|player_sessions_fixed|ok|revokeAllEndsOlderSessions oneUsableSessionPerFamily revokeAllEndsOlderAccessTokens logoutEndsFamily
matchmaker.qnt|matchmaker_current|ok|matchedTicketsHaveServer matchesAreWhole noOrphanServer attemptsBounded
matchmaker.qnt|matchmaker_current|violation|neverMatches
matchmaker.qnt|matchmaker_ambiguous|violation|matchedTicketsHaveServer
matchmaker.qnt|matchmaker_fixed|ok|matchedTicketsHaveServer matchesAreWhole noOrphanServer attemptsBounded
'

failed=0
while IFS='|' read -r file module want invariants; do
  if [ -z "$file" ]; then continue; fi
  case "$module" in *"$FILTER"*) ;; *) continue ;; esac
  # shellcheck disable=SC2086 # QUINT and invariants hold more than one word.
  output="$($QUINT verify "$file" --main="$module" --backend=tlc --invariants $invariants 2>&1)"
  case "$output" in
    *"[ok]"*) got=ok ;;
    *"[violation]"*) got=violation ;;
    *) got=error ;;
  esac
  if [ "$got" = "$want" ]; then
    echo "pass  $module: $invariants ($got)"
    continue
  fi
  failed=1
  echo "FAIL  $module: $invariants (expected $want, got $got)"
  echo "$output" | tail -n 40
done <<CHECKS_END
$CHECKS
CHECKS_END

exit "$failed"
