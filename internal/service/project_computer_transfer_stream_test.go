package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestComputerTransferStreamingBoundaries(t *testing.T) {
	for _, direction := range []string{"to_computer", "from_computer"} {
		for _, size := range []int64{0, computerTransferLimit, computerTransferLimit + 1} {
			t.Run(fmt.Sprintf("%s/%d", direction, size), func(t *testing.T) {
				expected := sha256.New()
				_, err := io.CopyN(expected, transferTestPattern{}, size)
				require.NoError(t, err)
				uploaded := make(chan []byte, 1)
				_, svc, p, _ := computerParityFixture(t, func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodPut {
						h := sha256.New()
						_, err := io.Copy(h, r.Body)
						if err != nil {
							http.Error(w, "interrupted", 400)
							return
						}
						uploaded <- h.Sum(nil)
						return
					}
					w.Header().Set("Content-Type", "application/octet-stream")
					// Explicit flushing forces chunked encoding, without a trusted size header.
					w.(http.Flusher).Flush()
					_, _ = io.CopyN(w, transferTestPattern{}, size)
				})
				local := filepath.Join(p.RepoPath, "payload")
				if direction == "to_computer" {
					f, err := os.Create(local)
					require.NoError(t, err)
					_, err = io.CopyN(f, transferTestPattern{}, size)
					require.NoError(t, err)
					require.NoError(t, f.Close())
				}
				_, err = svc.transfer(testOrgContext(t), p.ID, direction, "payload", "payload")
				if size > computerTransferLimit {
					require.Error(t, err)
					if direction == "from_computer" {
						_, err = os.Stat(local)
						require.True(t, os.IsNotExist(err))
					}
					return
				}
				require.NoError(t, err)
				if direction == "to_computer" {
					require.Equal(t, expected.Sum(nil), <-uploaded)
				} else {
					f, err := os.Open(local)
					require.NoError(t, err)
					defer f.Close()
					h := sha256.New()
					_, err = io.Copy(h, f)
					require.NoError(t, err)
					require.Equal(t, expected.Sum(nil), h.Sum(nil))
				}
			})
		}
	}
}

func TestComputerDownloadFailureLeavesNoDestination(t *testing.T) {
	for _, kind := range []string{"non200", "directory", "interrupted", "existing", "cancel"} {
		t.Run(kind, func(t *testing.T) {
			_, svc, p, _ := computerParityFixture(t, func(w http.ResponseWriter, r *http.Request) {
				if kind == "non200" {
					http.Error(w, "no", 403)
					return
				}
				if kind == "directory" {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte("{}"))
					return
				}
				w.Header().Set("Content-Type", "application/octet-stream")
				if kind == "interrupted" {
					w.Header().Set("Content-Length", strconv.Itoa(100))
				}
				_, _ = w.Write([]byte("short"))
			})
			path := filepath.Join(p.RepoPath, "out")
			if kind == "existing" {
				require.NoError(t, os.WriteFile(path, []byte("original"), 0600))
			}
			ctx := testOrgContext(t)
			if kind == "cancel" {
				c, cancel := context.WithCancel(ctx)
				cancel()
				ctx = c
			}
			_, err := svc.transfer(ctx, p.ID, "from_computer", "out", "source")
			require.Error(t, err)
			if kind == "existing" {
				data, err := os.ReadFile(path)
				require.NoError(t, err)
				require.True(t, bytes.Equal(data, []byte("original")))
			} else {
				entries, err := os.ReadDir(p.RepoPath)
				require.NoError(t, err)
				require.Empty(t, entries)
			}
		})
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
