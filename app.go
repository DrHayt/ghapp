package main

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Config identifies the GitHub App for one host. Values come from
// ~/.config/ghapp/config.json, overridden by GHAPP_* environment variables.
type Config struct {
	AppID          string `json:"app_id"`           // numeric App ID or Client ID
	PrivateKeyPath string `json:"private_key_path"` // PEM downloaded from the App settings page
	InstallationID string `json:"installation_id"`  // optional; otherwise looked up per repo
	APIURL         string `json:"api_url"`          // optional; derived from the host
	Host           string `json:"host"`             // optional git host, default github.com
	// Hosts holds a separate app per host, such as a GHE.com tenant ("foo.ghe.com").
	// An app on one GitHub instance can't act on another, so each needs its own key.
	Hosts map[string]Config `json:"hosts,omitempty"`
}

// errNoApp means no app is configured for the requested host.
var errNoApp = errors.New("ghapp: no app configured for")

func configPath() string {
	if p := os.Getenv("GHAPP_CONFIG"); p != "" {
		return p
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "ghapp", "config.json")
}

// DECISION: pick the app by host (see docs/decisions/0003-one-app-per-host.md).
// loadConfig returns the app for host. With host "", it uses GHAPP_HOST, then the
// origin remote's host if an app is configured for it, then the top-level app.
func loadConfig(host string) (*Config, error) {
	var f Config
	path := configPath()
	if b, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(b, &f); err != nil {
			return nil, fmt.Errorf("parse %s: %w", path, err)
		}
	}
	hosts := map[string]Config{}
	for h, c := range f.Hosts {
		h = strings.ToLower(h)
		c.Host, c.Hosts = h, nil
		hosts[h] = c
	}
	envHost := strings.ToLower(os.Getenv("GHAPP_HOST"))
	top := f
	top.Hosts = nil
	top.Host = strings.ToLower(top.Host)
	if envHost != "" && len(hosts) == 0 {
		// Single-app configs predate hosts: GHAPP_HOST moves that app (e.g. to an
		// Enterprise Server). With hosts, it only selects, and unknown hosts are refused.
		top.Host = envHost
	}
	if top.Host == "" {
		top.Host = "github.com"
	}
	apps := map[string]Config{top.Host: top}
	for h, c := range hosts {
		apps[h] = c // a hosts entry beats the top-level app
	}
	host = strings.ToLower(host)
	if host == "" {
		host = envHost
	}
	if host == "" {
		if h := originHost(); h != "" {
			if _, ok := apps[h]; ok {
				host = h
			}
		}
	}
	if host == "" {
		host = top.Host
	}
	app, ok := apps[host]
	if !ok {
		return nil, fmt.Errorf("%w %s; add it under \"hosts\" in %s", errNoApp, host, path)
	}
	c := &app
	for env, dst := range map[string]*string{
		"GHAPP_APP_ID":           &c.AppID,
		"GHAPP_PRIVATE_KEY_PATH": &c.PrivateKeyPath,
		"GHAPP_INSTALLATION_ID":  &c.InstallationID,
		"GHAPP_API_URL":          &c.APIURL,
	} {
		if v := os.Getenv(env); v != "" {
			*dst = v
		}
	}
	if c.APIURL == "" {
		c.APIURL = apiURL(c.Host)
	}
	c.APIURL = strings.TrimRight(c.APIURL, "/")
	if c.AppID == "" || c.PrivateKeyPath == "" {
		return nil, fmt.Errorf("ghapp: app_id and private_key_path must be set for %s in %s or via GHAPP_APP_ID / GHAPP_PRIVATE_KEY_PATH", c.Host, path)
	}
	if strings.HasPrefix(c.PrivateKeyPath, "~/") {
		home, _ := os.UserHomeDir()
		c.PrivateKeyPath = filepath.Join(home, c.PrivateKeyPath[2:])
	}
	return c, nil
}

// apiURL is the REST endpoint for a host: GHE.com tenants use api.<host>,
// GitHub Enterprise Server uses /api/v3.
func apiURL(host string) string {
	switch {
	case host == "github.com":
		return "https://api.github.com"
	case strings.HasSuffix(host, ".ghe.com"):
		return "https://api." + host
	}
	return "https://" + host + "/api/v3"
}

func loadKey(path string) (*rsa.PrivateKey, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(b)
	if block == nil {
		return nil, fmt.Errorf("%s: no PEM block", path)
	}
	if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return k, nil
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	rk, ok := k.(*rsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("%s: not an RSA key", path)
	}
	return rk, nil
}

// appJWT builds the short-lived RS256 JWT GitHub requires to authenticate as the App.
func appJWT(appID string, key *rsa.PrivateKey, now time.Time) (string, error) {
	enc := base64.RawURLEncoding
	header := enc.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	claims, _ := json.Marshal(map[string]any{
		"iat": now.Add(-60 * time.Second).Unix(), // allow for clock drift
		"exp": now.Add(9 * time.Minute).Unix(),   // GitHub max is 10 minutes
		"iss": appID,
	})
	signingInput := header + "." + enc.EncodeToString(claims)
	sum := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return signingInput + "." + enc.EncodeToString(sig), nil
}

type client struct {
	cfg      *Config
	key      *rsa.PrivateKey
	http     *http.Client
	now      func() time.Time
	cacheDir string
}

func newClient(cfg *Config) (*client, error) {
	key, err := loadKey(cfg.PrivateKeyPath)
	if err != nil {
		return nil, err
	}
	dir, err := os.UserCacheDir()
	if err != nil {
		dir = os.TempDir()
	}
	return &client{
		cfg: cfg, key: key, now: time.Now,
		http:     &http.Client{Timeout: 30 * time.Second},
		cacheDir: filepath.Join(dir, "ghapp"),
	}, nil
}

// do sends body (if any) as JSON and decodes the reply into out; a *[]byte out
// receives the raw reply.
func (c *client) do(method, path, bearer string, body, out any) error {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, c.cfg.APIURL+path, rdr)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		err := fmt.Errorf("%s %s: %s: %s", method, path, resp.Status, strings.TrimSpace(string(b)))
		if p := resp.Header.Get("X-Accepted-GitHub-Permissions"); p != "" && resp.StatusCode == 403 {
			err = fmt.Errorf("%w\nghapp: GitHub says this needs: %s; run `ghapp doctor` to see where to grant it", err, p)
		}
		return err
	}
	if raw, ok := out.(*[]byte); ok {
		*raw = b
		return nil
	}
	if out != nil {
		return json.Unmarshal(b, out)
	}
	return nil
}

func (c *client) jwt() (string, error) { return appJWT(c.cfg.AppID, c.key, c.now()) }

// installationID returns the configured installation, or the one covering owner/repo.
func (c *client) installationID(owner, repo string) (string, error) {
	if c.cfg.InstallationID != "" {
		return c.cfg.InstallationID, nil
	}
	if owner == "" || repo == "" {
		return "", errors.New("ghapp: cannot determine repository; run inside a clone with a GitHub origin or set GHAPP_INSTALLATION_ID")
	}
	j, err := c.jwt()
	if err != nil {
		return "", err
	}
	var inst struct {
		ID int64 `json:"id"`
	}
	path := "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo) + "/installation"
	if err := c.do("GET", path, j, nil, &inst); err != nil {
		return "", fmt.Errorf("is the app installed on %s/%s? %w", owner, repo, err)
	}
	return strconv.FormatInt(inst.ID, 10), nil
}

type token struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
}

func (c *client) tokenCache(id string) string {
	return filepath.Join(c.cacheDir, "token-"+c.cfg.Host+"-"+c.cfg.AppID+"-"+id+".json")
}

// installationToken returns a cached token if it has >5 minutes left, else mints one.
func (c *client) installationToken(owner, repo string) (*token, error) {
	id, err := c.installationID(owner, repo)
	if err != nil {
		return nil, err
	}
	return c.tokenFor(id)
}

func (c *client) tokenFor(id string) (*token, error) {
	cachePath := c.tokenCache(id)
	var t token
	if readCache(cachePath, &t) && t.ExpiresAt.After(c.now().Add(5*time.Minute)) {
		return &t, nil
	}
	j, err := c.jwt()
	if err != nil {
		return nil, err
	}
	if err := c.do("POST", "/app/installations/"+id+"/access_tokens", j, nil, &t); err != nil {
		return nil, err
	}
	writeCache(cachePath, t)
	return &t, nil
}

// mint returns a new token with only perm, for all the installation's repos or just
// the named ones. It is deliberately not cached, so it can never be mixed up with
// the full token that exec uses.
func (c *client) mint(id string, perm map[string]string, repos ...string) (*token, error) {
	j, err := c.jwt()
	if err != nil {
		return nil, err
	}
	body := map[string]any{"permissions": perm}
	if len(repos) > 0 {
		body["repositories"] = repos
	}
	var t token
	if err := c.do("POST", "/app/installations/"+id+"/access_tokens", j, body, &t); err != nil {
		return nil, err
	}
	return &t, nil
}

// profileToken returns a token that can only read metadata, enough to look up a
// public user profile. It uses the configured installation, else the origin repo's,
// else the app's first active one.
func (c *client) profileToken() (*token, error) {
	perm := readPerm("metadata")
	if c.cfg.InstallationID != "" {
		return c.mint(c.cfg.InstallationID, perm)
	}
	if owner, repo := originRepo(c.cfg.Host); owner != "" {
		if id, err := c.installationID(owner, repo); err == nil {
			if t, err := c.mint(id, perm); err == nil {
				return t, nil
			}
		} // e.g. the app isn't installed on this repo: try its other installations
	}
	j, err := c.jwt()
	if err != nil {
		return nil, err
	}
	for page := 1; ; page++ {
		var insts []struct {
			ID          int64      `json:"id"`
			SuspendedAt *time.Time `json:"suspended_at"`
		}
		if err := c.do("GET", fmt.Sprintf("/app/installations?per_page=100&page=%d", page), j, nil, &insts); err != nil {
			return nil, err
		}
		for _, in := range insts {
			if in.SuspendedAt == nil {
				return c.mint(strconv.FormatInt(in.ID, 10), perm)
			}
		}
		if len(insts) < 100 {
			return nil, errors.New("ghapp: the app has no active installations; install it on a repository first")
		}
	}
}

type identity struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

// botIdentity returns the "<slug>[bot]" name and noreply email GitHub attributes to the App.
// If it isn't cached, it is looked up with tok, or with a metadata-only token if tok is "".
func (c *client) botIdentity(tok string) (*identity, error) {
	cachePath := filepath.Join(c.cacheDir, "identity-"+c.cfg.Host+"-"+c.cfg.AppID+".json")
	var id identity
	if readCache(cachePath, &id) && id.Name != "" {
		return &id, nil
	}
	j, err := c.jwt()
	if err != nil {
		return nil, err
	}
	var app struct {
		Slug string `json:"slug"`
	}
	if err := c.do("GET", "/app", j, nil, &app); err != nil {
		return nil, err
	}
	login := app.Slug + "[bot]"
	// GHE.com rejects anonymous API calls, so look the bot up with a token.
	if tok == "" {
		t, err := c.profileToken()
		if err != nil {
			return nil, err
		}
		tok = t.Token
	}
	var user struct {
		ID int64 `json:"id"`
	}
	if err := c.do("GET", "/users/"+url.PathEscape(login), tok, nil, &user); err != nil {
		return nil, err
	}
	id = identity{Name: login, Email: fmt.Sprintf("%d+%s@users.noreply.%s", user.ID, login, c.cfg.Host)}
	writeCache(cachePath, id)
	return &id, nil
}

func readCache(path string, v any) bool {
	b, err := os.ReadFile(path)
	return err == nil && json.Unmarshal(b, v) == nil
}

// writeCache is best-effort: a failed write only costs an extra API call next time.
func writeCache(path string, v any) {
	b, _ := json.Marshal(v)
	_ = os.MkdirAll(filepath.Dir(path), 0o700)
	tmp := path + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil {
		_ = os.Rename(tmp, path)
	}
}
