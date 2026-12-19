// Copyright 2015 The go-ethereum Authors
// This file is part of the go-ethereum library.
//
// The go-ethereum library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The go-ethereum library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the go-ethereum library. If not, see <http://www.gnu.org/licenses/>.

package rpc

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestServerRegisterName(t *testing.T) {
	t.Parallel()

	server := NewServer("", 1, time.Second)
	service := new(testService)

	svcName := "test"
	if err := server.RegisterName(svcName, service); err != nil {
		t.Fatalf("%v", err)
	}

	if len(server.services.services) != 2 {
		t.Fatalf("Expected 2 service entries, got %d", len(server.services.services))
	}

	svc, ok := server.services.services[svcName]
	if !ok {
		t.Fatalf("Expected service %s to be registered", svcName)
	}

	wantCallbacks := 14
	if len(svc.callbacks) != wantCallbacks {
		t.Errorf("Expected %d callbacks for service 'service', got %d", wantCallbacks, len(svc.callbacks))
	}
}

func TestServer(t *testing.T) {
	t.Parallel()

	files, err := os.ReadDir("testdata")
	if err != nil {
		t.Fatal("where'd my testdata go?")
	}

	for _, f := range files {
		if f.IsDir() || strings.HasPrefix(f.Name(), ".") {
			continue
		}

		path := filepath.Join("testdata", f.Name())
		name := strings.TrimSuffix(f.Name(), filepath.Ext(f.Name()))
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			runTestScript(t, path)
		})
	}
}

func runTestScript(t *testing.T, file string) {
	server := newTestServer()
	server.SetBatchLimits(4, 100000)
	content, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}

	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()

	go server.ServeCodec(NewCodec(serverConn), 0)

	readbuf := bufio.NewReader(clientConn)

	for _, line := range strings.Split(string(content), "\n") {
		line = strings.TrimSpace(line)

		switch {
		case len(line) == 0 || strings.HasPrefix(line, "//"):
			// skip comments, blank lines
			continue
		case strings.HasPrefix(line, "--> "):
			t.Log(line)
			// write to connection
			clientConn.SetWriteDeadline(time.Now().Add(5 * time.Second))

			if _, err := io.WriteString(clientConn, line[4:]+"\n"); err != nil {
				t.Fatalf("write error: %v", err)
			}
		case strings.HasPrefix(line, "<-- "):
			t.Log(line)
			want := line[4:]
			// read line from connection and compare text
			clientConn.SetReadDeadline(time.Now().Add(5 * time.Second))

			sent, err := readbuf.ReadString('\n')
			if err != nil {
				t.Fatalf("read error: %v", err)
			}

			sent = strings.TrimRight(sent, "\r\n")
			if sent != want {
				t.Errorf("wrong line from server\ngot:  %s\nwant: %s", sent, want)
			}
		default:
			panic("invalid line in test script: " + line)
		}
	}
}

// This test checks that responses are delivered for very short-lived connections that
// only carry a single request.
func TestServerShortLivedConn(t *testing.T) {
	t.Parallel()

	server := newTestServer()
	defer server.Stop()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal("can't listen:", err)
	}

	defer listener.Close()

	go server.ServeListener(listener)

	var (
		request  = `{"jsonrpc":"2.0","id":1,"method":"rpc_modules"}` + "\n"
		wantResp = `{"jsonrpc":"2.0","id":1,"result":{"nftest":"1.0","rpc":"1.0","test":"1.0"}}` + "\n"
		deadline = time.Now().Add(10 * time.Second)
	)

	for i := 0; i < 20; i++ {
		conn, err := net.Dial("tcp", listener.Addr().String())
		if err != nil {
			t.Fatal("can't dial:", err)
		}

		conn.SetDeadline(deadline)
		// Write the request, then half-close the connection so the server stops reading.
		conn.Write([]byte(request))
		conn.(*net.TCPConn).CloseWrite()
		// Now try to get the response.
		buf := make([]byte, 2000)
		n, err := conn.Read(buf)
		conn.Close()

		if err != nil {
			t.Fatal("read error:", err)
		}

		if !bytes.Equal(buf[:n], []byte(wantResp)) {
			t.Fatalf("wrong response: %s", buf[:n])
		}
	}
}

func TestServerBatchResponseSizeLimit(t *testing.T) {
	t.Parallel()

	server := newTestServer()
	defer server.Stop()
	server.SetBatchLimits(100, 60)
	var (
		batch  []BatchElem
		client = DialInProc(server)
	)
	for i := 0; i < 5; i++ {
		batch = append(batch, BatchElem{
			Method: "test_echo",
			Args:   []any{"x", 1},
			Result: new(echoResult),
		})
	}
	if err := client.BatchCall(batch); err != nil {
		t.Fatal("error sending batch:", err)
	}
	for i := range batch {
		// We expect the first two queries to be ok, but after that the size limit takes effect.
		if i < 2 {
			if batch[i].Error != nil {
				t.Fatalf("batch elem %d has unexpected error: %v", i, batch[i].Error)
			}
			continue
		}
		// After two, we expect an error.
		re, ok := batch[i].Error.(Error)
		if !ok {
			t.Fatalf("batch elem %d has wrong error: %v", i, batch[i].Error)
		}
		wantedCode := errcodeResponseTooLarge
		if re.ErrorCode() != wantedCode {
			t.Errorf("batch elem %d wrong error code, have %d want %d", i, re.ErrorCode(), wantedCode)
		}
	}
}

type responseMarshalerService struct {
	value responseMarshaler
}

func (s responseMarshalerService) Value() responseMarshaler {
	return s.value
}

func TestServerBatchResponseSizeLimitUsesWireSize(t *testing.T) {
	t.Parallel()

	for _, value := range []responseMarshaler{
		"{\n  \"value\": \"encoded\"\n}",
		`{"value":"<"}`,
		responseMarshaler("\"\u2028\u2029\""),
	} {
		t.Run(string(value), func(t *testing.T) {
			server := newTestServer()
			defer server.Stop()
			if err := server.RegisterName("marshaler", responseMarshalerService{value: value}); err != nil {
				t.Fatal(err)
			}
			wire := new(jsonrpcMessage).response(value).Result
			limit := len(wire)
			if len(value) < len(wire) {
				limit = len(value) + len(wire)
			}
			server.SetBatchLimits(100, limit)
			client := DialInProc(server)
			defer client.Close()
			batch := make([]BatchElem, 3)
			for i := range batch {
				batch[i] = BatchElem{Method: "marshaler_value", Result: new(json.RawMessage)}
			}

			if err := client.BatchCall(batch); err != nil {
				t.Fatal(err)
			}
			for i := range batch {
				if i < 2 && batch[i].Error != nil {
					t.Fatalf("batch elem %d has unexpected error: %v", i, batch[i].Error)
				}
				if i == 2 && batch[i].Error == nil {
					t.Fatalf("third batch element exceeded the wire-size limit: wire=%d result=%s", len(wire), *batch[i].Result.(*json.RawMessage))
				}
			}
		})
	}
}

func TestServerWebsocketReadLimit(t *testing.T) {
	t.Parallel()

	// Test different read limits
	testCases := []struct {
		name       string
		readLimit  int64
		testSize   int
		shouldFail bool
	}{
		{
			name:       "limit with small request - should succeed",
			readLimit:  4096, // generous limit to comfortably allow JSON overhead
			testSize:   256,  // reasonably small payload
			shouldFail: false,
		},
		{
			name:       "limit with large request - should fail",
			readLimit:  256,  // tight limit to trigger server-side read limit
			testSize:   1024, // payload that will exceed the limit including JSON overhead
			shouldFail: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Create server and set read limits
			srv := newTestServer()
			srv.SetWebsocketReadLimit(tc.readLimit)
			defer srv.Stop()

			// Start HTTP server with WebSocket handler
			httpsrv := httptest.NewServer(srv.WebsocketHandler([]string{"*"}))
			defer httpsrv.Close()

			wsURL := "ws:" + strings.TrimPrefix(httpsrv.URL, "http:")

			// Connect WebSocket client
			client, err := DialOptions(t.Context(), wsURL)
			if err != nil {
				t.Fatalf("can't dial: %v", err)
			}
			defer client.Close()

			// Create large request data - this is what will be limited
			largeString := strings.Repeat("A", tc.testSize)

			// Send the large string as a parameter in the request
			var result echoResult
			err = client.Call(&result, "test_echo", largeString, 42, &echoArgs{S: "test"})

			if tc.shouldFail {
				// Expecting an error due to read limit exceeded
				if err == nil {
					t.Fatalf("expected error for request size %d with limit %d, but got none", tc.testSize, tc.readLimit)
				}
				// Be tolerant about the exact error surfaced by gorilla/websocket.
				// Prefer a CloseError with code 1009, but accept ErrReadLimit or an error string containing 1009/message too big.
				var cerr *websocket.CloseError
				if errors.As(err, &cerr) {
					if cerr.Code != websocket.CloseMessageTooBig {
						t.Fatalf("unexpected websocket close code: have %d want %d (err=%v)", cerr.Code, websocket.CloseMessageTooBig, err)
					}
				} else if !errors.Is(err, websocket.ErrReadLimit) &&
					!strings.Contains(strings.ToLower(err.Error()), "1009") &&
					!strings.Contains(strings.ToLower(err.Error()), "message too big") &&
					!strings.Contains(strings.ToLower(err.Error()), "connection reset by peer") {
					// Not the error we expect from exceeding the message size limit.
					t.Fatalf("unexpected error for read limit violation: %v", err)
				}
			} else {
				// Expecting success
				if err != nil {
					t.Fatalf("unexpected error for request size %d with limit %d: %v", tc.testSize, tc.readLimit, err)
				}
				// Verify the response is correct - the echo should return our string
				if result.String != largeString {
					t.Fatalf("expected echo result to match input")
				}
			}
		})
	}
}

type waitService struct {
	started chan struct{}
	done    chan struct{}
}

func (s *waitService) Wait(ctx context.Context) error {
	close(s.started)
	<-ctx.Done()
	close(s.done)
	return ctx.Err()
}

// Slow returns "done" after d, or the context error if the call is canceled
// before that.
func (s *waitService) Slow(ctx context.Context, d time.Duration) (string, error) {
	select {
	case <-time.After(d):
		return "done", nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// This test checks that calls in progress on a persistent connection are
// canceled when the connection is closed.
func TestServerCancelCallsOnDisconnect(t *testing.T) {
	t.Parallel()

	svc := &waitService{started: make(chan struct{}), done: make(chan struct{})}
	server := NewServer("", 40, 0) // bor defaults: ep-size 40, no request timeout
	defer server.Stop()
	if err := server.RegisterName("test", svc); err != nil {
		t.Fatal(err)
	}
	httpsrv := httptest.NewServer(server.WebsocketHandler([]string{"*"}))
	defer httpsrv.Close()
	client, err := DialOptions(t.Context(), "ws:"+strings.TrimPrefix(httpsrv.URL, "http:"))
	if err != nil {
		t.Fatal(err)
	}
	go client.Call(nil, "test_wait")
	<-svc.started
	client.Close()

	select {
	case <-svc.done:
	case <-time.After(5 * time.Second):
		t.Fatal("call context not canceled after the client disconnected")
	}
}

// This test checks that a client which half-closes a stream connection after
// sending its request still gets the answer.
func TestServerHalfCloseKeepsCalls(t *testing.T) {
	t.Parallel()

	server := NewServer("", 40, 0)
	defer server.Stop()
	if err := server.RegisterName("test", new(waitService)); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go server.ServeListener(listener)

	conn, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	request := `{"jsonrpc":"2.0","id":1,"method":"test_slow","params":[200000000]}`
	if _, err := conn.Write([]byte(request)); err != nil {
		t.Fatal(err)
	}
	conn.(*net.TCPConn).CloseWrite()

	var resp jsonrpcMessage
	if err := json.NewDecoder(conn).Decode(&resp); err != nil {
		t.Fatalf("no response after half-close: %v", err)
	}
	if resp.Error != nil || string(resp.Result) != `"done"` {
		t.Fatalf("call not finished after half-close: result %s, error %v", resp.Result, resp.Error)
	}
}
