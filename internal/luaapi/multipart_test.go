package luaapi

import (
	"bytes"
	"fmt"
	"mime/multipart"
	"net/textproto"
	"strings"
	"testing"
	"unicode/utf8"
)

type mpPart struct {
	name, filename, ctype, data string
}

// buildMultipart writes a multipart/form-data body the way a browser would.
func buildMultipart(t testing.TB, parts []mpPart) (boundary string, body []byte) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for _, p := range parts {
		h := textproto.MIMEHeader{}
		disp := fmt.Sprintf(`form-data; name="%s"`, p.name)
		if p.filename != "" {
			disp += fmt.Sprintf(`; filename="%s"`, p.filename)
		}
		h.Set("Content-Disposition", disp)
		if p.ctype != "" {
			h.Set("Content-Type", p.ctype)
		}
		pw, err := w.CreatePart(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pw.Write([]byte(p.data)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return w.Boundary(), buf.Bytes()
}

func TestParseMultipartFieldsAndFiles(t *testing.T) {
	b, body := buildMultipart(t, []mpPart{
		{name: "title", data: "Hello"},
		{name: "photo", filename: "cat.png", ctype: "image/png", data: "\x89PNG-bytes"},
		{name: "note", data: ""},
	})
	m, err := ParseMultipart(b, body)
	if err != nil {
		t.Fatal(err)
	}
	if m.Fields["title"] != "Hello" {
		t.Errorf("title = %q", m.Fields["title"])
	}
	if v, ok := m.Fields["note"]; !ok || v != "" {
		t.Errorf("an empty text field must exist and be empty: %q, %v", v, ok)
	}
	f := m.Files["photo"]
	if f == nil {
		t.Fatal("no photo")
	}
	if f.Filename != "cat.png" || f.ContentType != "image/png" || string(f.Data) != "\x89PNG-bytes" {
		t.Errorf("photo = %+v", f)
	}
	if len(m.Files) != 1 || len(m.Fields) != 2 {
		t.Errorf("fields %d, files %d", len(m.Fields), len(m.Files))
	}
}

func TestParseMultipartEmptyBodyIsEmpty(t *testing.T) {
	b, body := buildMultipart(t, nil)
	m, err := ParseMultipart(b, body)
	if err != nil || len(m.Fields) != 0 || len(m.Files) != 0 {
		t.Errorf("empty form: %+v, %v", m, err)
	}
}

// A browser sends a file input nobody filled in as a part with filename="".
// It is a text field, not a file.
func TestParseMultipartEmptyFileInputIsAField(t *testing.T) {
	raw := "--B\r\nContent-Disposition: form-data; name=\"upload\"; filename=\"\"\r\n" +
		"Content-Type: application/octet-stream\r\n\r\n\r\n--B--\r\n"
	m, err := ParseMultipart("B", []byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Files) != 0 {
		t.Errorf("an unfilled file input became a file: %+v", m.Files)
	}
	if v, ok := m.Fields["upload"]; !ok || v != "" {
		t.Errorf("fields = %+v", m.Fields)
	}
}

func TestParseMultipartRepeatedNameKeepsFirst(t *testing.T) {
	b, body := buildMultipart(t, []mpPart{
		{name: "a", data: "first"},
		{name: "a", data: "second"},
		{name: "f", filename: "one.txt", data: "1"},
		{name: "f", filename: "two.txt", data: "2"},
	})
	m, err := ParseMultipart(b, body)
	if err != nil {
		t.Fatal(err)
	}
	if m.Fields["a"] != "first" {
		t.Errorf("a = %q, want first", m.Fields["a"])
	}
	if m.Files["f"].Filename != "one.txt" {
		t.Errorf("f = %q, want one.txt", m.Files["f"].Filename)
	}
}

func TestParseMultipartRejectsBadInput(t *testing.T) {
	good := func() []mpPart { return []mpPart{{name: "a", data: "v"}} }
	_, body := buildMultipart(t, good())

	many := make([]mpPart, maxMultipartParts+1)
	for i := range many {
		many[i] = mpPart{name: fmt.Sprintf("f%d", i), data: "x"}
	}
	bm, bodyMany := buildMultipart(t, many)

	files := make([]mpPart, maxMultipartFiles+1)
	for i := range files {
		files[i] = mpPart{name: fmt.Sprintf("f%d", i), filename: "x.txt", data: "x"}
	}
	bf, bodyFiles := buildMultipart(t, files)

	bl, bodyLong := buildMultipart(t, []mpPart{{name: "a", data: strings.Repeat("a", maxFieldBytes+1)}})
	bn, bodyName := buildMultipart(t, []mpPart{{name: strings.Repeat("n", maxFieldNameBytes+1), data: "x"}})

	cases := []struct {
		name     string
		boundary string
		body     string
	}{
		{"no boundary", "", string(body)},
		{"boundary too long", strings.Repeat("b", 71), string(body)},
		{"no closing boundary", "B", "--B\r\nContent-Disposition: form-data; name=\"a\"\r\n\r\nvalue"},
		{"missing field name", "B", "--B\r\nContent-Disposition: form-data\r\n\r\nv\r\n--B--\r\n"},
		{"empty field name", "B", "--B\r\nContent-Disposition: form-data; name=\"\"\r\n\r\nv\r\n--B--\r\n"},
		{"invalid utf-8 name", "B", "--B\r\nContent-Disposition: form-data; name=\"\xff\xfe\"\r\n\r\nv\r\n--B--\r\n"},
		{"oversize header", "B", "--B\r\nContent-Disposition: form-data; name=\"a\"\r\nX-Pad: " +
			strings.Repeat("x", maxPartHeaderBytes+1) + "\r\n\r\nv\r\n--B--\r\n"},
		{"too many parts", bm, string(bodyMany)},
		{"too many files", bf, string(bodyFiles)},
		{"field over the limit", bl, string(bodyLong)},
		{"field name over the limit", bn, string(bodyName)},
	}
	for _, c := range cases {
		m, err := ParseMultipart(c.boundary, []byte(c.body))
		if err != ErrBadMultipart || m != nil {
			t.Errorf("%s: got %v, %v; want ErrBadMultipart", c.name, m, err)
		}
	}

	// Exactly at the limits is fine.
	atParts := make([]mpPart, maxMultipartParts)
	for i := range atParts {
		atParts[i] = mpPart{name: fmt.Sprintf("f%d", i), data: "x"}
	}
	b2, body2 := buildMultipart(t, atParts)
	if _, err := ParseMultipart(b2, body2); err != nil {
		t.Errorf("exactly %d parts: %v", maxMultipartParts, err)
	}
	atFiles := make([]mpPart, maxMultipartFiles)
	for i := range atFiles {
		atFiles[i] = mpPart{name: fmt.Sprintf("f%d", i), filename: "x.txt", data: "x"}
	}
	b3, body3 := buildMultipart(t, atFiles)
	if _, err := ParseMultipart(b3, body3); err != nil {
		t.Errorf("exactly %d files: %v", maxMultipartFiles, err)
	}
}

func TestParseMultipartFileCanBeAsBigAsTheBody(t *testing.T) {
	data := strings.Repeat("z", 3<<20) // far over the 1 MiB text-field limit
	b, body := buildMultipart(t, []mpPart{{name: "f", filename: "big.bin", data: data}})
	m, err := ParseMultipart(b, body)
	if err != nil || len(m.Files["f"].Data) != len(data) {
		t.Fatalf("big file: %v", err)
	}
}

func TestCleanUploadName(t *testing.T) {
	long := strings.Repeat("é", 200) // 400 bytes
	cases := map[string]string{
		"cat.png":                   "cat.png",
		`C:\fakepath\cat.png`:       "cat.png",
		"../../etc/passwd":          "passwd",
		"a/b/c.txt":                 "c.txt",
		"  spaced.txt  ":            "spaced.txt",
		"tab\there.txt":             "tabhere.txt",
		"nul\x00byte.txt":           "nulbyte.txt",
		"del\x7fchar.txt":           "delchar.txt",
		"new\r\nline.txt":           "newline.txt",
		"bad\xffutf8.txt":           "badutf8.txt",
		"":                          "file",
		".":                         "file",
		"..":                        "file",
		"dir/":                      "file",
		`dir\`:                      "file",
		"\x01\x02":                  "file",
		"naïve résumé.pdf":          "naïve résumé.pdf",
		"<script>alert(1)</script>": "script>",
	}
	for in, want := range cases {
		if got := cleanUploadName(in); got != want {
			t.Errorf("cleanUploadName(%q) = %q, want %q", in, got, want)
		}
	}
	got := cleanUploadName(long)
	if len(got) > maxUploadNameBytes || !utf8.ValidString(got) {
		t.Errorf("long name: %d bytes, valid utf-8 = %v", len(got), utf8.ValidString(got))
	}
}

func TestCleanUploadType(t *testing.T) {
	cases := map[string]string{
		"image/png":                    "image/png",
		"  text/plain; charset=utf-8 ": "text/plain; charset=utf-8",
		"":                             "",
		"text/plain\r\nX-Evil: 1":      "",
		"a\x00b":                       "",
		strings.Repeat("a", 256):       "",
	}
	for in, want := range cases {
		if got := cleanUploadType(in); got != want {
			t.Errorf("cleanUploadType(%q) = %q, want %q", in, got, want)
		}
	}
}

// The parser must never panic and everything it returns must respect the
// limits and the cleaning rules, whatever the bytes are. `go test` runs the
// seeds; `go test -fuzz FuzzParseMultipart ./internal/luaapi/` explores.
func FuzzParseMultipart(f *testing.F) {
	b, body := buildMultipart(f, []mpPart{
		{name: "title", data: "Hello"},
		{name: "photo", filename: "cat.png", ctype: "image/png", data: "PNG"},
	})
	f.Add(b, body)
	f.Add("B", []byte("--B\r\nContent-Disposition: form-data; name=\"a\"\r\n\r\nv\r\n--B--\r\n"))
	f.Add("B", []byte("--B\r\nContent-Disposition: form-data; name=\"a\"; filename=\"../x\\y\"\r\n\r\nv\r\n--B--\r\n"))
	f.Add("B", []byte("--B\r\nContent-Disposition: form-data; name=\"a\"\r\n\r\nunterminated"))
	f.Add("", []byte{})
	f.Add("--", []byte("----\r\n\r\n------"))
	f.Add("B", []byte("--B\n\n--B--"))

	f.Fuzz(func(t *testing.T, boundary string, data []byte) {
		m, err := ParseMultipart(boundary, data)
		if err != nil {
			if m != nil {
				t.Fatal("an error must come with a nil result")
			}
			return
		}
		if len(m.Fields)+len(m.Files) > maxMultipartParts || len(m.Files) > maxMultipartFiles {
			t.Fatalf("limits exceeded: %d fields, %d files", len(m.Fields), len(m.Files))
		}
		check := func(name string) {
			if name == "" || len(name) > maxFieldNameBytes || !utf8.ValidString(name) {
				t.Fatalf("bad field name %q", name)
			}
		}
		for name, v := range m.Fields {
			check(name)
			if len(v) > maxFieldBytes {
				t.Fatalf("field %q is %d bytes", name, len(v))
			}
		}
		for name, u := range m.Files {
			check(name)
			if len(u.Data) > len(data) {
				t.Fatalf("file larger than the body")
			}
			if u.Filename == "" || len(u.Filename) > maxUploadNameBytes || !utf8.ValidString(u.Filename) ||
				strings.ContainsAny(u.Filename, "/\\") {
				t.Fatalf("bad file name %q", u.Filename)
			}
			for _, r := range u.Filename {
				if r < 0x20 || r == 0x7f {
					t.Fatalf("control character in file name %q", u.Filename)
				}
			}
			if len(u.ContentType) > maxUploadTypeBytes || strings.ContainsAny(u.ContentType, "\r\n\x00") {
				t.Fatalf("bad content type %q", u.ContentType)
			}
		}
	})
}
