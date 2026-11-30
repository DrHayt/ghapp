package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestRemoteHost(t *testing.T) {
	for in, want := range map[string]string{
		"git@foo.ghe.com:o/r.git":             "foo.ghe.com",
		"ssh://git@Foo.ghe.com:22/o/r.git":    "foo.ghe.com",
		"https://foo.ghe.com/o/r":             "foo.ghe.com",
		"https://x-access-token@github.com/o": "github.com",
		"https://GHE.example:8443/o/r.git":    "ghe.example:8443",
		"ssh://git@ghe.example:2222/o/r.git":  "ghe.example",
		"foo.ghe.com:o/r":                     "foo.ghe.com",
		"/srv/git/r.git":                      "",
		"../r":                                "",
		"":                                    "",
	} {
		if got := remoteHost(in); got != want {
			t.Errorf("remoteHost(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCutHost(t *testing.T) {
	for in, want := range map[string][2]string{
		"o/r":             {"", "o/r"},
		"foo.ghe.com/o/r": {"foo.ghe.com", "o/r"},
		"o":               {"", "o"},
	} {
		if h, rest := cutHost(in); h != want[0] || rest != want[1] {
			t.Errorf("cutHost(%q) = %q, %q", in, h, rest)
		}
	}
}

func TestLoadConfigPicksAppByHost(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	b, _ := json.Marshal(map[string]any{
		"app_id": "1", "private_key_path": "/k1",
		"hosts": map[string]any{
			"foo.ghe.com":      map[string]string{"app_id": "2", "private_key_path": "/k2"},
			"ghes.example":     map[string]string{"app_id": "3", "private_key_path": "/k3", "api_url": "https://ghes.example/custom/"},
			"empty.ghe.com":    map[string]string{},
			"ghe.example:8443": map[string]string{"app_id": "4", "private_key_path": "/k4"},
		},
	})
	os.WriteFile(path, b, 0o600)
	t.Setenv("GHAPP_CONFIG", path)
	for _, k := range []string{"GHAPP_APP_ID", "GHAPP_PRIVATE_KEY_PATH", "GHAPP_INSTALLATION_ID", "GHAPP_API_URL", "GHAPP_HOST"} {
		t.Setenv(k, "")
	}
	type want struct{ app, key, host, api string }
	check := func(name, host string, w want) {
		t.Helper()
		c, err := loadConfig(host)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := (want{c.AppID, c.PrivateKeyPath, c.Host, c.APIURL}); got != w {
			t.Errorf("%s: got %+v, want %+v", name, got, w)
		}
	}
	check("explicit tenant", "FOO.ghe.com", want{"2", "/k2", "foo.ghe.com", "https://api.foo.ghe.com"})
	check("explicit github.com", "github.com", want{"1", "/k1", "github.com", "https://api.github.com"})
	check("api_url wins", "ghes.example", want{"3", "/k3", "ghes.example", "https://ghes.example/custom"})
	t.Setenv("GHAPP_HOST", "foo.ghe.com")
	check("GHAPP_HOST names a hosts entry", "", want{"2", "/k2", "foo.ghe.com", "https://api.foo.ghe.com"})
	check("argument beats GHAPP_HOST", "github.com", want{"1", "/k1", "github.com", "https://api.github.com"})
	// With hosts, an unknown GHAPP_HOST is refused and doesn't hide github.com.
	t.Setenv("GHAPP_HOST", "bar.ghe.com")
	if _, err := loadConfig(""); !errors.Is(err, errNoApp) {
		t.Errorf("unknown GHAPP_HOST with hosts: %v", err)
	}
	check("argument beats unknown GHAPP_HOST", "github.com", want{"1", "/k1", "github.com", "https://api.github.com"})
	t.Setenv("GHAPP_HOST", "")
	t.Setenv("GHAPP_APP_ID", "9")
	check("env overrides the chosen app", "foo.ghe.com", want{"9", "/k2", "foo.ghe.com", "https://api.foo.ghe.com"})
	t.Setenv("GHAPP_APP_ID", "")

	check("https port is part of the host", "GHE.example:8443", want{"4", "/k4", "ghe.example:8443", "https://ghe.example:8443/api/v3"})

	if _, err := loadConfig("bar.ghe.com"); !errors.Is(err, errNoApp) {
		t.Errorf("unknown host: %v", err)
	}
	if _, err := loadConfig("empty.ghe.com"); err == nil || errors.Is(err, errNoApp) {
		t.Errorf("incomplete host entry: %v", err)
	}
}

func TestLegacyGHAPPHostMovesTheOnlyApp(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	os.WriteFile(path, []byte(`{"app_id": "1", "private_key_path": "/k1"}`), 0o600)
	t.Setenv("GHAPP_CONFIG", path)
	for _, k := range []string{"GHAPP_APP_ID", "GHAPP_PRIVATE_KEY_PATH", "GHAPP_INSTALLATION_ID", "GHAPP_API_URL"} {
		t.Setenv(k, "")
	}
	// Before hosts existed, GHAPP_HOST moved the single app to an Enterprise Server.
	t.Setenv("GHAPP_HOST", "Legacy.example")
	c, err := loadConfig("")
	if err != nil {
		t.Fatal(err)
	}
	if c.AppID != "1" || c.Host != "legacy.example" || c.APIURL != "https://legacy.example/api/v3" {
		t.Errorf("got %+v", c)
	}
}
