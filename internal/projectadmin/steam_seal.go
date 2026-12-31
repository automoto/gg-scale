package projectadmin

import (
	"errors"
	"fmt"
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
// key. changed is false when it already is. A value that starts with the
// legacy version byte must open with legacy, and one that starts with the
// data version byte must open with data. Any other value is a plain key, as
// the release before sealing stored it, and is sealed as it is: that release
// sent it to Valve as it was.
func ConvertSteamKey(legacy, data *secretseal.Cipher, projectID int64, stored []byte) (converted []byte, changed bool, err error) {
	ad := SteamKeyAD(projectID)
	plain := stored
	switch {
	case secretseal.IsDataFrame(stored):
		if _, err := data.OpenRow(stored, ad); err != nil {
			return nil, false, fmt.Errorf("steam web api key: the data key does not open it: %w", err)
		}
		return stored, false, nil
	case secretseal.IsLegacyFrame(stored) && legacy == nil:
		return nil, false, errors.New("steam web api key: no legacy key to open it")
	case secretseal.IsLegacyFrame(stored):
		if plain, err = legacy.Decrypt(stored); err != nil {
			return nil, false, fmt.Errorf("steam web api key: no legacy key opens it: %w", err)
		}
	}
	converted, err = data.SealRow(plain, ad)
	if err != nil {
		return nil, false, err
	}
	return converted, true, nil
}
