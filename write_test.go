package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// writeRepo enters a new clone of acme/widgets on branch feat/x. Pushes to GitHub
// land in the bare repo it returns. The human's git config is hostile on purpose.
func writeRepo(t *testing.T) (bare string, git func(args ...string) string) {
	t.Helper()
	tmp := t.TempDir()
	bare = filepath.Join(tmp, "bare.git")
	work := filepath.Join(tmp, "work")
	t.Setenv("HOME", tmp)
	t.Setenv("XDG_CONFIG_HOME", tmp)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_TERMINAL_PROMPT", "0")
	git = func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q", "--bare", bare)
	git("init", "-q", "-b", "main", work)
	t.Chdir(work)
	git("config", "--global", "user.name", "Human")
	git("config", "--global", "user.email", "human@example.com")
	git("config", "--global", "commit.gpgSign", "true")
	git("config", "--global", "gpg.program", "false") // signing would fail
	git("config", "--global", "push.followTags", "true")
	// The longest match wins, so this beats ghapp's own rewrites.
	git("config", "--global", "url."+bare+".insteadOf", "https://github.com/acme/widgets.git")
	git("config", "--global", "url."+bare+".pushInsteadOf", "https://github.com/acme/widgets.git")
	git("remote", "add", "origin", "git@github.com:acme/widgets.git")
	git("config", "remote.origin.pushurl", filepath.Join(tmp, "wrong.git"))
	git("config", "remote.origin.push", "+refs/heads/*:refs/heads/*")
	git("-c", "commit.gpgSign=false", "commit", "-q", "--allow-empty", "-m", "first")
	git("checkout", "-q", "-b", "feat/x")
	return bare, git
}

// writeAPI fakes the GitHub endpoints the write commands use and records the
// permissions of each minted token and each POSTed body by path.
func writeAPI(t *testing.T, denied string) (c *client, minted *[]string, posts map[string]map[string]any) {
	minted, posts = &[]string{}, map[string]map[string]any{}
	c = testClient(t, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		switch k := r.Method + " " + r.URL.Path; k {
		case "GET /repos/acme/widgets/installation":
			fmt.Fprint(w, `{"id":42}`)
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
	writeCache(filepath.Join(c.cacheDir, "identity-github.com-1.json"), identity{"bot[bot]", "9+bot[bot]@x"})
	return c, minted, posts
}

func TestPushSendsOnlyTheCurrentBranch(t *testing.T) {
	bare, git := writeRepo(t)
	c, minted, _ := writeAPI(t, "")
	git("-c", "commit.gpgSign=false", "-c", "tag.gpgSign=false", "tag", "-a", "v1", "-m", "v1")
	git("tag", "feat/x") // makes the short branch name ambiguous
	// The hook sees what git was given: the reduced token, also as its credential.
	hook := "#!/bin/sh\n{ echo \"$GH_TOKEN\"; printf 'protocol=https\\nhost=github.com\\npath=acme/widgets.git\\n\\n' | git credential fill; } > ../hook.out\n"
	if err := os.WriteFile(".git/hooks/pre-push", []byte(hook), 0o700); err != nil {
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
	bare, git := writeRepo(t)
	c, _, _ := writeAPI(t, "")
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
	if err := pushBranch(c, nil); err == nil || !strings.Contains(err.Error(), "origin is on github.com") {
		t.Errorf("other host: %v", err)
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
			_, git := writeRepo(t)
			c, minted, _ := writeAPI(t, denied)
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
	_, git := writeRepo(t)
	c, minted, _ := writeAPI(t, "")
	t.Setenv("GIT_AUTHOR_NAME", "Human")
	if err := commit(c, []string{"-q", "--allow-empty", "-m", "by the bot"}); err != nil {
		t.Fatal(err)
	}
	if got := git("log", "-1", "--format=%an <%ae>|%cn <%ce>|%s"); got != "bot[bot] <9+bot[bot]@x>|bot[bot] <9+bot[bot]@x>|by the bot" {
		t.Errorf("commit = %q", got)
	}
	if len(*minted) != 0 {
		t.Errorf("commit minted %v", *minted)
	}
	for _, a := range []string{"--author=Human <h@x>", "--author", "--au=Human <h@x>"} {
		if err := commit(c, []string{"--allow-empty", "-m", "x", a}); err == nil || !strings.Contains(err.Error(), "--author") {
			t.Errorf("%s: %v", a, err)
		}
	}
}

func TestPR(t *testing.T) {
	_, _ = writeRepo(t)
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
		c, minted, posts := writeAPI(t, "")
		var out bytes.Buffer
		if err := pr(c, tc.args, strings.NewReader("from stdin"), &out); err != nil {
			t.Errorf("%v: %v", tc.args, err)
			continue
		}
		if got := posts["/repos/acme/widgets/"+tc.path]; len(posts) != 1 || fmt.Sprint(got) != fmt.Sprint(tc.want) {
			t.Errorf("%v: posted %v", tc.args, posts)
		}
		if got := fmt.Sprint(*minted); got != "[map[pull_requests:write]]" {
			t.Errorf("%v: minted %s", tc.args, got)
		}
		if out.String() != "https://github.com/acme/widgets/result\n" {
			t.Errorf("%v: printed %q", tc.args, out.String())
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
