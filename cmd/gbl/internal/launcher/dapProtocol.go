// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	dapContentLength  = "Content-Length"
	maxDAPHeaderBytes = 16 << 10
	maxDAPBodyBytes   = 16 << 20
	dapLaunch         = "launch"
)

// forwardDebugDAP borrows both connections. Interrupt blocked reads and writes
// on either side before waiting for the workers. The caller closes each socket.
func forwardDebugDAP(ctx context.Context, client, server net.Conn) error {
	ctx, cancel := context.WithCancelCause(ctx)
	var workers sync.WaitGroup
	defer func() {
		cancel(nil)
		workers.Wait()
	}()
	workers.Go(func() {
		<-ctx.Done()
		now := time.Now()
		_ = client.SetDeadline(now)
		_ = server.SetDeadline(now)
	})

	// Launch errors and Delve responses share the editor's output stream.
	var writes sync.Mutex
	writeClient := func(body []byte) error {
		writes.Lock()
		defer writes.Unlock()
		return writeDAPMessage(client, body)
	}
	messages := make(chan []byte)
	workers.Go(func() {
		reader := bufio.NewReader(client)
		for {
			body, err := readDAPMessage(reader)
			if err != nil {
				cancel(err)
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
				cancel(err)
				return
			}
		}
	})
	for {
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case body := <-messages:
			prepared, err := prepareDebugLaunch(ctx, body)
			if err != nil {
				err = writeClient(launchErrorResponse(body, err))
			} else {
				err = writeDAPMessage(server, prepared)
			}
			if err != nil {
				if cause := context.Cause(ctx); cause != nil {
					return cause
				}
				return err
			}
		}
	}
}

func launchErrorResponse(body []byte, cause error) []byte {
	var request struct {
		Seq int `json:"seq"`
	}
	_ = json.Unmarshal(body, &request)
	response, _ := json.Marshal(map[string]any{
		"seq": 0, "type": "response", "request_seq": request.Seq,
		"command": dapLaunch, "success": false, "message": "preparing debug routes: " + cause.Error(),
	})
	return response
}

// readDAPMessage reads one frame. Require one bounded Content-Length before
// allocating the body and leave subsequent frames in the buffered reader.
func readDAPMessage(reader *bufio.Reader) ([]byte, error) {
	length, headers := -1, 0
	for {
		line, err := reader.ReadSlice('\n')
		if err != nil {
			return nil, err
		}
		headers += len(line)
		if headers > maxDAPHeaderBytes {
			return nil, errors.New("DAP headers too large")
		}
		if string(line) == "\r\n" {
			break
		}
		name, value, ok := strings.Cut(strings.TrimSpace(string(line)), ":")
		if ok && strings.EqualFold(name, dapContentLength) {
			if length != -1 {
				return nil, errors.New("duplicate DAP Content-Length")
			}
			length, err = strconv.Atoi(strings.TrimSpace(value))
			if err != nil || length < 0 || length > maxDAPBodyBytes {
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

// writeDAPMessage frames a payload by byte length. Callers sharing a writer
// must serialize the header and body together.
func writeDAPMessage(writer io.Writer, body []byte) error {
	if _, err := fmt.Fprintf(writer, dapContentLength+": %d\r\n\r\n", len(body)); err != nil {
		return err
	}
	_, err := writer.Write(body)
	return err
}
