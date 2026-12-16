package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// writeRepo enters a new clone of acme/widgets on branch feat/x, with origin on a
// local HTTPS git server that accepts only the scoped token. It returns the server's
// host and bare repo. The human's git config is hostile on purpose.
func writeRepo(t *testing.T) (host, bare string, git func(args ...string) string) {
	t.Helper()
	tmp := t.TempDir()
	bare = filepath.Join(tmp, "srv", "acme", "widgets.git")
	work := filepath.Join(tmp, "work")
	t.Setenv("HOME", tmp)
	t.Setenv("XDG_CONFIG_HOME", tmp)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_TERMINAL_PROMPT", "0")
	t.Setenv("GIT_SSL_NO_VERIFY", "1")
	for _, k := range []string{"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN"} {
		t.Setenv(k, "HUMAN")
	}
	git = func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	backend := &cgi.Handler{Path: filepath.Join(git("--exec-path"), "git-http-backend"),
		Env: []string{"GIT_PROJECT_ROOT=" + filepath.Join(tmp, "srv"), "GIT_HTTP_EXPORT_ALL=1", "REMOTE_USER=bot"}}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if user, pass, _ := r.BasicAuth(); user != "x-access-token" || pass != "ghs_scoped" {
			if auth != "" {
				t.Errorf("git server got Authorization %q", auth)
			}
			w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
			w.WriteHeader(401)
			return
		}
		backend.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	host = strings.TrimPrefix(srv.URL, "https://")

	git("init", "-q", "--bare", bare)
	git("init", "-q", "--bare", filepath.Join(tmp, "wrong.git"))
	git("init", "-q", "-b", "main", work)
	t.Chdir(work)
	git("config", "--global", "user.name", "Human")
	git("config", "--global", "user.email", "human@example.com")
	git("config", "--global", "commit.gpgSign", "true")
	git("config", "--global", "gpg.program", "false") // signing would fail
	git("config", "--global", "push.followTags", "true")
	git("config", "--global", "credential.helper", "!f() { echo username=human; echo password=HUMAN; }; f")
	git("config", "--global", "http.extraHeader", "Authorization: Basic HUMAN1")
	git("config", "--global", "http."+srv.URL+"/.extraHeader", "Authorization: Basic HUMAN2")
	git("config", "--global", "http."+srv.URL+"/acme/widgets.git.extraHeader", "Authorization: Basic HUMAN3")
	git("config", "--global", "url."+filepath.Join(tmp, "wrong")+".insteadOf", srv.URL+"/acme/widgets")
	git("config", "--global", "url."+filepath.Join(tmp, "wrong")+".pushInsteadOf", srv.URL+"/acme/widgets")
	// The user name keeps those rules from rewriting origin itself, only the push URL.
	git("remote", "add", "origin", "https://me@"+host+"/acme/widgets.git")
	git("config", "remote.origin.pushurl", filepath.Join(tmp, "wrong.git"))
	git("config", "remote.origin.push", "+refs/heads/*:refs/heads/*")
	git("commit", "-q", "--no-gpg-sign", "--allow-empty", "-m", "first")
	git("checkout", "-q", "-b", "feat/x")
	return host, bare, git
}

// writeAPI fakes the GitHub endpoints the write commands use and records the
// permissions of each minted token and each POSTed body by path.
func writeAPI(t *testing.T, host, denied string) (c *client, minted *[]string, posts map[string]map[string]any) {
	minted, posts = &[]string{}, map[string]map[string]any{}
	c = testClient(t, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		switch k := r.Method + " " + r.URL.Path; k {
		case "GET /repos/acme/widgets/installation":
			fmt.Fprint(w, `{"id":42}`)
		case "GET /app":
			fmt.Fprint(w, `{"slug":"bot"}`)
		case "POST /app/installations/42/access_tokens":
			p := fmt.Sprint(body["permissions"])
			if fmt.Sprint(body["repositories"]) != "[widgets]" {
				t.Errorf("token not limited to the repo: %v", body)
			}
			if denied != "" && strings.Contains(p, denied) {
				http.Error(w, `{"message":"not granted"}`, 422)
				return
			}
			*minted = append(*minted, p)
			fmt.Fprint(w, `{"token":"ghs_scoped"}`)
		default:
			if r.Header.Get("Authorization") != "Bearer ghs_scoped" {
				t.Errorf("%s: wrong token", k)
			}
			if k == "GET /users/bot[bot]" {
				fmt.Fprint(w, `{"id":9}`)
				return
			}
			if k == "GET /repos/acme/widgets" {
				fmt.Fprint(w, `{"default_branch":"main"}`)
				return
			}
			if r.Method != "POST" {
				t.Errorf("unexpected %s", k)
			}
			posts[r.URL.Path] = body
			fmt.Fprint(w, `{"html_url":"https://github.com/acme/widgets/result"}`)
		}
	})
	c.cfg.Host = host
	writeCache(filepath.Join(c.cacheDir, "identity-"+host+"-1.json"), identity{"bot[bot]", "9+bot[bot]@x"})
	return c, minted, posts
}

func TestPushSendsOnlyTheCurrentBranch(t *testing.T) {
	host, bare, git := writeRepo(t)
	c, minted, _ := writeAPI(t, host, "")
	git("-c", "commit.gpgSign=false", "-c", "tag.gpgSign=false", "tag", "-a", "v1", "-m", "v1")
	git("tag", "feat/x") // makes the short branch name ambiguous
	// The hook sees what git was given: the reduced token, also as its credential.
	hook := "#!/bin/sh\n{ echo \"$GH_TOKEN\"; printf 'protocol=https\\nhost=" + host + "\\npath=acme/widgets.git\\n\\n' | git credential fill; } > ../hook.out\n"
	if err := os.WriteFile(".git/hooks/pre-push", []byte(hook), 0o700); err != nil {
		t.Fatal(err)
	}
	// With no cached identity, push must look it up without minting another token.
	if err := os.Remove(filepath.Join(c.cacheDir, "identity-"+host+"-1.json")); err != nil {
		t.Fatal(err)
	}
	if err := pushBranch(c, nil); err != nil {
		t.Fatal(err)
	}
	if got := git("--git-dir", bare, "for-each-ref", "--format=%(refname)"); got != "refs/heads/feat/x" {
		t.Errorf("pushed refs: %q", got)
	}
	if got := fmt.Sprint(*minted); got != "[map[contents:write]]" {
		t.Errorf("minted %s", got)
	}
	if b, _ := os.ReadFile("../hook.out"); !strings.HasPrefix(string(b), "ghs_scoped\n") || !strings.Contains(string(b), "password=ghs_scoped") {
		t.Errorf("git saw %q", b)
	}
	if got := git("for-each-ref", "--format=%(upstream)", "refs/heads/feat/x"); got != "refs/remotes/origin/feat/x" {
		t.Errorf("upstream = %q", got)
	}
	if got, want := git("rev-parse", "refs/remotes/origin/feat/x"), git("rev-parse", "HEAD"); got != want {
		t.Errorf("tracking ref = %s, want %s", got, want)
	}
	// Rewritten history needs a force push, which is refused.
	git("-c", "commit.gpgSign=false", "commit", "-q", "--amend", "--allow-empty", "-m", "rewritten")
	if err := pushBranch(c, nil); err == nil {
		t.Error("non-fast-forward push succeeded")
	}
}

func TestPushRefuses(t *testing.T) {
	host, bare, git := writeRepo(t)
	c, _, _ := writeAPI(t, host, "")
	for _, args := range [][]string{{"--force"}, {"-u", "origin", "feat/x"}, {"main"}, {":feat/x"}} {
		if err := pushBranch(c, args); err == nil || !strings.Contains(err.Error(), "no arguments") {
			t.Errorf("%v: %v", args, err)
		}
	}
	git("checkout", "-q", "main")
	if err := pushBranch(c, nil); err == nil || !strings.Contains(err.Error(), "default branch main") {
		t.Errorf("default branch: %v", err)
	}
	git("checkout", "-q", "--detach")
	if err := pushBranch(c, nil); err == nil || !strings.Contains(err.Error(), "no branch") {
		t.Errorf("detached: %v", err)
	}
	git("checkout", "-q", "feat/x")
	git("remote", "set-url", "origin", "https://gitlab.com/acme/widgets.git")
	if err := pushBranch(c, nil); err == nil || !strings.Contains(err.Error(), "origin is on "+host) {
		t.Errorf("other host: %v", err)
	}
	// A rule for the exact URL could win over ghapp's own, so it must stop the push.
	dest := "https://" + host + "/acme/widgets.git"
	git("remote", "set-url", "origin", "https://me@"+host+"/acme/widgets.git")
	for _, k := range []string{"insteadOf", "pushInsteadOf"} {
		k = "url." + filepath.Join(t.TempDir(), "x.git") + "." + k
		git("config", k, dest)
		if err := pushBranch(c, nil); err == nil || !strings.Contains(err.Error(), "redirects "+dest) {
			t.Errorf("%s: %v", k, err)
		}
		git("config", "--unset", k)
	}
	if got := git("--git-dir", bare, "for-each-ref"); got != "" {
		t.Errorf("something was pushed: %s", got)
	}
}

func TestPushWorkflowsPermission(t *testing.T) {
	for denied, want := range map[string]string{
		"":          "[map[contents:write workflows:write]]",
		"workflows": "[map[contents:write]]", // GitHub decides whether the push is allowed
	} {
		t.Run("denied="+denied, func(t *testing.T) {
			host, _, git := writeRepo(t)
			c, minted, _ := writeAPI(t, host, denied)
			os.MkdirAll(".github/workflows", 0o700)
			os.MkdirAll("sub", 0o700)
			os.WriteFile(".github/workflows/ci.yml", []byte("on: push\n"), 0o600)
			git("add", ".")
			git("-c", "commit.gpgSign=false", "commit", "-q", "-m", "ci")
			t.Chdir("sub") // paths must not depend on the directory
			if err := pushBranch(c, nil); err != nil {
				t.Fatal(err)
			}
			if got := fmt.Sprint(*minted); got != want {
				t.Errorf("minted %s, want %s", got, want)
			}
		})
	}
}

func TestCommitIsTheBot(t *testing.T) {
	host, _, git := writeRepo(t)
	c, minted, _ := writeAPI(t, host, "")
	t.Setenv("GIT_AUTHOR_NAME", "Human")
	const bot = "bot[bot] <9+bot[bot]@x>|bot[bot] <9+bot[bot]@x>|"
	// Record only these variables: a failure must not print the developer's real secrets.
	os.WriteFile(".git/hooks/pre-commit", []byte("#!/bin/sh\necho \"tokens=$GH_TOKEN$GITHUB_TOKEN$GH_ENTERPRISE_TOKEN$GITHUB_ENTERPRISE_TOKEN\" > ../hook.out\n"), 0o700)
	check := func(subject string, args ...string) {
		t.Helper()
		if err := commit(c, args); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		if got := git("log", "-1", "--format=%an <%ae>|%cn <%ce>|%s"); got != bot+subject {
			t.Errorf("%v: commit = %q", args, got)
		}
	}
	// HEAD is the human's commit; amending it must not keep them as the author.
	check("first", "-q", "--amend", "--no-edit", "--allow-empty")
	check("--author=Human <h@x>", "-q", "--allow-empty", "-m", "--author=Human <h@x>")
	os.WriteFile("a", []byte("1"), 0o600)
	os.WriteFile("b", []byte("1"), 0o600)
	git("add", "a", "b")
	check("only a", "-q", "-m", "only a", "--", "a")
	if got := git("show", "--format=", "--name-only", "HEAD"); got != "a" {
		t.Errorf("committed %q", got)
	}
	os.WriteFile("a", []byte("2"), 0o600)
	check("all", "-q", "-am", "all")
	if b, _ := os.ReadFile("../hook.out"); string(b) != "tokens=\n" {
		t.Errorf("hook saw %q", b)
	}
	if len(*minted) != 0 {
		t.Errorf("commit minted %v", *minted)
	}
	for _, a := range [][]string{
		{"-m", "x", "--author=Human <h@x>"}, {"-m", "--", "--author=Human <h@x>"}, {"-m", "x", "--au=Human <h@x>"},
		{"-m", "x", "-S"}, {"-m", "x", "--gpg-sign"}, {"-m", "x", "--gpg"}, {"-C", "HEAD"}, {"-c", "HEAD"},
		{"-m", "x", "--no-verify"}, {"--allow-empty"}, {"--no-edit"}, {"-m", "x", "-F", "y"}, {},
	} {
		if _, err := commitArgs(a); err == nil {
			t.Errorf("accepted %q", a)
		}
	}
}

func TestIdentityLookupToken(t *testing.T) {
	var minted []string
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "POST":
			b, _ := io.ReadAll(r.Body)
			minted = append(minted, string(b))
			fmt.Fprint(w, `{"token":"ghs_profile"}`)
		case r.URL.Path == "/app":
			fmt.Fprint(w, `{"slug":"bot"}`)
		case strings.HasPrefix(r.URL.Path, "/users/"):
			fmt.Fprintf(w, `{"id":%d}`, map[string]int{"Bearer ghs_profile": 1, "Bearer ghs_given": 2}[r.Header.Get("Authorization")])
		}
	})
	c.cfg.InstallationID = "42"
	// A caller's token is reused, so push never mints a second one.
	if id, err := c.botIdentity("ghs_given"); err != nil || id.Email != "2+bot[bot]@users.noreply.github.com" || len(minted) != 0 {
		t.Errorf("%v %v minted %v", id, err, minted)
	}
	// Otherwise the lookup's token can only read metadata, and isn't kept.
	c.cacheDir = t.TempDir()
	if id, err := c.botIdentity(""); err != nil || id.Email != "1+bot[bot]@users.noreply.github.com" {
		t.Errorf("%v %v", id, err)
	}
	if fmt.Sprint(minted) != `[{"permissions":{"metadata":"read"}}]` {
		t.Errorf("minted %v", minted)
	}
	if _, err := os.Stat(c.tokenCache("42")); err == nil {
		t.Error("profile token was cached")
	}
}

func TestPR(t *testing.T) {
	host, _, _ := writeRepo(t)
	bodyFile := filepath.Join(t.TempDir(), "body.md")
	os.WriteFile(bodyFile, []byte("from file"), 0o600)
	for _, tc := range []struct {
		args []string
		path string
		want map[string]any
	}{
		{[]string{"create", "--title", "T", "--body", "B"}, "pulls",
			map[string]any{"title": "T", "body": "B", "head": "feat/x", "base": "main", "draft": false}},
		{[]string{"create", "--title", "T", "--body-file", bodyFile, "--base", "dev", "--draft"}, "pulls",
			map[string]any{"title": "T", "body": "from file", "head": "feat/x", "base": "dev", "draft": true}},
		{[]string{"comment", "3", "--body-file", "-"}, "issues/3/comments", map[string]any{"body": "from stdin"}},
		{[]string{"reply", "3", "77", "--body", "B"}, "pulls/3/comments/77/replies", map[string]any{"body": "B"}},
	} {
		c, minted, posts := writeAPI(t, host, "")
		var out bytes.Buffer
		if err := pr(c, tc.args, strings.NewReader("from stdin"), &out); err != nil {
			t.Errorf("%v: %v", tc.args, err)
			continue
		}
		if got := posts["/repos/acme/widgets/"+tc.path]; len(posts) != 1 || fmt.Sprint(got) != fmt.Sprint(tc.want) {
			t.Errorf("%v: posted %v", tc.args, posts)
		}
		perm := "[map[pull_requests:write]]"
		if tc.args[0] == "create" { // it also reads the head and base refs
			perm = "[map[contents:read pull_requests:write]]"
		}
		if got := fmt.Sprint(*minted); got != perm {
			t.Errorf("%v: minted %s", tc.args, got)
		}
		if out.String() != "https://github.com/acme/widgets/result\n" {
			t.Errorf("%v: printed %q", tc.args, out.String())
		}
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestPRCreateHint(t *testing.T) {
	host, _, _ := writeRepo(t)
	for msg, hint := range map[string]bool{
		"not all refs are readable":        false, // a permission problem; the branch may well be pushed
		"No commits between main and feat": true,
	} {
		c, _, _ := writeAPI(t, host, "")
		next := c.http.Transport
		c.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
			if !strings.HasSuffix(r.URL.Path, "/pulls") {
				return next.RoundTrip(r)
			}
			w := httptest.NewRecorder()
			w.WriteHeader(422)
			fmt.Fprintf(w, `{"message":"Validation Failed","errors":[{"message":%q}]}`, msg)
			return w.Result(), nil
		})
		err := pr(c, []string{"create", "--title", "T"}, nil, io.Discard)
		if err == nil || !strings.Contains(err.Error(), msg) || strings.Contains(err.Error(), "ghapp push") != hint {
			t.Errorf("%s: want hint %v, got %v", msg, hint, err)
		}
	}
}

func TestPRRejectsBadArgs(t *testing.T) {
	for _, a := range []string{"", "merge 3", "review 3 --body x", "create", "create --body x", "create --title x extra",
		"comment --body x", "comment 3", "comment 3/merge --body x", "comment 3 --title x --body y",
		"reply 3 --body x", "reply 3 ../7 --body x", "comment 3 --body x --body-file y"} {
		if _, err := parsePR(strings.Fields(a), strings.NewReader("")); err == nil {
			t.Errorf("accepted %q", a)
		}
	}
}
