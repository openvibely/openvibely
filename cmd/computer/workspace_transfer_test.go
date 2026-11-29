//go:build linux

package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type closeFailedTransfer struct{ io.Reader }

func (closeFailedTransfer) Close() error { return errors.New("close failure") }

type interruptedTransfer struct{}

func (interruptedTransfer) Read([]byte) (int, error) { return 0, errors.New("interrupted") }
func TestWorkspacePUTStreaming(t *testing.T) {
	for _, size := range []int64{0, transferLimit, transferLimit + 1} {
		for _, length := range []int64{-1, 0, 1, transferLimit + 10} {
			t.Run(fmt.Sprintf("size%d/length%d", size, length), func(t *testing.T) {
				home := temporaryComputerHome(t)
				t.Setenv("OPENVIBELY_ISOLATED", "")
				mux := http.NewServeMux()
				workspaceRoutes(mux)
				req := httptest.NewRequest(http.MethodPut, "/files?path=Files/out", io.LimitReader(transferTestPattern{}, size))
				req.ContentLength = length
				res := httptest.NewRecorder()
				mux.ServeHTTP(res, req)
				path := filepath.Join(home, "Files/out")
				if size > transferLimit {
					if res.Code != 413 {
						t.Fatal(res.Code, res.Body.String())
					}
					if _, err := os.Stat(path); !os.IsNotExist(err) {
						t.Fatal("partial file remains", err)
					}
					return
				}
				if res.Code != 200 {
					t.Fatal(res.Code, res.Body.String())
				}
				f, err := os.Open(path)
				if err != nil {
					t.Fatal(err)
				}
				defer f.Close()
				got, want := sha256.New(), sha256.New()
				n, err := io.Copy(got, f)
				if err != nil {
					t.Fatal(err)
				}
				_, _ = io.CopyN(want, transferTestPattern{}, size)
				if n != size || string(got.Sum(nil)) != string(want.Sum(nil)) {
					t.Fatal("payload changed")
				}
			})
		}
	}
}
func TestWorkspacePUTFailureCleanup(t *testing.T) {
	for _, kind := range []string{"interrupted", "close", "cancel", "ownership", "existing"} {
		t.Run(kind, func(t *testing.T) {
			home := temporaryComputerHome(t)
			t.Setenv("OPENVIBELY_ISOLATED", "")
			mux := http.NewServeMux()
			workspaceRoutes(mux)
			req := httptest.NewRequest(http.MethodPut, "/files?path=out", io.LimitReader(transferTestPattern{}, 100))
			switch kind {
			case "close":
				req.Body = closeFailedTransfer{io.LimitReader(transferTestPattern{}, 100)}
			case "interrupted":
				req.Body = io.NopCloser(interruptedTransfer{})
			case "cancel":
				ctx, cancel := context.WithCancel(req.Context())
				cancel()
				req = req.WithContext(ctx)
			case "ownership":
				// MkdirAll(".") does no ownership work; taskOwnFile rejects the UID.
				t.Setenv("OPENVIBELY_ISOLATED", "1")
				t.Setenv("OPENVIBELY_DESKTOP_UID", "invalid")
			case "existing":
				if err := os.WriteFile(filepath.Join(home, "out"), []byte("original"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			res := httptest.NewRecorder()
			mux.ServeHTTP(res, req)
			if res.Code == 200 {
				t.Fatal("accepted failure")
			}
			data, err := os.ReadFile(filepath.Join(home, "out"))
			if kind == "existing" {
				if err != nil || string(data) != "original" {
					t.Fatal("overwritten", err)
				}
			} else if !os.IsNotExist(err) {
				t.Fatal("partial destination", err)
			}
		})
	}
}

func TestWorkspacePUTChunkedInterruption(t *testing.T) {
	home := temporaryComputerHome(t)
	t.Setenv("OPENVIBELY_ISOLATED", "")
	mux := http.NewServeMux()
	workspaceRoutes(mux)
	server := httptest.NewServer(mux)
	defer server.Close()
	reader, writer := io.Pipe()
	req, err := http.NewRequest(http.MethodPut, server.URL+"/files?path=Files/out", reader)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _, _ = writer.Write([]byte("partial")); _ = writer.CloseWithError(io.ErrUnexpectedEOF) }()
	res, err := server.Client().Do(req)
	if res != nil {
		res.Body.Close()
	}
	if err == nil {
		t.Fatal("expected interrupted request")
	}
	server.Close() // Wait for receiver cleanup before inspecting its filesystem.
	if _, err := os.Stat(filepath.Join(home, "Files/out")); !os.IsNotExist(err) {
		t.Fatal("partial destination", err)
	}
}

// Do not send the terminating chunk: overflow must clean up and respond without
// waiting for the peer to finish or close its connection.
func TestWorkspacePUTStalledOverflow(t *testing.T) {
	home := temporaryComputerHome(t)
	t.Setenv("OPENVIBELY_ISOLATED", "")
	mux := http.NewServeMux()
	workspaceRoutes(mux)
	finished := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mux.ServeHTTP(w, r)
		close(finished)
	}))
	defer server.Close()
	conn, err := net.Dial("tcp", strings.TrimPrefix(server.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	_, err = fmt.Fprintf(conn, "PUT /files?path=Files/out HTTP/1.1\r\nHost: computer\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n", transferLimit+1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.CopyN(conn, transferTestPattern{}, transferLimit+1); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(conn, "\r\n"); err != nil {
		t.Fatal(err)
	}
	res, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatal(res.Status)
	}
	select {
	case <-finished:
	case <-time.After(time.Second):
		t.Fatal("overflow handler is still draining the body")
	}
	if _, err := os.Stat(filepath.Join(home, "Files/out")); !os.IsNotExist(err) {
		t.Fatal("partial destination", err)
	}
}

// transferTestPattern supplies deterministic bytes without retaining a payload.
type transferTestPattern struct{}

func (transferTestPattern) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 0x5a
	}
	return len(p), nil
}
