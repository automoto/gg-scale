package steamauth

// pdd_spot
//@ ensures ok
func SpotOnlyExplicitOKAccepted() (ok bool) {
	accept := ClassifySteamVerdict(200, false, true, true, true)
	nonOK := ClassifySteamVerdict(200, false, true, true, false)
	missingID := ClassifySteamVerdict(200, false, true, false, true)
	upstreamErr := ClassifySteamVerdict(503, false, true, true, true)
	return accept == 0 && nonOK == 1 && missingID == 2 && upstreamErr == 2
}
