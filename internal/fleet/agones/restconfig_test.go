package agones

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRestConfigFromEnvVars(t *testing.T) {
	caPEM := "-----BEGIN CERTIFICATE-----\nMIIBkTCB+w==\n-----END CERTIFICATE-----\n"
	validCAB64 := base64.StdEncoding.EncodeToString([]byte(caPEM))

	cases := []struct {
		name      string
		apiURL    string
		saToken   string
		caCertB64 string
		wantErr   string
	}{
		{"happy path", "https://k3s.example.com:6443", "sa-token-abc", validCAB64, ""},
		{"missing api url", "", "sa-token-abc", validCAB64, "K3S_API_URL is required"},
		{"missing token", "https://k3s.example.com:6443", "", validCAB64, "K3S_SA_TOKEN is required"},
		{"missing ca", "https://k3s.example.com:6443", "sa-token-abc", "", "K3S_CA_CERT_B64 is required"},
		{"malformed url", "not a url", "sa-token-abc", validCAB64, "not a valid URL"},
		{"invalid base64", "https://k3s.example.com:6443", "sa-token-abc", "!!!not-base64!!!", "base64 decode"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := restConfigFromEnvVars(tc.apiURL, tc.saToken, tc.caCertB64)
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.apiURL, cfg.Host)
			assert.Equal(t, tc.saToken, cfg.BearerToken)
			assert.Equal(t, []byte(caPEM), cfg.CAData)
		})
	}
}

// In a pod the service values are set: the error must say why the in-cluster
// config failed, also when the kubeconfig fallback fails too.
func TestLoadRESTConfig_should_name_the_in_cluster_error_when_both_ways_fail(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "10.0.0.1")
	t.Setenv("KUBERNETES_SERVICE_PORT", "443")
	t.Setenv("KUBECONFIG", "")
	t.Setenv("HOME", t.TempDir())

	_, err := loadRESTConfig("")

	assert.ErrorContains(t, err, "serviceaccount")
}

func TestRestConfigFromEnvVars_should_not_show_the_user_info_of_the_url(t *testing.T) {
	cases := []string{
		"https://alice:s3cretpw@",
		"https://alice:s3cretpw@%zz",
		"alice:s3cretpw@k3s.example.com",
		"https://alice:s3cretpw@k3s.example.com:6443",
	}
	for _, apiURL := range cases {
		t.Run(apiURL, func(t *testing.T) {
			_, err := restConfigFromEnvVars(apiURL, "token", base64.StdEncoding.EncodeToString([]byte("ca")))

			require.Error(t, err)
			assert.Equal(t, []bool{false, false}, []bool{strings.Contains(err.Error(), "alice"), strings.Contains(err.Error(), "s3cretpw")})
		})
	}
}
