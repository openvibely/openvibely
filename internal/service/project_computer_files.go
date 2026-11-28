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

// exchangeComputerFile owns the /files response, including closing it. The caller
// supplies a normalized path relative to Files and retains source/destination
// validation and publication. A reader keeps upload preparation outside transport.
func (s *ProjectComputerService) exchangeComputerFile(ctx context.Context, conn ComputerConnection, method, path string, body io.Reader) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, conn.Endpoint+"/files?path="+url.QueryEscape("Files/"+path), body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+conn.Token)
	res, err := s.client.Do(req)
	if err != nil {
		return nil, errComputerFileRequest
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, errComputerFileStatus
	}
	if method == http.MethodPut {
		return nil, nil
	}
	if !strings.HasPrefix(res.Header.Get("Content-Type"), "application/octet-stream") {
		return nil, errComputerFileDirectory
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
