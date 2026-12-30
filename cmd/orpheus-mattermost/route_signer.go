package main

import (
	"context"
	"crypto/ed25519"
	"errors"
	"net"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

// The native source operator configures the signer independently of the request.
// Ask for the enrolled key only; never enumerate keys or forward this socket.
func routeSigner(ctx context.Context, socket string) func(ed25519.PublicKey, []byte) ([]byte, error) {
	return func(key ed25519.PublicKey, payload []byte) ([]byte, error) {
		dialer := net.Dialer{Timeout: 5 * time.Second}
		conn, err := dialer.DialContext(ctx, "unix", socket)
		if err != nil {
			return nil, err
		}
		defer func() { _ = conn.Close() }()
		if err = conn.SetDeadline(time.Now().Add(30 * time.Second)); err != nil {
			return nil, err
		}
		public, err := ssh.NewPublicKey(key)
		if err != nil {
			return nil, err
		}
		sig, err := agent.NewClient(conn).Sign(public, payload)
		if err != nil || sig.Format != ssh.KeyAlgoED25519 {
			return nil, errors.New("source signature unavailable")
		}
		return sig.Blob, nil
	}
}
