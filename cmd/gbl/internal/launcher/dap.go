// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/gblgo/gbl/cmd/gbl/internal/cli"
)

const (
	dapLoopback    = "127.0.0.1:0"
	dapTCP         = "tcp"
	dapUnix        = "unix"
	clientAddrFlag = "client-addr"
	logDestFlag    = "log-dest"
	firstExtraFD   = 3 // exec.Cmd.ExtraFiles starts after stdin, stdout and stderr.
	debugWaitDelay = 5 * time.Second
)

type dapOptions struct {
	listen, clientAddr string
	onlySameUser       bool
	logFD              int
	forward            []string
}

// Parse before acquiring resources. Delve accepts both --flag=value and --flag value.
func parseDAPArgs(args []string) (dapOptions, error) {
	opts := dapOptions{listen: dapLoopback, onlySameUser: true}
	if len(args) == 0 {
		return opts, errors.New("missing DAP command")
	}
	opts.forward = []string{args[0]}
	for i := 1; i < len(args); i++ {
		start := i
		name, value, assigned := cli.SplitFlag(args[i])
		switch name {
		case "only-same-user":
			opts.onlySameUser = true
			if assigned {
				enabled, err := strconv.ParseBool(value)
				if err != nil {
					return opts, err
				}
				opts.onlySameUser = enabled
			}
		case "listen", "l", clientAddrFlag, logDestFlag:
			if !assigned {
				i++
				if i == len(args) {
					return opts, fmt.Errorf("missing value for %s", name)
				}
				value = args[i]
			}
			switch name {
			case clientAddrFlag:
				opts.clientAddr = value
				continue
			case logDestFlag:
				opts.logFD = 0
				if fd, err := strconv.Atoi(value); err == nil && fd >= firstExtraFD && !isWindows {
					// Pass only the selected descriptor to Delve, regardless of its
					// original number in the editor process.
					opts.logFD = fd
					opts.forward = append(opts.forward, "--"+logDestFlag+"="+strconv.Itoa(firstExtraFD))
					continue
				}
			default:
				opts.listen = value
				continue
			}
		}
		opts.forward = append(opts.forward, args[start:i+1]...)
	}
	return opts, nil
}

// runDebugDAP owns the inherited log file and both listening sockets. Acquire
// the descriptor first so a newly opened socket cannot be mistaken for it.
func runDebugDAP(path string, args []string) error {
	opts, err := parseDAPArgs(args)
	if err != nil {
		return err
	}
	var files []*os.File
	if opts.logFD != 0 {
		log := os.NewFile(uintptr(opts.logFD), "debug-log")
		if log == nil {
			return fmt.Errorf("invalid debug log descriptor %d", opts.logFD)
		}
		defer func() { _ = log.Close() }()
		if _, err := log.Stat(); err != nil {
			return err
		}
		files = []*os.File{log}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	back, err := net.Listen(dapTCP, dapLoopback)
	if err != nil {
		return err
	}
	defer func() { _ = back.Close() }()

	session := dapSession{back: back, onlySameUser: opts.onlySameUser}
	if opts.clientAddr != "" {
		network, address := dapAddress(opts.clientAddr)
		client, err := (&net.Dialer{}).DialContext(ctx, network, address)
		if err != nil {
			return err
		}
		defer func() { _ = client.Close() }()
		session.client = client
	} else {
		network, address := dapAddress(opts.listen)
		front, err := net.Listen(network, address)
		if err != nil {
			return err
		}
		defer func() { _ = front.Close() }()
		session.front = front
	}
	return session.run(ctx, path, opts.forward, files)
}

// The editor either connects to front or supplies a reverse connection in client.
type dapSession struct {
	back, front  net.Listener
	client       net.Conn
	onlySameUser bool
}

// Reap every started child. Its exit cancels pending accepts, but an active
// session can still drain the last response from the socket.
func (s dapSession) run(ctx context.Context, path string, args []string, files []*os.File) error {
	childCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(childCtx, path, append(args, "--"+clientAddrFlag+"="+s.back.Addr().String())...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.ExtraFiles = files
	// Let Delve exit on EOF. WaitDelay bounds shutdown if it ignores the disconnect.
	cmd.Cancel = nil
	cmd.WaitDelay = debugWaitDelay
	if err := cmd.Start(); err != nil {
		return err
	}
	relayCtx, stopRelay := context.WithCancel(ctx)
	defer stopRelay()
	done := make(chan error)
	go func() {
		err := cmd.Wait()
		cancel()
		// A stalled editor must not keep the proxy alive after Delve exits.
		// The unbuffered send keeps the timer active until relay returns.
		drain := time.AfterFunc(debugWaitDelay, stopRelay)
		defer drain.Stop()
		done <- err
	}()
	err := s.relay(relayCtx, childCtx)
	cancel()
	childErr := <-done
	if childErr != nil && (err == nil || errors.Is(err, net.ErrClosed)) {
		return childErr
	}
	return err
}

func acceptDAP(ctx context.Context, listener net.Listener) (net.Conn, error) {
	stop := context.AfterFunc(ctx, func() { _ = listener.Close() })
	defer stop()
	return listener.Accept()
}

// Accept Delve before advertising the editor endpoint.
func (s dapSession) relay(ctx, childCtx context.Context) error {
	server, err := acceptDAP(childCtx, s.back)
	if err != nil {
		return err
	}
	defer func() { _ = server.Close() }()
	if err := checkDAPPeer(s.back.Addr(), server); err != nil {
		return err
	}
	if s.front != nil {
		address := s.front.Addr().String()
		if s.front.Addr().Network() == dapUnix {
			address = dapUnix + ":" + address
		}
		if _, err := fmt.Fprintln(os.Stdout, "DAP server listening at:", address); err != nil {
			return err
		}
		client, err := acceptDAP(childCtx, s.front)
		if err != nil {
			return err
		}
		defer func() { _ = client.Close() }()
		if s.onlySameUser {
			if err := checkDAPPeer(s.front.Addr(), client); err != nil {
				return err
			}
		}
		s.client = client
	}
	err = forwardDebugDAP(ctx, s.client, server)
	var transport *net.OpError
	if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) || errors.As(err, &transport) {
		return nil
	}
	return err
}

// Preserve Delve's Linux loopback same-user check across the proxy boundary.
func checkDAPPeer(listen net.Addr, conn net.Conn) error {
	addr, ok := listen.(*net.TCPAddr)
	if runtime.GOOS != "linux" || !ok || !addr.IP.IsLoopback() {
		return nil
	}
	local := conn.LocalAddr().(*net.TCPAddr)
	remote := conn.RemoteAddr().(*net.TCPAddr)
	for _, table := range []string{dapTCP, "tcp6"} {
		if table == dapTCP && remote.IP.To4() == nil {
			continue
		}
		data, err := os.ReadFile("/proc/net/" + table)
		if err != nil {
			return err
		}
		localHex, remoteHex := dapTCPAddress(local, table), dapTCPAddress(remote, table)
		for line := range strings.SplitSeq(string(data), "\n") {
			fields := strings.Fields(line)
			if len(fields) < 8 || fields[1] != remoteHex || fields[2] != localHex {
				continue
			}
			uid, err := strconv.Atoi(fields[7])
			if err == nil && uid == os.Getuid() {
				return nil
			}
			return errors.New("DAP connections to localhost require the same user")
		}
	}
	return errors.New("cannot determine DAP peer user")
}

// dapTCPAddress formats an endpoint for the Linux /proc/net/tcp or tcp6 table.
func dapTCPAddress(addr *net.TCPAddr, table string) string {
	if table == dapTCP {
		return fmt.Sprintf("%08X:%04X", binary.LittleEndian.Uint32(addr.IP.To4()), addr.Port)
	}
	ip := addr.IP.To16()
	return fmt.Sprintf("%08X%08X%08X%08X:%04X", binary.LittleEndian.Uint32(ip[:4]),
		binary.LittleEndian.Uint32(ip[4:8]), binary.LittleEndian.Uint32(ip[8:12]),
		binary.LittleEndian.Uint32(ip[12:]), addr.Port)
}

// dapAddress splits Delve's unix: prefix and defaults to TCP.
func dapAddress(address string) (string, string) {
	if path, ok := strings.CutPrefix(address, dapUnix+":"); ok {
		return dapUnix, path
	}
	return dapTCP, address
}
