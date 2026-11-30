package attachment

import "testing"

func TestFormatText(t *testing.T) {
	for _, tt := range []struct{ name, filename, data, want string }{
		{"ordinary", "notes.txt", "hello\n", "--- File: notes.txt ---\nhello\n\n--- End of notes.txt ---"},
		{"empty", "empty.txt", "", "--- File: empty.txt ---\n\n--- End of empty.txt ---"},
		{"unicode and spaces", "日本語 notes.txt", " café 世界\n\"<>&\" ", "--- File: 日本語 notes.txt ---\n café 世界\n\"<>&\" \n--- End of 日本語 notes.txt ---"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := FormatText(tt.filename, []byte(tt.data)); got != tt.want {
				t.Fatalf("FormatText = %q, want %q", got, tt.want)
			}
		})
	}
}
