package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
)

// DECISION: one command per write, each with a token limited to this repo and
// that write, so permission rules can name them. Do not add pass-through flags to
// push, or merge/approve commands (see docs/decisions/0004-one-command-per-write.md).

const prUsage = `usage:
  ghapp pr create --title T [--body B | --body-file F] [--base BRANCH] [--draft]
  ghapp pr comment <number> (--body B | --body-file F)
  ghapp pr reply <number> <review-comment-id> (--body B | --body-file F)

--body-file - reads stdin. The repository is the one origin points at.`

var (
	permPush       = map[string]string{"contents": "write"}
	permPushWF     = map[string]string{"contents": "write", "workflows": "write"}
	permPullsWrite = map[string]string{"pull_requests": "write"}
)

// writeTarget returns the origin repo, the only one the write commands act on.
func writeTarget(c *client) (owner, repo string, err error) {
	owner, repo = originRepo(c.cfg.Host)
	if owner == "" || repo == "" {
		return "", "", fmt.Errorf("ghapp: run this inside a clone whose origin is on %s", c.cfg.Host)
	}
	return owner, repo, nil
}

// currentBranch returns the checked-out branch. It reads the full ref, since git's
// short form changes when a tag has the same name.
func currentBranch() (string, error) {
	out, err := exec.Command("git", "symbolic-ref", "--quiet", "HEAD").Output()
	b, ok := strings.CutPrefix(strings.TrimSpace(string(out)), "refs/heads/")
	if err != nil || !ok {
		return "", errors.New("ghapp: no branch is checked out")
	}
	return b, nil
}

func (c *client) defaultBranch(owner, repo, tok string) (string, error) {
	var r struct {
		DefaultBranch string `json:"default_branch"`
	}
	if err := c.do("GET", "/repos/"+owner+"/"+repo, tok, nil, &r); err != nil {
		return "", err
	}
	if r.DefaultBranch == "" {
		return "", fmt.Errorf("ghapp: GitHub did not report the default branch of %s/%s", owner, repo)
	}
	return r.DefaultBranch, nil
}

// pushBranch pushes the current branch to the same name on origin. It takes no
// arguments: anything more (force, deletes, tags, other refs) needs exec.
func pushBranch(c *client, args []string) error {
	if len(args) > 0 {
		return errors.New("ghapp push: takes no arguments; it pushes the current branch to the same name on origin and sets its upstream")
	}
	owner, repo, err := writeTarget(c)
	if err != nil {
		return err
	}
	branch, err := currentBranch()
	if err != nil {
		return err
	}
	ref := "refs/heads/" + branch
	sha, err := exec.Command("git", "rev-parse", "--verify", "--quiet", ref+"^{commit}").Output()
	if err != nil {
		return fmt.Errorf("ghapp push: branch %s has no commits", branch)
	}
	var t *token
	if touchesWorkflows(ref) {
		// The app may lack this permission, and GitHub may not need it for these
		// commits, so a refusal here falls through to the plain token.
		t, _ = c.scopedToken(owner, repo, permPushWF)
	}
	if t == nil {
		if t, err = c.scopedToken(owner, repo, permPush); err != nil {
			return err
		}
	}
	def, err := c.defaultBranch(owner, repo, t.Token)
	if err != nil {
		return err
	}
	if branch == def {
		return fmt.Errorf("ghapp push: refusing to push to the default branch %s; create a branch first", def)
	}
	// git must use this token, not the full one that `ghapp git-credential` returns.
	helper := "credential.https://" + c.cfg.Host + ".helper"
	env, err := appEnv(c, t.Token,
		[2]string{helper, ""},
		[2]string{helper, `!f() { test "$1" = get && echo username=x-access-token && echo "password=$GH_TOKEN"; }; f`})
	if err != nil {
		return err
	}
	// The URL and full refspec keep remote.origin.* and push.* config (pushurl,
	// mirror, "+" refspecs) from changing what is pushed or where.
	err = runAs(c, []string{"git", "push", "--no-follow-tags", "--recurse-submodules=no",
		"https://" + c.cfg.Host + "/" + owner + "/" + repo + ".git", ref + ":" + ref}, env)
	if err != nil {
		return err
	}
	// Pushing to a URL skips the bookkeeping that `git push -u origin` does.
	for _, a := range [][]string{
		{"update-ref", "refs/remotes/origin/" + branch, strings.TrimSpace(string(sha))},
		{"config", "branch." + branch + ".remote", "origin"},
		{"config", "branch." + branch + ".merge", ref},
	} {
		if out, err := exec.Command("git", a...).CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "ghapp push: pushed, but could not record the upstream: git %s: %s\n", a[0], strings.TrimSpace(string(out)))
			break
		}
	}
	return nil
}

// touchesWorkflows reports whether commits not yet on origin change a workflow,
// which GitHub only accepts from a token with the workflows permission.
func touchesWorkflows(ref string) bool {
	out, err := exec.Command("git", "log", "-m", "--format=", "--name-only", ref,
		"--not", "--remotes=origin", "--", ":/.github/workflows").Output()
	return err == nil && len(strings.TrimSpace(string(out))) > 0
}

// commit runs git commit as the bot. It needs no token, so none is in its environment.
func commit(c *client, args []string) error {
	for _, a := range args {
		if a == "--" {
			break
		}
		// git accepts abbreviations; --au is the shortest unambiguous one.
		if name, _, _ := strings.Cut(a, "="); len(name) >= 4 && strings.HasPrefix("--author", name) {
			return errors.New("ghapp commit: --author is not allowed; commits are authored by the bot")
		}
	}
	id, err := c.botIdentity()
	if err != nil {
		return err
	}
	// The human's signing key must not vouch for the bot's commits.
	cmd := exec.Command("git", append([]string{"-c", "commit.gpgSign=false", "commit"}, args...)...)
	cmd.Env = append(os.Environ(), identityEnv(id)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}

// prRequest is a parsed `ghapp pr` command line.
type prRequest struct {
	action, number, comment string
	title, body, base       string
	draft                   bool
}

func parsePR(args []string, stdin io.Reader) (*prRequest, error) {
	fail := func(msg string) (*prRequest, error) {
		return nil, fmt.Errorf("ghapp pr: %s\n\n%s", msg, prUsage)
	}
	if len(args) == 0 {
		return fail("missing subcommand")
	}
	r := &prRequest{action: args[0]}
	args = args[1:]
	var ids []*string
	switch r.action {
	case "create":
	case "comment":
		ids = []*string{&r.number}
	case "reply":
		ids = []*string{&r.number, &r.comment}
	default:
		return fail("unknown subcommand " + r.action)
	}
	for _, dst := range ids {
		if len(args) == 0 || !numberRE.MatchString(args[0]) {
			return fail(r.action + " needs numeric IDs first")
		}
		*dst, args = args[0], args[1:]
	}
	fs := flag.NewFlagSet("pr", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&r.body, "body", "", "")
	file := fs.String("body-file", "", "")
	if r.action == "create" {
		fs.StringVar(&r.title, "title", "", "")
		fs.StringVar(&r.base, "base", "", "")
		fs.BoolVar(&r.draft, "draft", false, "")
	}
	if err := fs.Parse(args); err != nil {
		return fail(err.Error())
	}
	if fs.NArg() > 0 {
		return fail("unexpected argument " + fs.Arg(0))
	}
	if *file != "" {
		if r.body != "" {
			return fail("use --body or --body-file, not both")
		}
		var b []byte
		var err error
		if *file == "-" {
			b, err = io.ReadAll(stdin)
		} else {
			b, err = os.ReadFile(*file)
		}
		if err != nil {
			return nil, err
		}
		r.body = string(b)
	}
	if r.action == "create" && strings.TrimSpace(r.title) == "" {
		return fail("create needs --title")
	}
	if r.action != "create" && strings.TrimSpace(r.body) == "" {
		return fail(r.action + " needs --body or --body-file")
	}
	return r, nil
}

// pr opens a pull request, comments on one, or replies in a review thread, and
// prints the URL of the result.
func pr(c *client, args []string, stdin io.Reader, out io.Writer) error {
	r, err := parsePR(args, stdin)
	if err != nil {
		return err
	}
	owner, repo, err := writeTarget(c)
	if err != nil {
		return err
	}
	head := ""
	if r.action == "create" {
		if head, err = currentBranch(); err != nil {
			return err
		}
	}
	t, err := c.scopedToken(owner, repo, permPullsWrite)
	if err != nil {
		return err
	}
	base := "/repos/" + owner + "/" + repo
	path, body := "", map[string]any{"body": r.body}
	switch r.action {
	case "create":
		if r.base == "" {
			if r.base, err = c.defaultBranch(owner, repo, t.Token); err != nil {
				return err
			}
		}
		path = base + "/pulls"
		body["title"], body["head"], body["base"], body["draft"] = r.title, head, r.base, r.draft
	case "comment":
		path = base + "/issues/" + r.number + "/comments" // PR conversations live under issues
	case "reply":
		path = base + "/pulls/" + r.number + "/comments/" + r.comment + "/replies"
	}
	var res struct {
		HTMLURL string `json:"html_url"`
	}
	if err := c.do("POST", path, t.Token, body, &res); err != nil {
		if r.action == "create" && strings.Contains(err.Error(), ": 422 ") {
			err = fmt.Errorf("%w\nghapp: is %s pushed (`ghapp push`), with commits that %s lacks and no open pull request?", err, head, r.base)
		}
		return err
	}
	_, err = fmt.Fprintln(out, res.HTMLURL)
	return err
}
