package connectors

import "testing"

func TestMailFilesRefusesAFileWithNoContent(t *testing.T) {
	cases := []struct {
		name    string
		file    map[string]any
		wantErr bool
	}{
		{name: "a file", file: map[string]any{"filename": "a.pdf", "content_base64": "JVBERg=="}},
		{name: "a Drive record names its file name", file: map[string]any{"name": "a.pdf", "content_base64": "JVBERg=="}},
		{name: "a file read without its content", file: map[string]any{"name": "a.pdf"}, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			files, err := MailFiles(map[string]any{"attachments": []any{tc.file}}, "attachments")
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, want error %v", err, tc.wantErr)
			}
			if !tc.wantErr && files[0].Name != "a.pdf" {
				t.Fatalf("name = %q", files[0].Name)
			}
		})
	}
}
