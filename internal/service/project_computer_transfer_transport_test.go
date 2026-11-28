package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/openvibely/openvibely/internal/testutil/transferbench"
	"github.com/stretchr/testify/require"
)

type transferRoundTrip func(*http.Request) (*http.Response, error)

func (f transferRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type transferCloseError struct{ io.Reader }

func (transferCloseError) Close() error { return errors.New("response close failure") }

type transferCancelReader struct {
	cancel context.CancelFunc
	sent   bool
}

func (r *transferCancelReader) Read(p []byte) (int, error) {
	if r.sent {
		return 0, io.EOF
	}
	r.sent = true
	r.cancel()
	return copy(p, "partial"), nil
}

func TestComputerTransferGrowAfterStat(t *testing.T) {
	_, svc, p, _ := computerParityFixture(t, func(http.ResponseWriter, *http.Request) {})
	path := filepath.Join(p.RepoPath, "payload")
	f, err := os.Create(path)
	require.NoError(t, err)
	require.NoError(t, f.Truncate(computerTransferLimit))
	require.NoError(t, f.Close())
	svc.client = &http.Client{Transport: transferRoundTrip(func(r *http.Request) (*http.Response, error) {
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0600)
		require.NoError(t, err)
		_, err = f.WriteString("x")
		require.NoError(t, err)
		require.NoError(t, f.Close())
		n, err := io.Copy(io.Discard, r.Body)
		require.LessOrEqual(t, n, int64(computerTransferLimit+1))
		require.Error(t, err)
		return nil, err
	})}
	_, err = svc.transfer(t.Context(), p.ID, "to_computer", "payload", "out")
	require.Error(t, err)
}

func TestComputerDownloadUntrustedLengthAndClose(t *testing.T) {
	for _, kind := range []string{"short header", "long header", "close", "cancel during read"} {
		t.Run(kind, func(t *testing.T) {
			_, svc, p, _ := computerParityFixture(t, func(http.ResponseWriter, *http.Request) {})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			svc.client = &http.Client{Transport: transferRoundTrip(func(r *http.Request) (*http.Response, error) {
				res := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/octet-stream"}}, ContentLength: 1, Body: io.NopCloser(io.LimitReader(transferbench.Pattern{}, computerTransferLimit+1))}
				switch kind {
				case "long header":
					res.ContentLength = computerTransferLimit + 100
				case "close":
					res.Body = transferCloseError{io.LimitReader(transferbench.Pattern{}, 10)}
				case "cancel during read":
					res.Body = io.NopCloser(&transferCancelReader{cancel: cancel})
				}
				return res, nil
			})}
			_, err := svc.transfer(ctx, p.ID, "from_computer", "out", "remote")
			require.Error(t, err)
			entries, err := os.ReadDir(p.RepoPath)
			require.NoError(t, err)
			require.Empty(t, entries)
		})
	}
}

func TestComputerUploadEarlyRejectionStopsProducer(t *testing.T) {
	_, svc, p, _ := computerParityFixture(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusForbidden) })
	path := filepath.Join(p.RepoPath, "payload")
	f, err := os.Create(path)
	require.NoError(t, err)
	require.NoError(t, f.Truncate(computerTransferLimit))
	require.NoError(t, f.Close())
	_, err = svc.transfer(t.Context(), p.ID, "to_computer", "payload", "out")
	require.Error(t, err)
}
