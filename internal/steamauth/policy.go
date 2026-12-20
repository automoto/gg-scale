package steamauth

const (
	verdictAccept      = 0
	verdictInvalid     = 1
	verdictUnavailable = 2
)

// ClassifySteamVerdict classifies a Valve ISteamUserAuth response into accept
// (0), invalid ticket (1), or unavailable (2). Only an HTTP 200 response with
// no error block, non-nil params, non-empty SteamID, and an explicit "OK"
// verdict is accepted.
//
//@ ensures code == 0 || code == 1 || code == 2
//@ ensures (code == 0) == (httpStatus == 200 && !hasError && hasParams && steamIDNonEmpty && verdictOK)
//@ ensures httpStatus != 200 ==> code == 2
//@ ensures (httpStatus == 200 && hasError) ==> code == 1
//@ ensures (httpStatus == 200 && !hasError && (!hasParams || !steamIDNonEmpty)) ==> code == 2
//@ ensures (httpStatus == 200 && !hasError && hasParams && steamIDNonEmpty && !verdictOK) ==> code == 1
func ClassifySteamVerdict(
	httpStatus int,
	hasError bool,
	hasParams bool,
	steamIDNonEmpty bool,
	verdictOK bool,
) (code int) {
	if httpStatus != 200 {
		return verdictUnavailable
	}
	if hasError {
		return verdictInvalid
	}
	if !hasParams || !steamIDNonEmpty {
		return verdictUnavailable
	}
	if !verdictOK {
		return verdictInvalid
	}
	return verdictAccept
}
