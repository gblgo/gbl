// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
)

func runDebugDAP(path string, args []string) error {
	listen, clientAddr := "127.0.0.1:0", ""
	onlySameUser := true
	var logFiles []*os.File
	forward := []string{args[0]}
	for i := 1; i < len(args); i++ {
		name, value, assigned := strings.Cut(strings.TrimLeft(args[i], "-"), "=")
		if name == "only-same-user" {
			onlySameUser = true
			if assigned {
				var err error
				onlySameUser, err = strconv.ParseBool(value)
				if err != nil {
					return err
				}
			}
		}
		if name == "log-dest" {
			forward = append(forward, args[i])
			if !assigned {
				i++
				if i == len(args) {
					return errors.New("missing value for log-dest")
				}
				value = args[i]
				forward = append(forward, value)
			}
			if fd, err := strconv.Atoi(value); err == nil && fd >= 3 && runtime.GOOS != "windows" {
				file := os.NewFile(uintptr(fd), "debug-log")
				if _, err := file.Stat(); err != nil {
					return err
				}
				logFiles = make([]*os.File, fd-2)
				logFiles[fd-3] = file
				for n := 3; n < fd; n++ {
					file := os.NewFile(uintptr(n), "debug-log")
					if _, err := file.Stat(); err == nil {
						logFiles[n-3] = file
					}
				}
			}
			continue
		}
		if name != "listen" && name != "l" && name != "client-addr" {
			forward = append(forward, args[i])
			continue
		}
		if !assigned {
			i++
			if i == len(args) {
				return fmt.Errorf("missing value for %s", name)
			}
			value = args[i]
		}
		if name == "client-addr" {
			clientAddr = value
		} else {
			listen = value
		}
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	back, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer back.Close()
	var front net.Listener
	var client net.Conn
	if clientAddr == "" {
		network, address := dapAddress(listen)
		front, err = net.Listen(network, address)
		if err != nil {
			return err
		}
		defer front.Close()
	} else {
		network, address := dapAddress(clientAddr)
		client, err = (&net.Dialer{}).DialContext(ctx, network, address)
		if err != nil {
			return err
		}
		defer client.Close()
	}
	cmd := exec.CommandContext(ctx, path, append(forward, "--client-addr="+back.Addr().String())...)
	cmd.Cancel = func() error {
		back.Close()
		if front != nil {
			front.Close()
		}
		return nil
	}
	cmd.WaitDelay = 5 * time.Second
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.ExtraFiles = logFiles
	if err := cmd.Start(); err != nil {
		return err
	}
	wait := make(chan error, 1)
	go func() {
		wait <- cmd.Wait()
		back.Close()
		if front != nil {
			front.Close()
		}
	}()
	server, err := back.Accept()
	if err != nil {
		cancel()
		if childErr := <-wait; childErr != nil {
			return childErr
		}
		return err
	}
	stopServer := context.AfterFunc(ctx, func() { server.Close() })
	defer stopServer()
	if err := checkDAPPeer(back.Addr(), server); err != nil {
		server.Close()
		cancel()
		<-wait
		return err
	}
	if front != nil {
		address := front.Addr().String()
		if front.Addr().Network() == "unix" {
			address = "unix:" + address
		}
		fmt.Fprintln(os.Stdout, "DAP server listening at:", address)
		client, err = front.Accept()
		if err != nil {
			server.Close()
			cancel()
			if childErr := <-wait; childErr != nil {
				return childErr
			}
			return err
		}
		defer client.Close()
		if onlySameUser {
			if err := checkDAPPeer(front.Addr(), client); err != nil {
				server.Close()
				cancel()
				<-wait
				return err
			}
		}
	}
	err = forwardDebugDAP(ctx, client, server)
	server.Close()
	client.Close()
	childErr := <-wait
	if childErr != nil {
		return childErr
	}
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
	for _, table := range []string{"tcp", "tcp6"} {
		if table == "tcp" && remote.IP.To4() == nil {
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

func dapTCPAddress(addr *net.TCPAddr, table string) string {
	if table == "tcp" {
		return fmt.Sprintf("%08X:%04X", binary.LittleEndian.Uint32(addr.IP.To4()), addr.Port)
	}
	ip := addr.IP.To16()
	return fmt.Sprintf("%08X%08X%08X%08X:%04X", binary.LittleEndian.Uint32(ip[:4]),
		binary.LittleEndian.Uint32(ip[4:8]), binary.LittleEndian.Uint32(ip[8:12]),
		binary.LittleEndian.Uint32(ip[12:]), addr.Port)
}

func dapAddress(address string) (string, string) {
	if path, ok := strings.CutPrefix(address, "unix:"); ok {
		return "unix", path
	}
	return "tcp", address
}

func forwardDebugDAP(ctx context.Context, client, server net.Conn) error {
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(ctx, func() { client.Close(); server.Close() })
	var workers sync.WaitGroup
	defer func() {
		cancel()
		client.Close()
		server.Close()
		workers.Wait()
		stop()
	}()
	var writes sync.Mutex
	writeClient := func(body []byte) error {
		writes.Lock()
		defer writes.Unlock()
		return writeDAPMessage(client, body)
	}
	failures := make(chan error, 2)
	messages := make(chan []byte)
	workers.Go(func() {
		reader := bufio.NewReader(client)
		for {
			body, err := readDAPMessage(reader)
			if err != nil {
				failures <- err
				cancel()
				return
			}
			select {
			case messages <- body:
			case <-ctx.Done():
				return
			}
		}
	})
	workers.Go(func() {
		reader := bufio.NewReader(server)
		for {
			body, err := readDAPMessage(reader)
			if err == nil {
				err = writeClient(body)
			}
			if err != nil {
				failures <- err
				cancel()
				return
			}
		}
	})
	for {
		select {
		case <-ctx.Done():
			select {
			case err := <-failures:
				return err
			default:
				return ctx.Err()
			}
		case body := <-messages:
			prepared, err := prepareDebugLaunch(ctx, body)
			if err != nil {
				var request struct {
					Seq int `json:"seq"`
				}
				_ = json.Unmarshal(body, &request)
				response, _ := json.Marshal(map[string]any{
					"seq": 0, "type": "response", "request_seq": request.Seq,
					"command": "launch", "success": false, "message": "preparing debug routes: " + err.Error(),
				})
				err = writeClient(response)
			} else {
				err = writeDAPMessage(server, prepared)
			}
			if err != nil {
				return err
			}
		}
	}
}

func readDAPMessage(reader *bufio.Reader) ([]byte, error) {
	length, headers := -1, 0
	for {
		line, err := reader.ReadSlice('\n')
		if err != nil {
			return nil, err
		}
		headers += len(line)
		if headers > 16<<10 {
			return nil, errors.New("DAP headers too large")
		}
		if string(line) == "\r\n" {
			break
		}
		name, value, ok := strings.Cut(strings.TrimSpace(string(line)), ":")
		if ok && strings.EqualFold(name, "Content-Length") {
			if length != -1 {
				return nil, errors.New("duplicate DAP Content-Length")
			}
			length, err = strconv.Atoi(strings.TrimSpace(value))
			if err != nil || length < 0 || length > 16<<20 {
				return nil, errors.New("invalid DAP Content-Length")
			}
		}
	}
	if length < 0 {
		return nil, errors.New("missing DAP Content-Length")
	}
	body := make([]byte, length)
	_, err := io.ReadFull(reader, body)
	return body, err
}

func writeDAPMessage(writer io.Writer, body []byte) error {
	if _, err := fmt.Fprintf(writer, "Content-Length: %d\r\n\r\n", len(body)); err != nil {
		return err
	}
	_, err := writer.Write(body)
	return err
}

func prepareDebugLaunch(ctx context.Context, body []byte) ([]byte, error) {
	var message struct {
		Type      string          `json:"type"`
		Command   string          `json:"command"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(body, &message); err != nil {
		return nil, err
	}
	if message.Type != "request" || message.Command != "launch" {
		return body, nil
	}
	var launch struct {
		Mode       string             `json:"mode"`
		Program    string             `json:"program"`
		DlvCwd     string             `json:"dlvCwd"`
		BuildFlags json.RawMessage    `json:"buildFlags"`
		Env        map[string]*string `json:"env"`
	}
	if err := json.Unmarshal(message.Arguments, &launch); err != nil {
		return nil, err
	}
	if launch.Mode != "" && launch.Mode != "debug" && launch.Mode != "test" {
		return body, nil
	}
	flags, err := debugBuildFlags(launch.BuildFlags)
	if err != nil {
		return nil, err
	}
	buildDir, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	if launch.DlvCwd != "" {
		if filepath.IsAbs(launch.DlvCwd) {
			buildDir = launch.DlvCwd
		} else {
			buildDir = filepath.Join(buildDir, launch.DlvCwd)
		}
	}
	program := launch.Program
	if program == "" {
		return nil, errors.New("missing debug program directory")
	}
	if !filepath.IsAbs(program) {
		program = filepath.Join(buildDir, program)
	}
	info, err := os.Stat(program)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, errors.New("debug routes require a package directory, not a named file")
	}
	if runtime.GOOS == "windows" {
		normalized := make(map[string]*string, len(launch.Env))
		for name, value := range launch.Env {
			normalized[strings.ToUpper(name)] = value
		}
		launch.Env = normalized
	}
	env := make([]string, 0, len(os.Environ())+len(launch.Env))
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if runtime.GOOS == "windows" {
			name = strings.ToUpper(name)
		}
		if _, overridden := launch.Env[name]; !overridden {
			env = append(env, entry)
		}
	}
	for name, value := range launch.Env {
		if value != nil {
			env = append(env, name+"="+*value)
		}
	}
	modules, err := debugModuleFlags(flags)
	if err != nil {
		return nil, err
	}
	args := append([]string{"run"}, modules...)
	args = append(args, cliPackage, "debug-flags")
	args = append(args, flags...)
	args = append(args, "--", program)
	cmd := exec.CommandContext(ctx, "go", args...)
	cancelDebugGenerator(cmd)
	cmd.WaitDelay = 5 * time.Second
	cmd.Dir, cmd.Env = buildDir, env
	stderr := &frameworkStderr{output: os.Stderr}
	cmd.Stderr = stderr
	out, err := cmd.Output()
	if err = errors.Join(err, stderr.flush()); err != nil {
		return nil, err
	}
	if generated := strings.TrimSpace(string(out)); generated != "" {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(body, &fields); err != nil {
			return nil, err
		}
		var arguments map[string]json.RawMessage
		if err := json.Unmarshal(fields["arguments"], &arguments); err != nil {
			return nil, err
		}
		if launch.Env == nil {
			launch.Env = make(map[string]*string)
		}
		launch.Env["GOFLAGS"] = &generated
		arguments["env"], err = json.Marshal(launch.Env)
		if err != nil {
			return nil, err
		}
		fields["arguments"], err = json.Marshal(arguments)
		if err != nil {
			return nil, err
		}
		return json.Marshal(fields)
	}
	return body, nil
}

func debugModuleFlags(flags []string) ([]string, error) {
	var modules []string
	for i := 0; i < len(flags); i++ {
		start := i
		name, _, assigned := strings.Cut(strings.TrimLeft(flags[i], "-"), "=")
		switch strings.TrimPrefix(name, "test.") {
		case "tags", "mod", "modfile", "compiler", "asmflags", "buildmode", "covermode", "coverpkg",
			"exec", "gccgoflags", "gcflags", "installsuffix", "ldflags", "o", "p", "pgo", "pkgdir", "toolexec", "C",
			"debug-actiongraph", "debug-runtime-trace", "debug-trace", "bench", "benchtime", "blockprofile", "blockprofilerate",
			"count", "coverprofile", "cpu", "cpuprofile", "fuzz", "fuzztime", "fuzzminimizetime", "list", "memprofile",
			"memprofilerate", "mutexprofile", "mutexprofilefraction", "outputdir", "parallel", "run", "shuffle", "skip", "timeout", "trace", "vet":
			if !assigned {
				i++
				if i == len(flags) {
					return nil, fmt.Errorf("missing value for %s", name)
				}
			}
		}
		if name == "mod" || name == "modfile" || name == "modcacherw" {
			modules = append(modules, flags[start:i+1]...)
		}
	}
	return modules, nil
}

func debugBuildFlags(raw json.RawMessage) ([]string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var flags []string
	if raw[0] == '[' {
		err := json.Unmarshal(raw, &flags)
		return flags, err
	}
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return nil, err
	}
	var word strings.Builder
	inField, quoted, escaped := false, false, false
	for _, ch := range text {
		switch {
		case escaped:
			word.WriteRune(ch)
			escaped = false
		case quoted && ch == '\\':
			escaped = true
		case ch == '\'':
			quoted = !quoted
			inField = !quoted
		case !quoted && unicode.IsSpace(ch):
			if inField {
				flags = append(flags, word.String())
				word.Reset()
				inField = false
			}
		default:
			word.WriteRune(ch)
			inField = true
		}
	}
	if inField || word.Len() != 0 {
		flags = append(flags, word.String())
	}
	return flags, nil
}
