package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
)

const computerTransferLimit = 25 << 20

var (
	errComputerFileRequest   = errors.New("computer transfer failed")
	errComputerFileStatus    = errors.New("computer transfer failed; check paths and choose a new destination filename")
	errComputerFileDirectory = errors.New("choose a file, not a directory")
)

// openComputerFile validates the shared /files transport response. On success,
// the caller owns its body, allowing task transfers to stream directly to disk.
func (s *ProjectComputerService) openComputerFile(ctx context.Context, conn ComputerConnection, method, path string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, conn.Endpoint+"/files?path="+url.QueryEscape("Files/"+path), body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+conn.Token)
	res, err := s.client.Do(req)
	if err != nil {
		return nil, errComputerFileRequest
	}
	if res.StatusCode != http.StatusOK {
		res.Body.Close()
		return nil, errComputerFileStatus
	}
	if method != http.MethodPut && !strings.HasPrefix(res.Header.Get("Content-Type"), "application/octet-stream") {
		res.Body.Close()
		return nil, errComputerFileDirectory
	}
	return res, nil
}

// exchangeComputerFile retains buffered attachment publication. Task file
// transfers use openComputerFile instead so they never retain the whole payload.
func (s *ProjectComputerService) exchangeComputerFile(ctx context.Context, conn ComputerConnection, method, path string, body io.Reader) ([]byte, error) {
	res, err := s.openComputerFile(ctx, conn, method, path, body)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if method == http.MethodPut {
		return nil, nil
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, computerTransferLimit+1))
	if err != nil {
		return nil, err
	}
	if len(data) > computerTransferLimit {
		return nil, errors.New("file exceeds 25 MB")
	}
	return data, nil
}
