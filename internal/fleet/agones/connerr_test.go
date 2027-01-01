package agones

import (
	"net"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/automoto/gg-scale/internal/netguard"
)

// Outside the allow-list a tenant must not learn whether an internal name
// exists: a name that does not resolve reads as a refused address.
func TestClassify_should_read_a_dns_error_as_a_refused_address(t *testing.T) {
	refusedReason, refusedClass := classify(&net.OpError{Op: "dial", Net: "tcp", Err: netguard.ErrRefused})
	cases := map[string]*net.DNSError{
		"should_for_a_name_that_is_not_found": {Err: "no such host", Name: "db.internal", IsNotFound: true},
		"should_for_a_lookup_that_timed_out":  {Err: "i/o timeout", Name: "db.internal", IsTimeout: true},
		"should_for_a_lookup_that_failed":     {Err: "server misbehaving", Name: "db.internal", IsTemporary: true},
	}
	for name, dnsErr := range cases {
		t.Run(name, func(t *testing.T) {
			reason, class := classify(&net.OpError{Op: "dial", Net: "tcp", Err: dnsErr})

			assert.Equal(t, []any{refusedReason, refusedClass}, []any{reason, class})
		})
	}
}
