package projectadmin

import (
	"errors"
	"strconv"

	"github.com/automoto/gg-scale/internal/secretseal"
)

const steamKeyPurpose = "projects.steam_web_api_key"

// SteamKeyAD binds a sealed Steam Web API key to its project.
func SteamKeyAD(projectID int64) []byte {
	return secretseal.RowAD(steamKeyPurpose, strconv.FormatInt(projectID, 10))
}

// SealSteamKey returns the stored form of a Steam Web API key. With no
// cipher the key stays plain, as before.
func SealSteamKey(cipher *secretseal.Cipher, projectID int64, raw []byte) ([]byte, error) {
	if cipher == nil {
		return raw, nil
	}
	return cipher.SealRow(raw, SteamKeyAD(projectID))
}

// OpenSteamKey returns the Steam Web API key of a stored value. An empty
// value is no key (Steam sign-in is not configured). With the data cipher a
// value that does not open is an error.
func OpenSteamKey(cipher *secretseal.Cipher, projectID int64, stored []byte) ([]byte, error) {
	if len(stored) == 0 {
		return nil, nil
	}
	return cipher.OpenCredential(stored, SteamKeyAD(projectID))
}

// ConvertSteamKey returns a stored Steam Web API key in the frame of the data
// key. changed is false when it already is. A legacy frame must open with
// legacy. A plain key is accepted only in the exact key format; any other
// value is an error and is never taken as plain.
func ConvertSteamKey(legacy, data *secretseal.Cipher, projectID int64, stored []byte) (converted []byte, changed bool, err error) {
	ad := SteamKeyAD(projectID)
	if secretseal.IsDataFrame(stored) {
		if _, err := data.OpenRow(stored, ad); err != nil {
			return nil, false, errors.New("steam web api key: the data key does not open it")
		}
		return stored, false, nil
	}
	plain := stored
	switch {
	case validateSteamKey(string(stored)) == nil:
	case secretseal.IsLegacyFrame(stored) && legacy != nil:
		if plain, err = legacy.Decrypt(stored); err != nil {
			return nil, false, errors.New("steam web api key: no legacy key opens it")
		}
	default:
		return nil, false, errors.New("steam web api key: not a sealed frame and not a plain key")
	}
	converted, err = data.SealRow(plain, ad)
	if err != nil {
		return nil, false, err
	}
	return converted, true, nil
}
