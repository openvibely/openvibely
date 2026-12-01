package handler

import (
	"path/filepath"
	"strings"
)

// uploadedFileMediaType prefers a known extension over the declared upload type.
func uploadedFileMediaType(filename, declaredType string) string {
	mediaType := declaredType
	if known, ok := allowedFileExtensions[strings.ToLower(filepath.Ext(filename))]; ok {
		mediaType = known
	}
	if mediaType == "" {
		mediaType = "application/octet-stream"
	}
	return mediaType
}
