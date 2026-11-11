package luaapi

import (
	"bytes"
	"context"
	"errors"
	"io"
	"mime/multipart"
	"strings"
	"unicode/utf8"

	lua "github.com/yuin/gopher-lua"
)

const (
	uploadTypeName = "hoosier.upload"

	// Limits of one multipart body. The body itself is already bounded by the
	// route's max_body; these bound the work and the number of Lua objects.
	maxMultipartParts  = 64      // parts of any kind
	maxMultipartFiles  = 16      // parts that carry a file name
	maxPartHeaderBytes = 8 << 10 // header names and values of one part
	maxFieldBytes      = 1 << 20 // one text field
	maxFieldNameBytes  = 256
	maxUploadNameBytes = 255
	maxUploadTypeBytes = 255
)

// ErrBadMultipart is returned for any multipart body that cannot be used. The
// reason is deliberately not detailed: it is a 400 for the client.
var ErrBadMultipart = errors.New("malformed multipart body")

// Upload is one file of a multipart form. Filename and ContentType are what the
// client said and are not to be trusted; Data is the file's bytes.
type Upload struct {
	Filename    string // cleaned: no directories, no control characters, at most 255 bytes
	ContentType string // the part's Content-Type header, "" when absent or unusable
	Data        []byte // shared read-only with whatever it is passed to
}

// Multipart is a parsed multipart/form-data body. A repeated field name keeps
// its first value, like req.form and req.query.
type Multipart struct {
	Fields map[string]string
	Files  map[string]*Upload
}

type multipartKey struct{}

// WithMultipart returns a context that carries m, so BuildRequest can add the
// form fields to req.form and the files to req.files. The caller parses the body
// (and answers 400 on error) before any Lua state is involved.
func WithMultipart(ctx context.Context, m *Multipart) context.Context {
	return context.WithValue(ctx, multipartKey{}, m)
}

func multipartFrom(ctx context.Context) *Multipart {
	m, _ := ctx.Value(multipartKey{}).(*Multipart)
	return m
}

// ParseMultipart reads a multipart/form-data body that is already in memory.
//
// It walks the parts one at a time with mime/multipart.Reader.NextPart and never
// uses ParseMultipartForm, ReadForm or FormFile: those spill large parts to
// temporary files, which Hoosier never does (internal/nodisk enforces it).
//
// A part with a non-empty file name is a file; anything else is a text field,
// including the empty file input a browser sends when nothing was chosen.
func ParseMultipart(boundary string, body []byte) (*Multipart, error) {
	if boundary == "" || len(boundary) > 70 {
		return nil, ErrBadMultipart
	}
	mr := multipart.NewReader(bytes.NewReader(body), boundary)
	out := &Multipart{Fields: map[string]string{}, Files: map[string]*Upload{}}
	parts, files := 0, 0
	for {
		p, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, ErrBadMultipart
		}
		parts++
		if parts > maxMultipartParts {
			return nil, ErrBadMultipart
		}
		headerBytes := 0
		for k, vs := range p.Header {
			headerBytes += len(k)
			for _, v := range vs {
				headerBytes += len(v)
			}
		}
		if headerBytes > maxPartHeaderBytes {
			return nil, ErrBadMultipart
		}
		name := p.FormName()
		if name == "" || len(name) > maxFieldNameBytes || !utf8.ValidString(name) {
			return nil, ErrBadMultipart
		}
		filename := p.FileName()
		limit := len(body)
		if filename == "" {
			limit = maxFieldBytes
		}
		data, err := io.ReadAll(io.LimitReader(p, int64(limit)+1))
		if err != nil || len(data) > limit {
			return nil, ErrBadMultipart
		}
		if filename == "" {
			if _, seen := out.Fields[name]; !seen {
				out.Fields[name] = string(data)
			}
			continue
		}
		files++
		if files > maxMultipartFiles {
			return nil, ErrBadMultipart
		}
		if _, seen := out.Files[name]; seen {
			continue
		}
		out.Files[name] = &Upload{
			Filename:    cleanUploadName(filename),
			ContentType: cleanUploadType(p.Header.Get("Content-Type")),
			Data:        data,
		}
	}
}

// cleanUploadName reduces a client-supplied file name to a harmless display
// string: the part after the last '/' or '\' (older browsers send whole Windows
// paths), valid UTF-8, no control characters, at most 255 bytes. It is still
// untrusted; never use it as a storage key.
func cleanUploadName(s string) string {
	if i := strings.LastIndexAny(s, `/\`); i >= 0 {
		s = s[i+1:]
	}
	s = strings.ToValidUTF8(s, "")
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	for len(s) > maxUploadNameBytes {
		_, size := utf8.DecodeLastRuneInString(s)
		s = s[:len(s)-size]
	}
	if s == "" || s == "." || s == ".." {
		return "file"
	}
	return s
}

// cleanUploadType keeps the declared type only when it is plain printable text
// of reasonable length.
func cleanUploadType(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > maxUploadTypeBytes {
		return ""
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return ""
		}
	}
	return s
}

// installUpload registers the upload type. An upload has filename,
// content_type and size, and upload:text(). It can be passed straight to
// storage.put, which uses its bytes without copying them through a Lua string.
func installUpload(L *lua.LState) {
	textFn := L.NewFunction(func(L *lua.LState) int {
		L.Push(lua.LString(string(checkUpload(L, 1).Data)))
		return 1
	})
	meta := L.NewTypeMetatable(uploadTypeName)
	meta.RawSetString("__metatable", lua.LString("locked"))
	meta.RawSetString("__tostring", L.NewFunction(func(L *lua.LState) int {
		L.Push(lua.LString("upload"))
		return 1
	}))
	meta.RawSetString("__index", L.NewFunction(func(L *lua.LState) int {
		u := checkUpload(L, 1)
		key, _ := L.Get(2).(lua.LString)
		switch string(key) {
		case "filename":
			L.Push(lua.LString(u.Filename))
		case "content_type":
			L.Push(lua.LString(u.ContentType))
		case "size":
			L.Push(lua.LNumber(len(u.Data)))
		case "text":
			L.Push(textFn)
		default:
			L.Push(lua.LNil)
		}
		return 1
	}))
}

func checkUpload(L *lua.LState, n int) *Upload {
	ud := L.CheckUserData(n)
	u, ok := ud.Value.(*Upload)
	if !ok {
		L.ArgError(n, "upload expected")
	}
	return u
}

func newUploadUD(L *lua.LState, u *Upload) *lua.LUserData {
	ud := L.NewUserData()
	ud.Value = u
	L.SetMetatable(ud, L.GetTypeMetatable(uploadTypeName))
	return ud
}
