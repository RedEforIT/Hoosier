package appmgr

import (
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var loginTokenRE = regexp.MustCompile(`name="_csrf" type="hidden" value="([A-Za-z0-9_-]{43})"`)

const loginDemoPassword = "correct horse battery staple"

func loginExampleApp(t *testing.T) *App {
	t.Helper()
	dir, err := filepath.Abs("../../apps/login")
	if err != nil {
		t.Fatal(err)
	}
	a, err := New(Config{Name: "login", Dir: dir, PoolSize: 2, Sessions: sessNewStore(t)})
	if err != nil {
		t.Fatalf("apps/login does not load: %v", err)
	}
	t.Cleanup(a.Close)
	return a
}

// loginPageToken fetches a page and returns the CSRF token its form carries.
func loginPageToken(t *testing.T, c *sessClient, path string) string {
	t.Helper()
	body := c.get(path)
	m := loginTokenRE.FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("GET %s has no CSRF field:\n%s", path, body)
	}
	return m[1]
}

func loginForm(name, pw, token string) string {
	v := url.Values{"name": {name}, "password": {pw}}
	if token != "" {
		v.Set("_csrf", token)
	}
	return v.Encode()
}

func TestLoginExample(t *testing.T) {
	a := loginExampleApp(t)
	c := newSessClient(t, a)

	// Home is public and costs nothing: no session, no cookie.
	if body := c.get("/"); !strings.Contains(body, "not signed in") || len(c.cookies) != 0 {
		t.Fatalf("anonymous home: cookies %v\n%s", c.cookies, body)
	}
	// A protected page sends a visitor to the login form.
	if rec := c.do(http.MethodGet, "/account", ""); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" {
		t.Fatalf("anonymous /account: %d, Location %q", rec.Code, rec.Header().Get("Location"))
	}

	// Showing the form gives the visitor a session that holds the CSRF token.
	tok := loginPageToken(t, c, "/login")
	if c.cookies["__Host-sid"] == "" {
		t.Fatal("no session cookie after showing the login form")
	}

	// No token: refused before the handler runs.
	if rec := c.do(http.MethodPost, "/login", loginForm("demo", loginDemoPassword, "")); rec.Code != http.StatusForbidden {
		t.Fatalf("login without a token: %d", rec.Code)
	}
	// Wrong password, and an unknown user: the same answer.
	var wrong []string
	for _, creds := range [][2]string{{"demo", "nope"}, {"nobody", "nope"}} {
		rec := c.do(http.MethodPost, "/login", loginForm(creds[0], creds[1], tok))
		if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "Wrong name or password.") {
			t.Fatalf("login as %q with a wrong password: %d\n%s", creds[0], rec.Code, rec.Body.String())
		}
		wrong = append(wrong, loginTokenRE.ReplaceAllString(rec.Body.String(), ""))
	}
	if wrong[0] != wrong[1] {
		t.Error("a wrong password and an unknown user get different pages")
	}
	if rec := c.do(http.MethodGet, "/account", ""); rec.Code != http.StatusSeeOther {
		t.Fatalf("a failed login signed the visitor in: %d", rec.Code)
	}

	// Right password: new session id (fixation), signed in.
	before := c.cookies["__Host-sid"]
	rec := c.do(http.MethodPost, "/login", loginForm("demo", loginDemoPassword, tok))
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/" {
		t.Fatalf("login: %d, Location %q\n%s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	if after := c.cookies["__Host-sid"]; after == "" || after == before {
		t.Fatalf("the session id did not change at login: %q -> %q", before, after)
	}
	if body := c.get("/"); !strings.Contains(body, "Signed in as <strong>demo</strong>") {
		t.Fatalf("home after login:\n%s", body)
	}
	// The old token died with the old privilege level.
	if rec := c.do(http.MethodPost, "/logout", "_csrf="+tok); rec.Code != http.StatusForbidden {
		t.Fatalf("the pre-login token still works: %d", rec.Code)
	}

	// A state-changing form: refused without the token, accepted with it, and
	// what the visitor typed is escaped when shown.
	tok = loginPageToken(t, c, "/account")
	nick := url.Values{"nickname": {"<b>x</b>"}}
	if rec := c.do(http.MethodPost, "/nickname", nick.Encode()); rec.Code != http.StatusForbidden {
		t.Fatalf("nickname without a token: %d", rec.Code)
	}
	nick.Set("_csrf", tok)
	if rec := c.do(http.MethodPost, "/nickname", nick.Encode()); rec.Code != http.StatusSeeOther {
		t.Fatalf("nickname with a token: %d", rec.Code)
	}
	body := c.get("/account")
	if !strings.Contains(body, "&lt;b&gt;x&lt;/b&gt;") || strings.Contains(body, "<b>x") {
		t.Fatalf("the nickname was not escaped:\n%s", body)
	}

	// Sign out: needs the token too; afterwards the old cookie is worth nothing.
	old := c.cookies["__Host-sid"]
	if rec := c.do(http.MethodPost, "/logout", "_csrf="+tok); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" {
		t.Fatalf("logout: %d, Location %q", rec.Code, rec.Header().Get("Location"))
	}
	if rec := c.do(http.MethodGet, "/account", ""); rec.Code != http.StatusSeeOther {
		t.Fatalf("/account after logout: %d", rec.Code)
	}
	c.cookies["__Host-sid"] = old
	if rec := c.do(http.MethodGet, "/account", ""); rec.Code != http.StatusSeeOther {
		t.Fatalf("a replayed cookie still signs in: %d", rec.Code)
	}
}
