package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/openvibely/openvibely/internal/computertransfer"
)

const computerTransferLimit = 25 << 20

func safeTransferPath(path string) bool {
	if !filepath.IsLocal(path) || path == "." {
		return false
	}
	for _, part := range strings.Split(filepath.ToSlash(filepath.Clean(path)), "/") {
		if strings.HasPrefix(part, ".") {
			return false
		}
	}
	return true
}

// Called under the task's desktop reservation. Paths stay inside the current worktree and Files.
func (s *ProjectComputerService) transfer(ctx context.Context, id, direction, local, remote string) (string, error) {
	if !safeTransferPath(local) || !safeTransferPath(remote) {
		return "", errors.New("choose relative file paths without hidden directories")
	}
	base, err := s.repo.TransferRoot(ctx, id)
	if err != nil || base == "" {
		return "", errors.New("task has no project directory")
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return "", errors.New("task directory unavailable")
	}
	defer root.Close()
	conn, err := s.Connection(ctx, id)
	if err != nil {
		return "", err
	}
	target := conn.Endpoint + "/files?path=" + url.QueryEscape("Files/"+filepath.ToSlash(remote))
	var body io.Reader
	var upload *computertransfer.UploadBody
	method := http.MethodGet
	if direction == "to_computer" {
		file, err := openComputerTransferSource(root, local)
		if err != nil {
			return "", err
		}
		defer file.Close()
		info, err := file.Stat()
		if err != nil || !info.Mode().IsRegular() || info.Size() > computerTransferLimit {
			return "", errors.New("choose a regular file up to 25 MB")
		}
		upload = computertransfer.Upload(ctx, file, computerTransferLimit)
		defer upload.Close()
		body = upload
		method = http.MethodPut
	} else if direction != "from_computer" {
		return "", errors.New("invalid transfer direction")
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+conn.Token)
	res, err := s.client.Do(req)
	if upload != nil {
		// An early response must also release the source and fail the upload.
		_ = upload.Close()
		uploadErr := upload.Err()
		if uploadErr != nil {
			if res != nil {
				res.Body.Close()
			}
			return "", uploadErr
		}
	}
	if err != nil {
		return "", errors.New("computer transfer failed")
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return "", errors.New("computer transfer failed; check paths and choose a new destination filename")
	}
	if direction == "from_computer" {
		if !strings.HasPrefix(res.Header.Get("Content-Type"), "application/octet-stream") {
			return "", errors.New("choose a file, not a directory")
		}

		if err = root.MkdirAll(filepath.Dir(local), 0700); err != nil {
			return "", err
		}
		if _, err = computertransfer.Receive(ctx, root, local, res.Body, computerTransferLimit, nil); err != nil {
			return "", err
		}
	}
	return "File transferred", nil
}

// Check before opening to avoid touching special files, then recheck the opened
// descriptor. Nonblocking open on Unix also protects against FIFO replacement
// between the initial stat and open.
func openComputerTransferSource(root *os.Root, path string) (*os.File, error) {
	info, err := root.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > computerTransferLimit {
		return nil, errors.New("choose a regular file up to 25 MB")
	}
	f, err := openComputerTransferFile(root, path)
	if err != nil {
		return nil, err
	}
	opened, err := f.Stat()
	if err != nil || !opened.Mode().IsRegular() || opened.Size() > computerTransferLimit || !os.SameFile(info, opened) {
		f.Close()
		return nil, errors.New("choose an unchanged regular file up to 25 MB")
	}
	return f, nil
}
