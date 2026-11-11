package main

import (
	"os"
	"path/filepath"
	"testing"
)

func writeApp(t *testing.T, toml string) string {
	t.Helper()
	dir := t.TempDir()
	lua := `app.get("/", function(req) return json({ ok = true }) end)`
	if err := os.WriteFile(filepath.Join(dir, "app.lua"), []byte(lua), 0o600); err != nil {
		t.Fatal(err)
	}
	if toml != "" {
		if err := os.WriteFile(filepath.Join(dir, "hoosier.toml"), []byte(toml), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// These cases must fail before the server starts listening.
func TestServeRejectsBadMultiAppSetups(t *testing.T) {
	a := writeApp(t, "")
	b := writeApp(t, "")
	sameName1 := writeApp(t, "name = \"dup\"\n[mount]\nprefix = \"/one\"\n")
	sameName2 := writeApp(t, "name = \"dup\"\n[mount]\nprefix = \"/two\"\n")
	badConfig := writeApp(t, "no_such_setting = 1\n")

	tests := []struct {
		name string
		args []string
	}{
		{"two apps, both mounted at the root", []string{"serve", "-app", a, "-app", b}},
		{"two apps with the same name", []string{"serve", "-app", sameName1, "-app", sameName2}},
		{"unknown key in hoosier.toml", []string{"serve", "-app", badConfig}},
		{"second app directory is missing", []string{"serve", "-app", a, "-app", filepath.Join(t.TempDir(), "nope")}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := run(tt.args); got != 1 {
				t.Errorf("run(%v) = %d, want 1", tt.args, got)
			}
		})
	}
}

// A bad permissions file must stop startup, not silently grant or deny.
func TestServeRejectsBadPermissions(t *testing.T) {
	app := writeApp(t, "")
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	tests := []struct {
		name string
		file string
	}{
		{"missing file", filepath.Join(dir, "nope.toml")},
		{"not TOML", write("garbage.toml", "this is [ not toml")},
		{"unknown key", write("badkey.toml", "surprise = 1\n")},
		{"names applications that are not loaded", write("ghosts.toml", "[[allow]]\nfrom = \"ghost\"\nto = \"phantom\"\n")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			args := []string{"serve", "-app", app, "-permissions", tt.file}
			if got := run(args); got != 1 {
				t.Errorf("run(%v) = %d, want 1", args, got)
			}
		})
	}
}

func TestRunExitCodes(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "no-such-app")
	tests := []struct {
		name string
		args []string
		want int
	}{
		{"no arguments", nil, 2},
		{"version", []string{"version"}, 0},
		{"version flag", []string{"--version"}, 0},
		{"help", []string{"help"}, 0},
		{"unknown command", []string{"frobnicate"}, 2},
		{"serve without -app", []string{"serve"}, 2},
		{"serve with unknown flag", []string{"serve", "-nope"}, 2},
		{"serve with only tls-cert", []string{"serve", "-app", ".", "-tls-cert", "c.pem"}, 2},
		{"serve with only tls-key", []string{"serve", "-app", ".", "-tls-key", "k.pem"}, 2},
		{"serve with bad log level", []string{"serve", "-app", ".", "-log-level", "loud"}, 2},
		{"serve with missing app dir", []string{"serve", "-app", missing}, 1},
		{"serve with dir lacking app.lua", []string{"serve", "-app", t.TempDir()}, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := run(tt.args); got != tt.want {
				t.Errorf("run(%v) = %d, want %d", tt.args, got, tt.want)
			}
		})
	}
}
