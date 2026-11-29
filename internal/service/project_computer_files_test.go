package service

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

type computerFileRoundTripper func(*http.Request) (*http.Response, error)

func (f computerFileRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type computerFileTestBody struct {
	io.Reader
	closes int
	read   int64
}

func (b *computerFileTestBody) Close() error { b.closes++; return nil }
func (b *computerFileTestBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	b.read += int64(n)
	return n, err
}

type computerFileReadError struct{}

func (computerFileReadError) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func TestComputerFileExchangeResponses(t *testing.T) {
	for _, tc := range []struct {
		name      string
		size      int
		status    int
		media     string
		readError bool
		want      string
	}{
		{name: "empty", status: 200, media: "application/octet-stream"},
		{name: "exact limit", size: computerTransferLimit, status: 200, media: "application/octet-stream; charset=binary"},
		{name: "limit plus one", size: computerTransferLimit + 1, status: 200, media: "application/octet-stream", want: "file exceeds 25 MB"},
		{name: "bounded overflow", size: computerTransferLimit + 2, status: 200, media: "application/octet-stream", want: "file exceeds 25 MB"},
		{name: "destination exists", status: 409, want: errComputerFileStatus.Error()},
		{name: "directory", status: 200, media: "application/json", want: errComputerFileDirectory.Error()},
		{name: "read failure", status: 200, media: "application/octet-stream", readError: true, want: io.ErrUnexpectedEOF.Error()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := bytes.Repeat([]byte{0xff}, tc.size)
			body := &computerFileTestBody{Reader: bytes.NewReader(payload)}
			if tc.readError {
				body.Reader = computerFileReadError{}
			}
			svc := &ProjectComputerService{client: &http.Client{Transport: computerFileRoundTripper(func(r *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: tc.status, Header: http.Header{"Content-Type": {tc.media}}, Body: body}, nil
			})}}
			got, err := svc.exchangeComputerFile(t.Context(), ComputerConnection{Endpoint: "http://computer"}, http.MethodGet, "test", nil)
			if tc.want != "" {
				require.EqualError(t, err, tc.want)
				require.Nil(t, got)
			} else {
				require.NoError(t, err)
				require.Equal(t, payload, got)
			}
			require.Equal(t, 1, body.closes)
			require.LessOrEqual(t, body.read, int64(computerTransferLimit+1))
		})
	}
}

func TestComputerFileExchangeWire(t *testing.T) {
	for _, size := range []int{0, computerTransferLimit} {
		payload := bytes.Repeat([]byte{0, 0xff, 42, 13}, size/4)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, "/files", r.URL.Path)
			require.Equal(t, "Files/folder/a +&#?%.bin", r.URL.Query().Get("path"))
			require.Equal(t, "Bearer secret", r.Header.Get("Authorization"))
			if r.Method == http.MethodPut {
				got, err := io.ReadAll(r.Body)
				require.NoError(t, err)
				require.Equal(t, payload, got)
			} else {
				require.Equal(t, http.MethodGet, r.Method)
				w.Header().Set("Content-Type", "application/octet-stream")
				_, _ = w.Write(payload)
			}
		}))
		svc := &ProjectComputerService{client: server.Client()}
		conn := ComputerConnection{Endpoint: server.URL, Token: "secret"}
		_, err := svc.exchangeComputerFile(t.Context(), conn, http.MethodPut, "folder/a +&#?%.bin", bytes.NewReader(payload))
		require.NoError(t, err)
		got, err := svc.exchangeComputerFile(t.Context(), conn, http.MethodGet, "folder/a +&#?%.bin", nil)
		require.NoError(t, err)
		require.Equal(t, payload, got)
		server.Close()
	}
}

func TestComputerFileExchangeUploadAndCancellation(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodPut} {
		t.Run(method, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			svc := &ProjectComputerService{client: &http.Client{Transport: computerFileRoundTripper(func(r *http.Request) (*http.Response, error) {
				cancel()
				<-r.Context().Done()
				return nil, r.Context().Err()
			})}}
			_, err := svc.exchangeComputerFile(ctx, ComputerConnection{Endpoint: "http://computer"}, method, "file", bytes.NewReader(nil))
			require.ErrorIs(t, err, errComputerFileRequest)
			require.ErrorIs(t, ctx.Err(), context.Canceled)
		})
	}
	for _, status := range []int{200, 409} {
		body := &computerFileTestBody{Reader: computerFileReadError{}}
		svc := &ProjectComputerService{client: &http.Client{Transport: computerFileRoundTripper(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: status, Body: body}, nil
		})}}
		_, err := svc.exchangeComputerFile(t.Context(), ComputerConnection{Endpoint: "http://computer"}, http.MethodPut, "file", bytes.NewReader(nil))
		if status == 200 {
			require.NoError(t, err)
		} else {
			require.ErrorIs(t, err, errComputerFileStatus)
		}
		require.Equal(t, 1, body.closes)
		require.Zero(t, body.read)
	}
}
