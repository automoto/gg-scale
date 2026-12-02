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

// runTurnCheck proves two relays can allocate and pass UDP to each other, in both directions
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
			return fmt.Errorf("turn-check failed at timeout (%s): %w", step, err)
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

	if err := bounded(ctx, func() error { return connA.client.CreatePermission(relayedB) }); err != nil {
		return fail("permission a", err)
	}
	if err := bounded(ctx, func() error { return connB.client.CreatePermission(relayedA) }); err != nil {
		return fail("permission b", err)
	}

	start := time.Now()
	for _, d := range []struct {
		step     string
		src, dst *turnCheckConn
		to       net.Addr
	}{
		{"send a to b", connA, connB, relayedB},
		{"send b to a", connB, connA, relayedA},
	} {
		payload := make([]byte, 16)
		_, _ = rand.Read(payload)
		buf := make([]byte, 64)
		n, err := turnCheckExchange(ctx, d.src.relayConn, d.dst.relayConn, d.to, payload, buf)
		if err != nil {
			return fail(d.step, err)
		}
		if !bytes.Equal(buf[:n], payload) {
			return fail(d.step, errors.New("payload mismatch"))
		}
	}
	_, err = fmt.Fprintf(out, "turn-check ok %s %s %s\n", args[0], args[1], time.Since(start).Round(time.Microsecond))
	return err
}

// bounded runs fn and returns at the context deadline. pion's permission calls
// (also inside WriteTo) ignore the context; client.Close ends an abandoned call.
func bounded(ctx context.Context, fn func() error) error {
	errc := make(chan error, 1)
	go func() { errc <- fn() }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// turnCheckExchange sends payload from src to dst's relayed address and reads it
// on dst. It resends every turnCheckResend, so one lost datagram does not fail
// the check. Each write is bounded by ctx because WriteTo may create a permission.
func turnCheckExchange(ctx context.Context, src, dst net.PacketConn, to net.Addr, payload, buf []byte) (int, error) {
	for {
		err := bounded(ctx, func() error { _, err := src.WriteTo(payload, to); return err })
		if err != nil {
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

// turnCheckSecret resolves the signing secret like config.LoadRelay: the file
// named by RELAY_SHARED_SECRET_FILE wins over RELAY_SHARED_SECRET. An empty file
// counts as unset and also hides the plain variable, as buildEnvironment does.
func turnCheckSecret(getenv func(string) string) (string, error) {
	path := getenv("RELAY_SHARED_SECRET_FILE")
	if path == "" {
		if s := getenv("RELAY_SHARED_SECRET"); s != "" {
			return s, nil
		}
		return "", errors.New("RELAY_SHARED_SECRET is not set")
	}
	data, err := os.ReadFile(path) //nolint:gosec // operator-supplied secret path is the documented contract
	if err != nil {
		return "", fmt.Errorf("read RELAY_SHARED_SECRET_FILE %q: %w", path, err)
	}
	s := strings.TrimRight(string(data), " \t\r\n")
	if s == "" {
		return "", errors.New("RELAY_SHARED_SECRET is not set (RELAY_SHARED_SECRET_FILE is empty)")
	}
	return s, nil
}

type turnCheckConn struct {
	client    *turn.Client
	udp       net.PacketConn
	relayConn net.PacketConn
}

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
