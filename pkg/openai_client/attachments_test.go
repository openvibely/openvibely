package openaiclient

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMediaTypeFromExtension(t *testing.T) {
	tests := []struct {
		filename string
		want     string
	}{
		{"image.png", "image/png"},
		{"photo.jpg", "image/jpeg"},
		{"photo.jpeg", "image/jpeg"},
		{"anim.gif", "image/gif"},
		{"image.webp", "image/webp"},
		{"bitmap.bmp", "image/bmp"},
		{"code.go", "text/x-go"},
		{"code.py", "text/x-python"},
		{"code.js", "text/javascript"},
		{"code.ts", "text/typescript"},
		{"code.rs", "text/x-rust"},
		{"code.rb", "text/x-ruby"},
		{"code.java", "text/x-java"},
		{"code.c", "text/x-c"},
		{"code.cpp", "text/x-c++"},
		{"readme.md", "text/markdown"},
		{"data.json", "application/json"},
		{"config.yaml", "text/yaml"},
		{"config.yml", "text/yaml"},
		{"data.csv", "text/csv"},
		{"notes.txt", "text/plain"},
		{"script.sh", "text/x-sh"},
		{"query.sql", "text/x-sql"},
		{"unknown.xyz", ""},
		{"binary.exe", ""},
	}

	for _, tt := range tests {
		got := MediaTypeFromExtension(tt.filename)
		if got != tt.want {
			t.Errorf("MediaTypeFromExtension(%q) = %q, want %q", tt.filename, got, tt.want)
		}
	}
}

func TestIsImageMediaType(t *testing.T) {
	tests := []struct {
		mediaType string
		want      bool
	}{
		{"image/png", true},
		{"image/jpeg", true},
		{"image/gif", true},
		{"text/plain", false},
		{"application/json", false},
		{"", false},
	}

	for _, tt := range tests {
		got := IsImageMediaType(tt.mediaType)
		if got != tt.want {
			t.Errorf("IsImageMediaType(%q) = %v, want %v", tt.mediaType, got, tt.want)
		}
	}
}

func TestIsTextMediaType(t *testing.T) {
	tests := []struct {
		mediaType string
		want      bool
	}{
		{"text/plain", true},
		{"text/markdown", true},
		{"text/x-go", true},
		{"text/", true},
		{"text/plain; charset=utf-8", true},
		{"application/json", true},
		{"image/png", false},
		{"application/pdf", false},
		{"application/x-ndjson", false},
		{"application/octet-stream", false},
		{"application/json; charset=utf-8", false},
		{"application/ld+json", false},
		{"Text/plain", false},
		{" text/plain", false},
		{"application/json ", false},
		{"", false},
	}

	for _, tt := range tests {
		got := IsTextMediaType(tt.mediaType)
		if got != tt.want {
			t.Errorf("IsTextMediaType(%q) = %v, want %v", tt.mediaType, got, tt.want)
		}
	}
}

func TestIsSupportedFileType(t *testing.T) {
	tests := []struct {
		filename string
		want     bool
	}{
		{"image.png", true},
		{"code.go", true},
		{"readme.md", true},
		{"data.json", true},
		{"binary.exe", false},
		{"doc.pdf", false},
		{"archive.zip", false},
	}

	for _, tt := range tests {
		got := IsSupportedFileType(tt.filename)
		if got != tt.want {
			t.Errorf("IsSupportedFileType(%q) = %v, want %v", tt.filename, got, tt.want)
		}
	}
}

func TestNewFileAttachment(t *testing.T) {
	dir := t.TempDir()

	t.Run("image file", func(t *testing.T) {
		path := filepath.Join(dir, "test.png")
		os.WriteFile(path, []byte("PNG data"), 0644)
		att, err := NewFileAttachment(path)
		if err != nil {
			t.Fatal(err)
		}
		if att.MediaType != "image/png" {
			t.Errorf("MediaType = %q, want image/png", att.MediaType)
		}
		if att.FileName != "test.png" {
			t.Errorf("FileName = %q", att.FileName)
		}
	})

	t.Run("text file", func(t *testing.T) {
		path := filepath.Join(dir, "main.go")
		os.WriteFile(path, []byte("package main\n"), 0644)
		att, err := NewFileAttachment(path)
		if err != nil {
			t.Fatal(err)
		}
		if att.MediaType != "text/x-go" {
			t.Errorf("MediaType = %q, want text/x-go", att.MediaType)
		}
	})

	t.Run("unsupported type", func(t *testing.T) {
		path := filepath.Join(dir, "binary.exe")
		os.WriteFile(path, []byte("MZ"), 0644)
		_, err := NewFileAttachment(path)
		if err == nil {
			t.Fatal("expected error for unsupported type")
		}
		var ute *UnsupportedFileTypeError
		if !isUnsupportedFileTypeError(err) {
			t.Errorf("expected UnsupportedFileTypeError, got %T: %v", err, err)
		}
		_ = ute
	})

	t.Run("missing file", func(t *testing.T) {
		_, err := NewFileAttachment(filepath.Join(dir, "nonexistent.txt"))
		if err == nil {
			t.Fatal("expected error for missing file")
		}
	})

	t.Run("directory", func(t *testing.T) {
		_, err := NewFileAttachment(dir)
		if err == nil {
			t.Fatal("expected error for directory")
		}
	})
}

func isUnsupportedFileTypeError(err error) bool {
	_, ok := err.(*UnsupportedFileTypeError)
	return ok
}

func TestNewFileAttachment_LegacyImageExtensionFallback(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "legacy.gif")
	if err := os.WriteFile(path, []byte("GIF data"), 0600); err != nil {
		t.Fatal(err)
	}

	mediaType, hadMapping := supportedMediaTypes[".gif"]
	delete(supportedMediaTypes, ".gif")
	defer func() {
		if hadMapping {
			supportedMediaTypes[".gif"] = mediaType
		}
	}()

	attachment, err := NewFileAttachment(path)
	if err != nil {
		t.Fatal(err)
	}
	if attachment.MediaType != "image/gif" {
		t.Errorf("MediaType = %q, want image/gif", attachment.MediaType)
	}
}

func TestNewFileAttachmentFromBytes(t *testing.T) {
	t.Run("basic", func(t *testing.T) {
		att, err := NewFileAttachmentFromBytes("test.png", "image/png", []byte("PNG data"))
		if err != nil {
			t.Fatal(err)
		}
		if att.FileName != "test.png" || att.MediaType != "image/png" {
			t.Errorf("att = %+v", att)
		}
	})

	t.Run("auto-detect media type", func(t *testing.T) {
		att, err := NewFileAttachmentFromBytes("main.go", "", []byte("package main"))
		if err != nil {
			t.Fatal(err)
		}
		if att.MediaType != "text/x-go" {
			t.Errorf("MediaType = %q", att.MediaType)
		}
	})

	t.Run("empty data", func(t *testing.T) {
		_, err := NewFileAttachmentFromBytes("test.txt", "text/plain", nil)
		if err == nil {
			t.Error("expected error for empty data")
		}
	})

	t.Run("empty filename", func(t *testing.T) {
		_, err := NewFileAttachmentFromBytes("", "text/plain", []byte("data"))
		if err == nil {
			t.Error("expected error for empty filename")
		}
	})
}

func TestToInputContent_Image(t *testing.T) {
	att := &FileAttachment{
		FileName:  "test.png",
		MediaType: "image/png",
		Data:      []byte("fake-png-data"),
	}

	content, err := att.toInputContent()
	if err != nil {
		t.Fatal(err)
	}
	if content["type"] != "input_image" {
		t.Errorf("type = %v, want input_image", content["type"])
	}
	imageURL, ok := content["image_url"].(string)
	if !ok || imageURL != "data:image/png;base64,ZmFrZS1wbmctZGF0YQ==" {
		t.Errorf("image_url = %v", content["image_url"])
	}
	if content["detail"] != "auto" {
		t.Errorf("detail = %v, want auto", content["detail"])
	}
}

func TestToInputContent_TextFile(t *testing.T) {
	att := &FileAttachment{
		FileName:  "main.go",
		MediaType: "text/x-go",
		Data:      []byte("package main\nfunc main() {}\n"),
	}

	content, err := att.toInputContent()
	if err != nil {
		t.Fatal(err)
	}
	if content["type"] != "input_text" {
		t.Errorf("type = %v, want input_text", content["type"])
	}
	text, ok := content["text"].(string)
	if !ok {
		t.Fatal("text not a string")
	}
	if text != "--- File: main.go ---\npackage main\nfunc main() {}\n\n--- End of main.go ---" {
		t.Errorf("text = %q", text)
	}
}

func TestToInputContent_TextFileFromDisk(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "hello.go")
	os.WriteFile(path, []byte("package hello\n"), 0644)

	att := &FileAttachment{
		FileName:  "hello.go",
		MediaType: "text/x-go",
		FilePath:  path,
	}

	content, err := att.toInputContent()
	if err != nil {
		t.Fatal(err)
	}
	if content["type"] != "input_text" {
		t.Errorf("type = %v", content["type"])
	}
	text := content["text"].(string)
	if !strings.Contains(text, "package hello") {
		t.Errorf("text = %q", text)
	}
}

func TestLoadData_ReadErrorContext(t *testing.T) {
	missingPath := filepath.Join(t.TempDir(), "missing.txt")
	att := &FileAttachment{FileName: "missing.txt", FilePath: missingPath}
	_, err := att.loadData()
	if err == nil || !strings.Contains(err.Error(), "read attachment "+missingPath+":") {
		t.Fatalf("loadData error = %v, want path context", err)
	}
}

func TestToInputContent_UnsupportedMediaType(t *testing.T) {
	att := &FileAttachment{
		FileName:  "doc.pdf",
		MediaType: "application/zip",
		Data:      []byte("PDF data"),
	}
	_, err := att.toInputContent()
	if err == nil {
		t.Error("expected error for unsupported media type")
	}
}

func TestSupportedExtensions(t *testing.T) {
	exts := SupportedExtensions()
	if len(exts) == 0 {
		t.Fatal("expected at least one supported extension")
	}

	// Check a few key ones
	found := make(map[string]bool)
	for _, ext := range exts {
		found[ext] = true
	}
	for _, required := range []string{".png", ".go", ".py", ".json", ".md"} {
		if !found[required] {
			t.Errorf("missing required extension: %s", required)
		}
	}
}

func TestUnsupportedFileTypeError_Message(t *testing.T) {
	err := &UnsupportedFileTypeError{FileName: "test.exe", Extension: ".exe"}
	msg := err.Error()
	if !strings.Contains(msg, "test.exe") || !strings.Contains(msg, ".exe") {
		t.Errorf("error message = %q", msg)
	}

	err2 := &UnsupportedFileTypeError{FileName: "noext", Extension: ""}
	msg2 := err2.Error()
	if !strings.Contains(msg2, "no extension") {
		t.Errorf("error message = %q", msg2)
	}
}

func TestImageDataURL(t *testing.T) {
	for _, tt := range []struct {
		name, mediaType string
		data            []byte
		want            string
	}{
		{"PNG signature", "image/png", []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, "data:image/png;base64,iVBORw0KGgo="},
		{"JPEG binary", "image/jpeg", []byte{0xff, 0xd8, 0xff}, "data:image/jpeg;base64,/9j/"},
		{"empty", "image/png", nil, "data:image/png;base64,"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := imageDataURL(tt.mediaType, tt.data); got != tt.want {
				t.Fatalf("imageDataURL = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestToInputContent_ImageLoadFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.png")
	att := &FileAttachment{FileName: "missing.png", MediaType: "image/png", FilePath: path}
	content, err := att.toInputContent()
	if content != nil || !errors.Is(err, os.ErrNotExist) || !strings.HasPrefix(err.Error(), "read attachment "+path+":") {
		t.Fatalf("toInputContent = %v, %v; want nil content and original read error", content, err)
	}
}

func TestInlineTextMediaSerialization(t *testing.T) {
	for _, mediaType := range []string{"text/plain", "text/markdown", "application/json", "application/x-ndjson", "application/octet-stream"} {
		t.Run(mediaType, func(t *testing.T) {
			att := &FileAttachment{FileName: "sample", MediaType: mediaType, Data: []byte("{\"value\": \"hello\"}\n")}
			content, err := att.toInputContent()
			if mediaType == "application/x-ndjson" || mediaType == "application/octet-stream" {
				if content != nil || err == nil || err.Error() != "unsupported attachment media type \""+mediaType+"\"" {
					t.Fatalf("unsupported media: content = %#v, error = %v", content, err)
				}
				return
			}
			want := "--- File: sample ---\n{\"value\": \"hello\"}\n\n--- End of sample ---"
			if err != nil || len(content) != 2 || content["type"] != "input_text" || content["text"] != want {
				t.Fatalf("content = %#v, error = %v; want input_text with %q", content, err, want)
			}
		})
	}
}

func TestTextAttachmentFormatting(t *testing.T) {
	for _, tt := range []struct{ name, filename, data, want string }{
		{"ordinary", "notes.txt", "hello\n", "--- File: notes.txt ---\nhello\n\n--- End of notes.txt ---"},
		{"empty", "empty.txt", "", "--- File: empty.txt ---\n\n--- End of empty.txt ---"},
		{"unicode and spaces", "日本語 notes.txt", " café 世界\n\"<>&\" ", "--- File: 日本語 notes.txt ---\n café 世界\n\"<>&\" \n--- End of 日本語 notes.txt ---"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			att := &FileAttachment{FileName: tt.filename, MediaType: "text/plain", Data: []byte(tt.data)}
			block, err := att.toInputContent()
			if err != nil || len(block) != 2 || block["type"] != "input_text" || block["text"] != tt.want {
				t.Fatalf("block = %#v, error = %v; want exact text %q", block, err, tt.want)
			}
		})
	}
}

func TestTextAttachmentLoadingAndLimit(t *testing.T) {
	for _, size := range []int{100 * 1024, 100*1024 + 1} {
		data := make([]byte, size)
		for i := range data {
			data[i] = 'x'
		}
		att := &FileAttachment{FileName: "limit.txt", MediaType: "text/plain", Data: data}
		block, err := att.toInputContent()
		if size > 100*1024 {
			if err == nil {
				t.Fatal("expected oversized text error")
			}
		} else if err != nil || block["text"] != "--- File: limit.txt ---\n"+string(data)+"\n--- End of limit.txt ---" {
			t.Fatalf("boundary text was rejected or changed: %v", err)
		}
	}
	path := filepath.Join(t.TempDir(), "on disk.txt")
	if err := os.WriteFile(path, []byte("disk contents"), 0600); err != nil {
		t.Fatal(err)
	}
	att := &FileAttachment{FileName: "display name.txt", MediaType: "text/plain", FilePath: path}
	block, err := att.toInputContent()
	if err != nil || block["text"] != "--- File: display name.txt ---\ndisk contents\n--- End of display name.txt ---" {
		t.Fatalf("disk block = %#v, error = %v", block, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := att.toInputContent(); err == nil {
		t.Fatal("expected missing file error")
	}
	att.Data = []byte{}
	block, err = att.toInputContent()
	if err != nil || block["text"] != "--- File: display name.txt ---\n\n--- End of display name.txt ---" {
		t.Fatalf("in-memory data did not take precedence: %#v, %v", block, err)
	}
}
