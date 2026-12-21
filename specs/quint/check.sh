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
player_sessions.qnt|player_sessions_password_change_before|violation|revokeAllEndsOlderAccessTokens
player_sessions.qnt|player_sessions_current|ok|revokeAllEndsOlderSessions oneUsableSessionPerFamily revokeAllEndsOlderAccessTokens logoutEndsFamily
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
two_factor_lock.qnt|two_factor_lock_current|ok|lockPeriodKeepsBudget capHasLock ownerAloneGetsThrough
two_factor_lock.qnt|two_factor_lock_current|violation|neverLocks
two_factor_lock.qnt|two_factor_lock_current|violation|ownerNeverPassesAfterLock
two_factor_lock.qnt|two_factor_lock_no_lapse|ok|lockPeriodKeepsBudget capHasLock ownerAloneGetsThrough
two_factor_lock.qnt|two_factor_lock_no_lapse|violation|neverLocks
two_factor_lock.qnt|two_factor_lock_three_requests|ok|lockPeriodKeepsBudget capHasLock
two_factor_lock.qnt|two_factor_lock_replay|ok|lockPeriodKeepsBudget capHasLock ownerAloneGetsThrough releaseKeepsWrongCodes
two_factor_lock.qnt|two_factor_lock_replay_two|violation|releaseKeepsWrongCodes
two_factor_lock.qnt|two_factor_lock_strict|violation|lockPeriodKeepsBudget
two_factor_lock.qnt|two_factor_lock_before|violation|lockPeriodKeepsBudget
two_factor_lock.qnt|two_factor_lock_two_requests_before|ok|worstCaseAtMost
two_factor_lock.qnt|two_factor_lock_two_requests_before|violation|worstCaseNotReached
two_factor_lock.qnt|two_factor_lock_three_requests_before|ok|worstCaseAtMost
two_factor_lock.qnt|two_factor_lock_three_requests_before|violation|worstCaseNotReached
two_factor_lock.qnt|two_factor_lock_replay_before|violation|lockPeriodKeepsBudget
two_factor_setup.qnt|two_factor_setup_current|ok|thiefSeesNoSecret thiefKnowsNoEnabledSecret thiefSeesNoBackupCodes onlyPasswordHolderTurnsOn noPasswordAccountStaysOff thiefNeverTurnsOff ownerKeepsAccess confirmTurnsOnTheCheckedSecret
two_factor_setup.qnt|two_factor_setup_owner_only|ok|thiefSeesNoSecret thiefKnowsNoEnabledSecret thiefSeesNoBackupCodes onlyPasswordHolderTurnsOn noPasswordAccountStaysOff thiefNeverTurnsOff ownerKeepsAccess confirmTurnsOnTheCheckedSecret ownerConfirmEndsOn
two_factor_setup.qnt|two_factor_setup_owner_only|violation|ownerNeverTurnsOn
two_factor_setup.qnt|two_factor_setup_owner_only|violation|ownerNeverTurnsOff
two_factor_setup.qnt|two_factor_setup_no_password|ok|noPasswordAccountStaysOff ownerKeepsAccess confirmTurnsOnTheCheckedSecret ownerConfirmEndsOn
two_factor_setup.qnt|two_factor_setup_no_password|violation|ownerNeverTurnsOn
two_factor_setup.qnt|two_factor_setup_no_password_thief|ok|thiefSeesNoSecret thiefKnowsNoEnabledSecret thiefSeesNoBackupCodes onlyPasswordHolderTurnsOn noPasswordAccountStaysOff thiefNeverTurnsOff ownerKeepsAccess confirmTurnsOnTheCheckedSecret
two_factor_setup.qnt|two_factor_setup_guess|ok|noTurnOnByGuess thiefSeesNoSecret thiefKnowsNoEnabledSecret thiefSeesNoBackupCodes onlyPasswordHolderTurnsOn thiefNeverTurnsOff ownerKeepsAccess confirmTurnsOnTheCheckedSecret
two_factor_setup.qnt|two_factor_setup_before|ok|thiefNeverTurnsOff lostAccessStaysLost
two_factor_setup.qnt|two_factor_setup_before|violation|thiefSeesNoSecret
two_factor_setup.qnt|two_factor_setup_before|violation|thiefKnowsNoEnabledSecret
two_factor_setup.qnt|two_factor_setup_before|violation|thiefSeesNoBackupCodes
two_factor_setup.qnt|two_factor_setup_before|violation|onlyPasswordHolderTurnsOn
two_factor_setup.qnt|two_factor_setup_before|violation|ownerKeepsAccess
two_factor_setup.qnt|two_factor_setup_owner_only_before|violation|confirmTurnsOnTheCheckedSecret
two_factor_setup.qnt|two_factor_setup_no_password_before|violation|noPasswordAccountStaysOff
two_factor_setup.qnt|two_factor_setup_no_password_thief_before|violation|thiefNeverTurnsOff
two_factor_setup.qnt|two_factor_setup_guess_before|violation|noTurnOnByGuess
email_code_attempts.qnt|email_code_attempts_current|ok|comparesPerCodeBounded noCompareForgotten comparesPerPeriodBounded replacedCodeIsDead activeLockStays newCodeWaitsForCooldown rightCodeGetsThrough
email_code_attempts.qnt|email_code_attempts_current|violation|codeBoundNotReached
email_code_attempts.qnt|email_code_attempts_current|violation|periodLimitNotReachedAfterLockEnd
email_code_attempts.qnt|email_code_attempts_current|violation|noCodeAcceptedAfterLockEnd
email_code_attempts.qnt|email_code_attempts_before_serial|ok|comparesPerCodeBounded noCompareForgotten comparesPerPeriodBounded replacedCodeIsDead activeLockStays newCodeWaitsForCooldown rightCodeGetsThrough
email_code_attempts.qnt|email_code_attempts_before_serial|violation|noCodeAccepted
email_code_attempts.qnt|email_code_attempts_before_serial|violation|neverLocked
email_code_attempts.qnt|email_code_attempts_before_serial|violation|codeBoundNotReached
email_code_attempts.qnt|email_code_attempts_before_serial|violation|periodLimitNotReachedAfterLockEnd
email_code_attempts.qnt|email_code_attempts_before_serial|violation|noCodeAcceptedAfterLockEnd
email_code_attempts.qnt|email_code_attempts_before_no_lock_end|ok|noCompareForgotten comparesPerPeriodBounded activeLockStays comparesPerCodeInFlightBound
email_code_attempts.qnt|email_code_attempts_before_no_lock_end|violation|comparesPerCodeBounded
email_code_attempts.qnt|email_code_attempts_before_no_lock_end|violation|replacedCodeIsDead
email_code_attempts.qnt|email_code_attempts_before_no_lock_end|violation|oneCodeBelowLifetime
email_code_attempts.qnt|email_code_attempts_before_no_lock_end|violation|newCodeWaitsForCooldown
email_code_attempts.qnt|email_code_attempts_before|ok|comparesPerCodeInFlightBound comparesPerPeriodInFlightBound
email_code_attempts.qnt|email_code_attempts_before|violation|comparesPerCodeBounded
email_code_attempts.qnt|email_code_attempts_before|violation|noCompareForgotten
email_code_attempts.qnt|email_code_attempts_before|violation|comparesPerPeriodBounded
email_code_attempts.qnt|email_code_attempts_before|violation|replacedCodeIsDead
email_code_attempts.qnt|email_code_attempts_before|violation|activeLockStays
email_code_attempts.qnt|email_code_attempts_before|violation|codeInFlightBoundNotReached
email_code_attempts.qnt|email_code_attempts_before|violation|periodInFlightBoundNotReached
email_code_attempts.qnt|email_code_attempts_player_account_before_serial|ok|comparesPerCodeBounded noCompareForgotten comparesPerPeriodBounded replacedCodeIsDead activeLockStays newCodeWaitsForCooldown rightCodeGetsThrough
email_code_attempts.qnt|email_code_attempts_player_account_before_serial|violation|noCodeAcceptedAfterLockEnd
email_code_attempts.qnt|email_code_attempts_player_account_before|ok|comparesPerCodeInFlightBound comparesPerPeriodInFlightBound
email_code_attempts.qnt|email_code_attempts_player_account_before|violation|comparesPerCodeBounded
email_code_attempts.qnt|email_code_attempts_player_account_before|violation|noCompareForgotten
email_code_attempts.qnt|email_code_attempts_player_account_before|violation|comparesPerPeriodBounded
email_code_attempts.qnt|email_code_attempts_player_account_before|violation|replacedCodeIsDead
email_code_attempts.qnt|email_code_attempts_player_account_before|violation|activeLockStays
email_code_attempts.qnt|email_code_attempts_player_account_before|violation|newCodeWaitsForCooldown
email_code_attempts.qnt|email_code_attempts_player_account_before|violation|periodInFlightBoundNotReached
email_code_attempts.qnt|email_code_attempts_game_api_serial|ok|comparesPerCodeBounded noCompareForgotten comparesPerPeriodBounded replacedCodeIsDead activeLockStays newCodeWaitsForCooldown rightCodeGetsThrough
email_code_attempts.qnt|email_code_attempts_game_api_serial|violation|noCodeAcceptedAfterLockEnd
email_code_attempts.qnt|email_code_attempts_game_api|ok|comparesPerCodeBounded noCompareForgotten comparesPerPeriodBounded replacedCodeIsDead activeLockStays newCodeWaitsForCooldown
email_code_attempts.qnt|email_code_attempts_game_api|violation|codeBoundNotReached
email_code_attempts.qnt|email_code_attempts_game_api|violation|periodLimitNotReachedAfterLockEnd
email_code_attempts.qnt|email_code_attempts_game_api|violation|noCodeAcceptedAfterLockEnd
email_code_attempts.qnt|email_code_attempts_password_reset|ok|comparesPerCodeBounded noCompareForgotten comparesPerPeriodBounded replacedCodeIsDead activeLockStays newCodeWaitsForCooldown rightCodeGetsThrough
email_code_attempts.qnt|email_code_attempts_password_reset|violation|codeBoundNotReached
email_code_attempts.qnt|email_code_attempts_password_reset|violation|periodLimitNotReachedAfterLockEnd
email_code_attempts.qnt|email_code_attempts_password_reset|violation|noCodeAcceptedAfterLockEnd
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
