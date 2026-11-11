package appmgr

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const uploadCSRFLua = `
app.use(session.middleware{})
app.get("/form", function(req) return res.text(csrf.token(req)) end)
app.post("/up", function(req) return res.text("got " .. req.files.file.filename) end)
`

// A multipart text field is a form field like any other, so the form's hidden
// _csrf input reaches the session middleware's check; the header works too.
func TestMultipartFormsCarryTheCSRFToken(t *testing.T) {
	a, err := newUploadTestApp(t, uploadCSRFLua, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	w := serveUpload(a, httptest.NewRequest("GET", "/form", nil))
	token := strings.TrimSpace(w.Body.String())
	cookies := w.Result().Cookies()
	if w.Code != 200 || token == "" || len(cookies) == 0 {
		t.Fatalf("setup: status %d, token %q, %d cookies", w.Code, token, len(cookies))
	}
	withCookies := func(r *http.Request) *http.Request {
		for _, c := range cookies {
			r.AddCookie(c)
		}
		return r
	}
	file := []byte("x")

	// Signed in (has a session) but no token: refused, the handler does not run.
	r := withCookies(multipartReq(t, "/up", "a.txt", "", file, nil))
	if w := serveUpload(a, r); w.Code != http.StatusForbidden {
		t.Errorf("no token: status %d, want 403", w.Code)
	}
	// A wrong token is refused too.
	r = withCookies(multipartReq(t, "/up", "a.txt", "", file, map[string]string{"_csrf": "not-the-token"}))
	if w := serveUpload(a, r); w.Code != http.StatusForbidden {
		t.Errorf("wrong token: status %d, want 403", w.Code)
	}
	// The token as a form field of the multipart body.
	r = withCookies(multipartReq(t, "/up", "a.txt", "", file, map[string]string{"_csrf": token}))
	if w := serveUpload(a, r); w.Code != 200 || w.Body.String() != "got a.txt" {
		t.Errorf("token in the form: status %d, body %q", w.Code, w.Body.String())
	}
	// The token in the header, for a script that builds the body itself.
	r = withCookies(multipartReq(t, "/up", "a.txt", "", file, nil))
	r.Header.Set("X-CSRF-Token", token)
	if w := serveUpload(a, r); w.Code != 200 {
		t.Errorf("token in the header: status %d, want 200", w.Code)
	}
}
