// Command fusion-tunnel is a helper of the capture worker: it makes a database behind an SSH
// server reachable at a local port.
//
// The worker writes the settings to its standard input, as one line of JSON. The answer on
// standard output is one line, too: {"port": 40123}, or {"error": "…", "stop": true} when only a
// person can help. It ends when its standard input is closed, so it never outlives the worker.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"time"

	"dcraft/tunnel/netguard"
	"dcraft/tunnel/sshtunnel"
)

const patience = 45 * time.Second

type order struct {
	sshtunnel.Settings
	TargetHost string `json:"target_host"`
	TargetPort int    `json:"target_port"`
	ListenPort int    `json:"listen_port"` // 0: any free one
}

type answer struct {
	Port  int    `json:"port,omitempty"`
	Error string `json:"error,omitempty"`
	Stop  bool   `json:"stop,omitempty"`
}

func main() {
	in := bufio.NewReader(os.Stdin)
	port, err := start(in)
	if err != nil {
		say(answer{Error: err.Error(), Stop: errors.As(err, &sshtunnel.Refused{}) || errors.Is(err, netguard.ErrInternal)})
		os.Exit(1)
	}
	say(answer{Port: port})
	io.Copy(io.Discard, in)
}

func say(a answer) { json.NewEncoder(os.Stdout).Encode(a) }

func start(in *bufio.Reader) (int, error) {
	line, err := in.ReadBytes('\n')
	if err != nil {
		return 0, errors.New("no settings came")
	}
	var o order
	if json.Unmarshal(line, &o) != nil { // its error could quote a password
		return 0, errors.New("the settings of the tunnel cannot be read")
	}
	o.Settings.Dial = netguard.Dial
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	defer cancel()
	tunnel, err := sshtunnel.Open(ctx, o.Settings)
	if err != nil {
		return 0, err
	}
	target := net.JoinHostPort(o.TargetHost, strconv.Itoa(o.TargetPort))
	if err := tunnel.Try(ctx, target); err != nil {
		return 0, err
	}
	// Only this machine can connect, and the database still asks for its password.
	l, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(o.ListenPort)))
	if err != nil {
		return 0, err
	}
	go tunnel.Serve(l, target, func(err error) { fmt.Fprintln(os.Stderr, "ssh tunnel:", err) })
	return l.Addr().(*net.TCPAddr).Port, nil
}
