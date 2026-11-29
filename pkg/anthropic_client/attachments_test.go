package anthropicclient

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMediaTypeFromExtension(t *testing.T) {
	tests := []struct {
		name     string
		filename string
		want     string
	}{
		{"PNG image", "test.png", "image/png"},
		{"JPEG image", "test.jpg", "image/jpeg"},
		{"JPEG image alt", "test.jpeg", "image/jpeg"},
		{"GIF image", "test.gif", "image/gif"},
		{"WebP image", "test.webp", "image/webp"},
		{"PDF uses a file reference", "test.pdf", ""},
		{"Text file", "test.txt", "text/plain"},
		{"Go file", "test.go", "text/x-go"},
		{"Python file", "test.py", "text/x-python"},
		{"JavaScript file", "test.js", "text/javascript"},
		{"Markdown file", "test.md", "text/markdown"},
		{"Unknown", "test.xyz", ""},
		{"No extension", "test", ""},
		{"Case insensitive", "TEST.PNG", "image/png"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := MediaTypeFromExtension(tt.filename)
			if got != tt.want {
				t.Errorf("MediaTypeFromExtension(%q) = %q, want %q", tt.filename, got, tt.want)
			}
		})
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
		{"image/webp", true},
		{"application/pdf", false},
		{"text/plain", false},
		{"application/octet-stream", false},
		{"", false},
	}

	for _, tt := range tests {
		t.Run(tt.mediaType, func(t *testing.T) {
			got := IsImageMediaType(tt.mediaType)
			if got != tt.want {
				t.Errorf("IsImageMediaType(%q) = %v, want %v", tt.mediaType, got, tt.want)
			}
		})
	}
}

func TestNewFileAttachment(t *testing.T) {
	// Create temp file with test content
	tmpDir := t.TempDir()
	testFile := filepath.Join(tmpDir, "test.txt")
	testContent := []byte("Hello, World!")
	if err := os.WriteFile(testFile, testContent, 0644); err != nil {
		t.Fatalf("Failed to create test file: %v", err)
	}

	att, err := NewFileAttachment(testFile)
	if err != nil {
		t.Fatalf("NewFileAttachment() error = %v", err)
	}

	if att.FileName != "test.txt" {
		t.Errorf("FileName = %q, want %q", att.FileName, "test.txt")
	}
	if att.MediaType != "text/plain" {
		t.Errorf("MediaType = %q, want %q", att.MediaType, "text/plain")
	}
	if att.FilePath != testFile {
		t.Errorf("FilePath = %q, want %q", att.FilePath, testFile)
	}
	// NewFileAttachment does not eagerly load data
	if att.Data != nil {
		t.Error("Data should be nil (lazy loading), got non-nil")
	}
}

func TestNewFileAttachment_NonExistent(t *testing.T) {
	_, err := NewFileAttachment("/nonexistent/file.txt")
	if err == nil {
		t.Error("NewFileAttachment() expected error for non-existent file, got nil")
	}
}

func TestNewFileAttachment_UnsupportedType(t *testing.T) {
	tmpDir := t.TempDir()
	testFile := filepath.Join(tmpDir, "test.xyz")
	if err := os.WriteFile(testFile, []byte("data"), 0644); err != nil {
		t.Fatalf("Failed to create test file: %v", err)
	}

	_, err := NewFileAttachment(testFile)
	if err == nil {
		t.Error("NewFileAttachment() expected error for unsupported file type, got nil")
	}
	if _, ok := err.(*UnsupportedFileTypeError); !ok {
		t.Errorf("expected UnsupportedFileTypeError, got %T: %v", err, err)
	}
}

func TestNewFileAttachmentFromBytes(t *testing.T) {
	data := []byte("Hello, World!")
	att, err := NewFileAttachmentFromBytes("test.txt", "text/plain", data)
	if err != nil {
		t.Fatalf("NewFileAttachmentFromBytes() error = %v", err)
	}

	if att.FileName != "test.txt" {
		t.Errorf("FileName = %q, want %q", att.FileName, "test.txt")
	}
	if att.MediaType != "text/plain" {
		t.Errorf("MediaType = %q, want %q", att.MediaType, "text/plain")
	}
	if string(att.Data) != "Hello, World!" {
		t.Errorf("Data = %q, want %q", string(att.Data), "Hello, World!")
	}
}

func TestNewFileAttachmentFromBytes_EmptyData(t *testing.T) {
	_, err := NewFileAttachmentFromBytes("test.txt", "text/plain", nil)
	if err == nil {
		t.Error("NewFileAttachmentFromBytes() expected error for empty data, got nil")
	}
}

func TestNewFileAttachmentFromBytes_EmptyName(t *testing.T) {
	_, err := NewFileAttachmentFromBytes("", "text/plain", []byte("data"))
	if err == nil {
		t.Error("NewFileAttachmentFromBytes() expected error for empty name, got nil")
	}
}

func TestToContentBlock_TextFile(t *testing.T) {
	att := &FileAttachment{
		FileName:  "test.txt",
		MediaType: "text/plain",
		Data:      []byte("Hello"),
	}

	block, err := att.toContentBlock()
	if err != nil {
		t.Fatalf("toContentBlock() error = %v", err)
	}

	if block["type"] != "text" {
		t.Errorf("type = %v, want 'text'", block["type"])
	}
	text, ok := block["text"].(string)
	if !ok {
		t.Fatal("text field not a string")
	}
	if text != "--- File: test.txt ---\nHello\n--- End of test.txt ---" {
		t.Errorf("text = %q", text)
	}
}

func TestToContentBlock_TextFileTooLarge(t *testing.T) {
	largeData := make([]byte, 101*1024) // > 100KB
	att := &FileAttachment{
		FileName:  "large.txt",
		MediaType: "text/plain",
		Data:      largeData,
	}

	_, err := att.toContentBlock()
	if err == nil {
		t.Error("toContentBlock() expected error for text file exceeding 100KB, got nil")
	}
}

func TestToContentBlock_Image(t *testing.T) {
	att := &FileAttachment{
		FileName:  "test.png",
		MediaType: "image/png",
		Data:      []byte("fake png data"),
	}

	block, err := att.toContentBlock()
	if err != nil {
		t.Fatalf("toContentBlock() error = %v", err)
	}

	if block["type"] != "image" {
		t.Errorf("type = %v, want 'image'", block["type"])
	}
	source, ok := block["source"].(map[string]interface{})
	if !ok {
		t.Fatal("source field not a map")
	}
	if source["type"] != "base64" {
		t.Errorf("source.type = %v, want 'base64'", source["type"])
	}
	if source["media_type"] != "image/png" {
		t.Errorf("source.media_type = %v, want 'image/png'", source["media_type"])
	}
	if source["data"] != "ZmFrZSBwbmcgZGF0YQ==" {
		t.Errorf("source.data = %v, want base64 encoded image bytes", source["data"])
	}
}

func TestToContentBlockRejectsPDFBytes(t *testing.T) {
	att := &FileAttachment{FileName: "test.pdf", MediaType: "application/pdf", Data: []byte("%PDF-binary")}
	block, err := att.toContentBlock()
	if err == nil || block != nil {
		t.Fatalf("PDF bytes must not become image, document, or text input: %#v %v", block, err)
	}
}

func TestBuildContentBlocks(t *testing.T) {
	tests := []struct {
		name        string
		message     string
		attachments []*FileAttachment
		wantLen     int
		wantErr     bool
	}{
		{
			name:        "Text only",
			message:     "Hello",
			attachments: nil,
			wantLen:     1, // Just text block
		},
		{
			name:    "Text with image",
			message: "Look at this",
			attachments: []*FileAttachment{
				{FileName: "test.png", MediaType: "image/png", Data: []byte("fake")},
			},
			wantLen: 2, // Text + image
		},
		{
			name:    "PDF bytes rejected",
			message: "Read this",
			attachments: []*FileAttachment{
				{FileName: "test.pdf", MediaType: "application/pdf", Data: []byte("fake")},
			},
			wantErr: true,
		},
		{
			name:    "Text with multiple attachments",
			message: "Check these",
			attachments: []*FileAttachment{
				{FileName: "1.png", MediaType: "image/png", Data: []byte("fake1")},
				{FileName: "2.jpg", MediaType: "image/jpeg", Data: []byte("fake2")},
			},
			wantLen: 3, // Text + 2 images
		},
		{
			name:        "Empty message no attachments",
			message:     "",
			attachments: nil,
			wantLen:     0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			blocks, err := buildContentBlocks(tt.message, tt.attachments)
			if (err != nil) != tt.wantErr {
				t.Errorf("buildContentBlocks() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if len(blocks) != tt.wantLen {
				t.Errorf("buildContentBlocks() returned %d blocks, want %d", len(blocks), tt.wantLen)
				return
			}

			// First block should be text when message is non-empty
			if tt.message != "" && len(blocks) > 0 {
				if blocks[0]["type"] != "text" {
					t.Errorf("First block type = %v, want 'text'", blocks[0]["type"])
				}
			}
		})
	}
}

func TestIsSupportedFileType(t *testing.T) {
	tests := []struct {
		filename string
		want     bool
	}{
		{"test.png", true},
		{"test.go", true},
		{"test.pdf", false},
		{"test.bmp", false},
		{"test.xyz", false},
		{"test", false},
	}

	for _, tt := range tests {
		t.Run(tt.filename, func(t *testing.T) {
			got := IsSupportedFileType(tt.filename)
			if got != tt.want {
				t.Errorf("IsSupportedFileType(%q) = %v, want %v", tt.filename, got, tt.want)
			}
		})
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
		t.Run(tt.mediaType, func(t *testing.T) {
			got := IsTextMediaType(tt.mediaType)
			if got != tt.want {
				t.Errorf("IsTextMediaType(%q) = %v, want %v", tt.mediaType, got, tt.want)
			}
		})
	}
}

func TestInlineTextMediaSerialization(t *testing.T) {
	for _, mediaType := range []string{"text/plain", "text/markdown", "application/json", "application/x-ndjson", "application/octet-stream"} {
		t.Run(mediaType, func(t *testing.T) {
			att := &FileAttachment{FileName: "sample", MediaType: mediaType, Data: []byte("{\"value\": \"hello\"}\n")}
			content, err := att.toContentBlock()
			if mediaType == "application/x-ndjson" || mediaType == "application/octet-stream" {
				if content != nil || err == nil || err.Error() != "unsupported attachment media type \""+mediaType+"\"" {
					t.Fatalf("unsupported media: content = %#v, error = %v", content, err)
				}
				return
			}
			want := "--- File: sample ---\n{\"value\": \"hello\"}\n\n--- End of sample ---"
			if err != nil || len(content) != 2 || content["type"] != "text" || content["text"] != want {
				t.Fatalf("content = %#v, error = %v; want text with %q", content, err, want)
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
			block, err := att.toContentBlock()
			if err != nil || len(block) != 2 || block["type"] != "text" || block["text"] != tt.want {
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
		block, err := att.toContentBlock()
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
	block, err := att.toContentBlock()
	if err != nil || block["text"] != "--- File: display name.txt ---\ndisk contents\n--- End of display name.txt ---" {
		t.Fatalf("disk block = %#v, error = %v", block, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := att.toContentBlock(); err == nil {
		t.Fatal("expected missing file error")
	}
	att.Data = []byte{}
	block, err = att.toContentBlock()
	if err != nil || block["text"] != "--- File: display name.txt ---\n\n--- End of display name.txt ---" {
		t.Fatalf("in-memory data did not take precedence: %#v, %v", block, err)
	}
}
