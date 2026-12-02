package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/pion/logging"
	"github.com/pion/turn/v5"

	"github.com/automoto/gg-scale/internal/relay"
)

const (
	turnCheckTimeout = 10 * time.Second
	turnCheckResend  = 300 * time.Millisecond
)

// runTurnCheck proves relay A can allocate and pass UDP to relay B
// (`ggscale-server turn-check <turn-url-a> <turn-url-b>`). The secret and realm
// come from the environment, never from arguments.
//
// ponytail: UDP only. Add TURNS/TCP when a TLS-only failure is seen.
func runTurnCheck(ctx context.Context, args []string, getenv func(string) string, out io.Writer) error {
	if len(args) != 2 {
		return errors.New("usage: ggscale-server turn-check <turn-url-a> <turn-url-b>")
	}
	secret, err := turnCheckSecret(getenv)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, turnCheckTimeout)
	defer cancel()

	creds, err := relay.NewIssuerWithSecrets([]string{secret}, getenv("RELAY_REALM"), time.Minute).Issue(0, 0)
	if err != nil {
		return fmt.Errorf("issue credential: %w", err)
	}
	fail := func(step string, err error) error {
		if ctx.Err() != nil {
			step = "timeout"
		}
		return fmt.Errorf("turn-check failed at %s: %w", step, err)
	}

	connA, relayedA, err := turnCheckAllocate(ctx, args[0], creds)
	if err != nil {
		return fail("allocate a", err)
	}
	defer connA.Close()
	connB, relayedB, err := turnCheckAllocate(ctx, args[1], creds)
	if err != nil {
		return fail("allocate b", err)
	}
	defer connB.Close()

	if err := connA.permit(relayedB); err != nil {
		return fail("permission", err)
	}
	if err := connB.permit(relayedA); err != nil {
		return fail("permission", err)
	}

	payload := make([]byte, 16)
	_, _ = rand.Read(payload)
	start := time.Now()
	buf := make([]byte, 64)
	n, err := turnCheckExchange(ctx, connA.relayConn, connB.relayConn, relayedB, payload, buf)
	if err != nil {
		return fail("send", err)
	}
	if !bytes.Equal(buf[:n], payload) {
		return fail("send", errors.New("payload mismatch"))
	}
	_, err = fmt.Fprintf(out, "turn-check ok %s %s %s\n", args[0], args[1], time.Since(start).Round(time.Microsecond))
	return err
}

// turnCheckExchange sends payload from src to dst's relayed address and reads it
// on dst. It resends every turnCheckResend, so one lost datagram does not fail the check.
func turnCheckExchange(ctx context.Context, src, dst net.PacketConn, to net.Addr, payload, buf []byte) (int, error) {
	for {
		if _, err := src.WriteTo(payload, to); err != nil {
			return 0, err
		}
		_ = dst.SetReadDeadline(time.Now().Add(turnCheckResend))
		n, _, err := dst.ReadFrom(buf)
		if err == nil {
			return n, nil
		}
		var ne net.Error
		if ctx.Err() != nil || !errors.As(err, &ne) || !ne.Timeout() {
			return 0, err
		}
	}
}

// turnCheckSecret reads RELAY_SHARED_SECRET, or the file named by
// RELAY_SHARED_SECRET_FILE, the same way the relay config does.
func turnCheckSecret(getenv func(string) string) (string, error) {
	if s := getenv("RELAY_SHARED_SECRET"); s != "" {
		return s, nil
	}
	path := getenv("RELAY_SHARED_SECRET_FILE")
	if path == "" {
		return "", errors.New("RELAY_SHARED_SECRET is not set")
	}
	data, err := os.ReadFile(path) //nolint:gosec // operator-supplied secret path is the documented contract
	if err != nil {
		return "", fmt.Errorf("read RELAY_SHARED_SECRET_FILE: %w", err)
	}
	s := strings.TrimRight(string(data), " \t\r\n")
	if s == "" {
		return "", errors.New("RELAY_SHARED_SECRET_FILE is empty")
	}
	return s, nil
}

type turnCheckConn struct {
	client    *turn.Client
	udp       net.PacketConn
	relayConn net.PacketConn
}

func (c *turnCheckConn) permit(addr net.Addr) error { return c.client.CreatePermission(addr) }

func (c *turnCheckConn) Close() {
	_ = c.relayConn.Close()
	c.client.Close()
	_ = c.udp.Close()
}

// turnCheckAllocate dials one relay over UDP and allocates on it. rawURL is a
// `turn:host:port?transport=udp` URL.
func turnCheckAllocate(ctx context.Context, rawURL string, creds *relay.Credentials) (*turnCheckConn, net.Addr, error) {
	hostport, query, _ := strings.Cut(strings.TrimPrefix(rawURL, "turn:"), "?")
	q, _ := url.ParseQuery(query)
	if t := q.Get("transport"); t != "" && t != "udp" {
		return nil, nil, fmt.Errorf("transport %q is not supported, only udp", t)
	}
	udp, err := net.ListenPacket("udp4", ":0")
	if err != nil {
		return nil, nil, err
	}
	client, err := turn.NewClient(&turn.ClientConfig{
		TURNServerAddr: hostport,
		Conn:           udp,
		Username:       creds.Username,
		Password:       creds.Password,
		Realm:          creds.Realm,
		LoggerFactory:  logging.NewDefaultLoggerFactory(),
	})
	if err != nil {
		_ = udp.Close()
		return nil, nil, err
	}
	c := &turnCheckConn{client: client, udp: udp}
	if err := client.Listen(); err != nil {
		_ = udp.Close()
		return nil, nil, err
	}
	c.relayConn, err = client.AllocateWithContext(ctx)
	if err != nil {
		client.Close()
		_ = udp.Close()
		return nil, nil, err
	}
	return c, c.relayConn.LocalAddr(), nil
}
