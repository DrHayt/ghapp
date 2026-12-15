// Command ghapp lets agents commit, push, and open pull requests as a GitHub App
// instead of as the human whose machine they run on.
package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"
)

const usage = `ghapp — act as a GitHub App for git and gh

Usage:
  ghapp exec -- <cmd> [args...]   run cmd with the app's token and bot identity
                                  (e.g. ghapp exec -- git push; ghapp exec -- gh pr create)
  ghapp commit -m MSG [-a] [--amend] [-- paths...]
                                  git commit as the bot
  ghapp push                      push the current branch to origin; never the default
                                  branch, never a force push
  ghapp pr create|comment|reply   open a pull request, comment, or answer a review
                                  thread (run "ghapp pr" for the flags)
  ghapp read <resource> [host/]<owner>/<repo> [number|ref]
                                  fetch PR, issue, or CI data; GET only, read-only token
  ghapp doctor [[host/]owner/repo]
                                  list granted and missing app permissions
  ghapp setup-git [--undo]        make plain git in this repo commit/push as the app
  ghapp token [[host/]owner/repo] print an installation token
  ghapp whoami                    print the app's bot name and email
  ghapp git-credential get        git credential helper (used by exec/setup-git)

Config: ~/.config/ghapp/config.json {"app_id": "...", "private_key_path": "..."}
        or GHAPP_APP_ID / GHAPP_PRIVATE_KEY_PATH (optional GHAPP_INSTALLATION_ID,
        GHAPP_API_URL, GHAPP_HOST, GHAPP_CONFIG). Apps for other hosts go under
        "hosts": {"foo.ghe.com": {"app_id": "...", "private_key_path": "..."}};
        the host comes from the argument, GHAPP_HOST, or the origin remote.
`

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			os.Exit(ee.ExitCode())
		}
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Print(usage)
		return nil
	}
	// The host picks the app: [host/]owner/repo arguments name it, git passes it
	// to the credential helper, and otherwise loadConfig follows origin.
	host := ""
	switch args[0] {
	case "token", "doctor":
		if len(args) > 1 {
			host, args[1] = cutHost(args[1])
		}
	case "read":
		if len(args) > 2 {
			host, args[2] = cutHost(args[2])
		}
	case "git-credential":
		if len(args) < 2 || args[1] != "get" {
			return nil // store/erase: tokens are cached by ghapp itself
		}
		attrs := credentialAttrs(os.Stdin)
		cfg, err := loadConfig(attrs["host"])
		if errors.Is(err, errNoApp) || attrs["host"] == "" {
			return nil // not ours; let git try other helpers or prompt
		}
		if err != nil {
			return err
		}
		c, err := newClient(cfg)
		if err != nil {
			return err
		}
		return credentialGet(c, attrs, os.Stdout)
	}
	cfg, err := loadConfig(host)
	if err != nil {
		return err
	}
	c, err := newClient(cfg)
	if err != nil {
		return err
	}
	switch args[0] {
	case "token":
		owner, repo := originRepo(cfg.Host)
		if len(args) > 1 {
			owner, repo, _ = strings.Cut(args[1], "/")
		}
		t, err := c.installationToken(owner, repo)
		if err != nil {
			return err
		}
		fmt.Println(t.Token)
		return nil
	case "whoami":
		id, err := c.botIdentity("")
		if err != nil {
			return err
		}
		fmt.Printf("%s <%s>\n", id.Name, id.Email)
		return nil
	case "exec":
		cmd := args[1:]
		if len(cmd) > 0 && cmd[0] == "--" {
			cmd = cmd[1:]
		}
		if len(cmd) == 0 {
			return errors.New("ghapp exec: missing command")
		}
		return execAs(c, cmd)
	case "commit":
		return commit(c, args[1:])
	case "push":
		return pushBranch(c, args[1:])
	case "pr":
		return pr(c, args[1:], os.Stdin, os.Stdout)
	case "read":
		return read(c, args[1:], os.Stdout)
	case "doctor":
		owner, repo := originRepo(cfg.Host)
		if len(args) > 1 {
			owner, repo, _ = strings.Cut(args[1], "/")
		}
		return doctor(c, owner, repo, os.Stdout)
	case "setup-git":
		return setupGit(c, len(args) > 1 && args[1] == "--undo")
	}
	return fmt.Errorf("ghapp: unknown command %q\n\n%s", args[0], usage)
}

// cutHost splits "host/owner/repo" into host and "owner/repo"; "owner/repo" has no host.
func cutHost(arg string) (string, string) {
	if strings.Count(arg, "/") == 2 {
		host, rest, _ := strings.Cut(arg, "/")
		return host, rest
	}
	return "", arg
}

// credentialAttrs reads the key=value request of git's credential helper protocol.
func credentialAttrs(in io.Reader) map[string]string {
	attrs := map[string]string{}
	sc := bufio.NewScanner(in)
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), "=")
		if !ok {
			break
		}
		attrs[k] = v
	}
	return attrs
}

// credentialGet implements the `get` action of git's credential helper protocol.
func credentialGet(c *client, attrs map[string]string, out io.Writer) error {
	if !strings.EqualFold(attrs["host"], c.cfg.Host) {
		return nil // not ours; let git try other helpers or prompt
	}
	owner, repo := splitRepoPath(attrs["path"])
	if owner == "" {
		owner, repo = originRepo(c.cfg.Host)
	}
	t, err := c.installationToken(owner, repo)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "username=x-access-token\npassword=%s\n", t.Token)
	return err
}

// sshBlocked replaces ssh; the trailing # drops the arguments git appends.
const sshBlocked = "echo 'ghapp: SSH is disabled so the human key is never used; use an https remote' >&2; exit 1 #"

// DECISION: hand the token to stock git/gh rather than commit via the API
// (see docs/decisions/0001-inject-app-token-into-stock-git-and-gh.md).
// gitSettings are the config entries that route git's GitHub traffic through the app.
// The empty helper value clears any earlier helpers (osxkeychain, gh auth git-credential)
// so the human's credentials can never be picked up.
func gitSettings(c *client) ([][2]string, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	base := "https://" + c.cfg.Host
	settings := [][2]string{
		// Fail closed: if any rewrite below is beaten, SSH must not use the human's key.
		// An inherited GIT_SSH_COMMAND outranks core.sshCommand, hence both.
		{"protocol.ssh.allow", "never"},
		{"core.sshCommand", sshBlocked},
		{"credential." + base + ".helper", ""},
		{"credential." + base + ".helper", "!'" + strings.ReplaceAll(self, "'", `'\''`) + "' git-credential"},
		{"credential." + base + ".useHttpPath", "true"},
	}
	// insteadOf matches case-sensitively, so also cover origin's spelling of the host.
	spellings := []string{c.cfg.Host}
	if s := originHostSpelling(c.cfg.Host); s != "" && s != c.cfg.Host {
		spellings = append(spellings, s)
	}
	for _, h := range spellings {
		settings = append(settings,
			[2]string{"url." + base + "/.insteadOf", "git@" + h + ":"},
			[2]string{"url." + base + "/.insteadOf", "ssh://git@" + h + "/"})
	}
	// The human may rewrite https://host/ to SSH globally. Git prefers the longest
	// match, so rules that include the owner win. pushInsteadOf beats insteadOf on
	// push, so it needs the same rules.
	if owner, _ := originRepo(c.cfg.Host); owner != "" {
		target := base + "/" + owner + "/"
		for _, h := range spellings {
			for _, from := range []string{"https://" + h + "/" + owner + "/", "git@" + h + ":" + owner + "/", "ssh://git@" + h + "/" + owner + "/"} {
				settings = append(settings,
					[2]string{"url." + target + ".insteadOf", from},
					[2]string{"url." + target + ".pushInsteadOf", from})
			}
		}
	}
	return settings, nil
}

// originHostSpelling returns host as origin spells it (e.g. "Foo.ghe.com"), or "".
func originHostSpelling(host string) string {
	r := originURL()
	if !strings.EqualFold(remoteHost(r), host) {
		return ""
	}
	if i := strings.Index(strings.ToLower(r), strings.ToLower(host)); i >= 0 {
		return r[i : i+len(host)]
	}
	return ""
}

func execAs(c *client, argv []string) error {
	owner, repo := originRepo(c.cfg.Host)
	t, err := c.installationToken(owner, repo)
	if err != nil {
		return err
	}
	env, err := appEnv(c, t.Token)
	if err != nil {
		return err
	}
	return runAs(c, argv, env)
}

func identityEnv(id *identity) []string {
	return []string{
		"GIT_AUTHOR_NAME=" + id.Name, "GIT_AUTHOR_EMAIL=" + id.Email,
		"GIT_COMMITTER_NAME=" + id.Name, "GIT_COMMITTER_EMAIL=" + id.Email,
	}
}

// tokenlessEnv is the environment without the GitHub tokens gh would pick up, so
// hooks and child processes can't act as the human through them.
func tokenlessEnv() []string {
	return slices.DeleteFunc(os.Environ(), func(kv string) bool {
		k, _, _ := strings.Cut(kv, "=")
		return slices.Contains([]string{"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN"}, k)
	})
}

// appEnv is the environment that makes git and gh act as the app with tok.
func appEnv(c *client, tok string) ([]string, error) {
	id, err := c.botIdentity(tok)
	if err != nil {
		return nil, err
	}
	settings, err := gitSettings(c)
	if err != nil {
		return nil, err
	}
	env := tokenlessEnv()
	n, _ := strconv.Atoi(os.Getenv("GIT_CONFIG_COUNT"))
	for _, kv := range settings {
		env = append(env,
			fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", n, kv[0]),
			fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", n, kv[1]))
		n++
	}
	env = append(env,
		fmt.Sprintf("GIT_CONFIG_COUNT=%d", n),
		"GIT_SSH_COMMAND="+sshBlocked,
		"GH_TOKEN="+tok,
		"GITHUB_TOKEN="+tok,
	)
	env = append(env, identityEnv(id)...)
	if c.cfg.Host != "github.com" {
		env = append(env, "GH_HOST="+c.cfg.Host, "GH_ENTERPRISE_TOKEN="+tok)
	}
	return env, nil
}

// runAs runs argv with env and explains permission failures.
func runAs(c *client, argv, env []string) error {
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if fi, err := os.Stderr.Stat(); err == nil && fi.Mode()&os.ModeCharDevice != 0 {
		return cmd.Run() // a human's terminal: keep progress bars and prompts working
	}
	// Agents run without a terminal; watch stderr so permission failures get explained.
	tail := &tailWriter{}
	cmd.Stderr = io.MultiWriter(os.Stderr, tail)
	// Don't hang on background children (git maintenance) that inherit stderr.
	cmd.WaitDelay = 2 * time.Second
	err := cmd.Run()
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil
	}
	if err != nil {
		if h := c.hint(argv, string(tail.b)); h != "" {
			fmt.Fprintln(os.Stderr, h)
		}
	}
	return err
}

// tailWriter keeps the last 64 KiB written to it.
type tailWriter struct{ b []byte }

func (w *tailWriter) Write(p []byte) (int, error) {
	const limit = 64 << 10
	w.b = append(w.b, p...)
	if len(w.b) > limit {
		w.b = append([]byte(nil), w.b[len(w.b)-limit:]...)
	}
	return len(p), nil
}

func originURL() string {
	out, err := exec.Command("git", "remote", "get-url", "origin").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// originRepo returns owner/repo of the current directory's origin remote, if it is on host.
func originRepo(host string) (string, string) {
	return parseRemote(host, originURL())
}

// originHost returns the lowercased host of the origin remote, or "".
func originHost() string { return remoteHost(originURL()) }

// remoteHost returns the lowercased host of an https, ssh:// or scp-style
// (git@host:path) remote. An HTTP(S) port is kept, since it is part of the GitHub
// host (as in git credential requests); an SSH port is not.
func remoteHost(remote string) string {
	if strings.Contains(remote, "://") {
		u, err := url.Parse(remote)
		if err != nil {
			return ""
		}
		if u.Scheme == "https" || u.Scheme == "http" {
			return strings.ToLower(u.Host)
		}
		return strings.ToLower(u.Hostname())
	}
	addr, _, ok := strings.Cut(remote, ":")
	if !ok || strings.Contains(addr, "/") {
		return "" // a local path
	}
	_, h, found := strings.Cut(addr, "@")
	if !found {
		h = addr
	}
	return strings.ToLower(h)
}

// parseRemote returns owner/repo of an https, ssh:// or scp-style remote on host.
// Host names match case-insensitively.
func parseRemote(host, remote string) (string, string) {
	if remote == "" || !strings.EqualFold(remoteHost(remote), host) {
		return "", ""
	}
	if strings.Contains(remote, "://") {
		u, err := url.Parse(remote)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http" && u.Scheme != "ssh") {
			return "", ""
		}
		return splitRepoPath(u.Path)
	}
	_, p, _ := strings.Cut(remote, ":")
	return splitRepoPath(p)
}

func splitRepoPath(p string) (string, string) {
	owner, repo, ok := strings.Cut(strings.Trim(p, "/"), "/")
	if !ok {
		return "", ""
	}
	repo, _, _ = strings.Cut(repo, "/")
	return owner, strings.TrimSuffix(repo, ".git")
}
