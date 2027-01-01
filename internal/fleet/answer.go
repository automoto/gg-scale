package fleet

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"unicode"
)

// maxBackendRefLength is the longest backend reference that the host
// stores. A Kubernetes reference is "namespace/name", at most 63+1+253
// bytes; the ids of other backends are shorter than 1024 bytes.
const maxBackendRefLength = 1024

// maxHostNameLength is the longest DNS name of an address.
const maxHostNameLength = 253

// errBadAnswer is an answer of a backend that the host does not store or
// show. The start fails; the row stays as a start that may run, with no
// reference, so the cleanup job ends the server by its label.
var errBadAnswer = errors.New("fleet: the backend returned an answer that this server does not accept")

// knownProtocols are the values of Allocation.Protocol.
var knownProtocols = []string{"", "tcp", "udp", "tcpudp"}

// checkAnswer checks the parts of a start answer that the host stores and
// players get: the reference, the address and the protocol. The error names
// the part, not the value.
func checkAnswer(a *Allocation) error {
	if err := checkBackendRef(a.BackendRef); err != nil {
		return err
	}
	if err := checkAddress(a.Address); err != nil {
		return err
	}
	for _, p := range knownProtocols {
		if a.Protocol == p {
			return nil
		}
	}
	return fmt.Errorf("%w: an unknown protocol", errBadAnswer)
}

func checkBackendRef(ref string) error {
	if len(ref) > maxBackendRefLength {
		return fmt.Errorf("%w: a reference longer than %d bytes", errBadAnswer, maxBackendRefLength)
	}
	if strings.ContainsFunc(ref, notPrintableASCII) {
		return fmt.Errorf("%w: a reference with a character that is not printable ASCII", errBadAnswer)
	}
	return nil
}

// checkAddress accepts "host" or "host:port": an IP address, or a DNS name
// of at most 253 bytes of letters, digits, '-' and '.'; a port from 1 to
// 65535. An empty address is not refused here: the caller refuses it as no
// usable server, and stops the server by its reference.
func checkAddress(addr string) error {
	if addr == "" {
		return nil
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		host, port = addr, ""
	}
	if port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return fmt.Errorf("%w: an address with a port out of 1 to 65535", errBadAnswer)
		}
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return nil
	}
	if host == "" || len(host) > maxHostNameLength || strings.ContainsFunc(host, notHostNameRune) {
		return fmt.Errorf("%w: an address that is not an IP address or a DNS name", errBadAnswer)
	}
	return nil
}

func notPrintableASCII(r rune) bool {
	return r > unicode.MaxASCII || !unicode.IsPrint(r) || unicode.IsSpace(r)
}

func notHostNameRune(r rune) bool {
	return r > unicode.MaxASCII || (!unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '-' && r != '.')
}

// goodServers drops the listed servers with a reference that checkBackendRef
// refuses: the job would compare and stop with it.
func goodServers(in []RunningServer) []RunningServer {
	out := in[:0:0]
	for _, s := range in {
		if checkBackendRef(s.BackendRef) == nil {
			out = append(out, s)
		}
	}
	return out
}
