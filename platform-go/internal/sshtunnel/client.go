package sshtunnel

import (
	"context"

	"golang.org/x/crypto/ssh"
)

// Client is the connection itself, for what is not passing on to another server, such as SFTP. After
// a connection broke the next call returns a new one.
func (t *Tunnel) Client(ctx context.Context) (*ssh.Client, error) { return t.connection(ctx) }
