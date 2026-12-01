package handler

import "testing"

func TestUploadedFileMediaType(t *testing.T) {
	tests := []struct {
		name         string
		filename     string
		declaredType string
		want         string
	}{
		{"uppercase extension overrides generic type", "notes.MD", "application/octet-stream", "text/markdown"},
		{"known extension overrides incorrect type", "photo.png", "text/plain", "image/png"},
		{"known extension with empty type", "notes.md", "", "text/markdown"},
		{"unknown extension preserves declared type", "file.unknown", "application/x-custom", "application/x-custom"},
		{"missing extension preserves declared type", "file", "application/x-custom", "application/x-custom"},
		{"unknown extension defaults to binary", "file.unknown", "", "application/octet-stream"},
		{"missing extension defaults to binary", "file", "", "application/octet-stream"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := uploadedFileMediaType(tt.filename, tt.declaredType); got != tt.want {
				t.Errorf("uploadedFileMediaType(%q, %q) = %q, want %q", tt.filename, tt.declaredType, got, tt.want)
			}
		})
	}
}
