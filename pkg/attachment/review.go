package attachment

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
)

const MaxReviewBytes = 16 << 20

// DecodeReviewMedia uses the same size and type checks for review and upload.
func DecodeReviewMedia(encoded string) (Prepared, error) {
	invalid := errors.New("invalid review media")
	if len(encoded) > base64.StdEncoding.EncodedLen(MaxReviewBytes) {
		return Prepared{}, invalid
	}
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return Prepared{}, invalid
	}
	return PrepareReviewMedia(data)
}

func PrepareReviewMedia(data []byte) (Prepared, error) {
	invalid := errors.New("invalid review media")
	if len(data) > MaxReviewBytes {
		return Prepared{}, invalid
	}
	media := http.DetectContentType(data)
	ext := map[string]string{"image/jpeg": ".jpg", "image/png": ".png", "video/mp4": ".mp4"}[media]
	if ext == "" {
		return Prepared{}, invalid
	}
	return Prepared{FileName: "media" + ext, MediaType: media, Data: data}, nil
}

func ReviewDigest(data []byte) string { return fmt.Sprintf("sha256:%x", sha256.Sum256(data)) }

func AlertDir(root, id string) string {
	if root == "" || len(id) != 32 {
		return ""
	}
	if _, err := hex.DecodeString(id); err != nil {
		return ""
	}
	return filepath.Join(root, "alerts", id)
}
