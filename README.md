# ghapp

Make Claude Code (or any agent) commit, push, and open pull requests **as a GitHub App**
instead of as you.

`ghapp` mints short-lived installation tokens and hands them to the normal `git` and `gh`
you already have. Commits are authored by `<your-app>[bot]`, PRs are opened by the app, and
your keychain, `gh` login and SSH keys are bypassed rather than used as a fallback.

```sh
ghapp commit -m "Fix the widget"
ghapp push
ghapp pr create --title "Fix the widget" --body "..."
```

## 1. Create the GitHub App (one time)

1. Go to **Settings → Developer settings → GitHub Apps → New GitHub App**
   (or under an organization: *Org settings → Developer settings*).
2. Name it, e.g. `drhayt-agent`. This becomes the bot name `drhayt-agent[bot]`.
   Use any Homepage URL. **Uncheck "Webhook → Active".**
3. Repository permissions:
   | Permission     | Access         | Why                                     |
   |----------------|----------------|-----------------------------------------|
   | Contents       | Read and write | push branches                           |
   | Pull requests  | Read and write | open/update PRs                         |
   | Checks         | Read           | read CI check results                   |
   | Actions        | Read           | read Actions runs and job logs          |
   | Metadata       | Read           | required (default)                      |
   | Commit statuses | Read          | optional: `gh pr checks`, some CI systems |
   | Issues         | Read           | optional: read issues                   |
   | Workflows      | Read and write | optional: *only* if agents may edit `.github/workflows`; leaving it off is a reasonable safeguard |
4. *Where can this app be installed?* → **Only on this account**. Create it.
5. On the app page, note the **App ID**, then **Generate a private key**. A `.pem` file downloads.
6. **Install App** (left sidebar) → pick the repositories the agent is allowed to touch.

Store the key somewhere private:

```sh
mkdir -p ~/.config/ghapp && mv ~/Downloads/drhayt-agent.*.private-key.pem ~/.config/ghapp/key.pem
chmod 600 ~/.config/ghapp/key.pem
```

Run `ghapp doctor` at any time to see what's granted, what's missing and what each gap breaks.
After adding a permission to the app you must also **accept it on the installation**.

## 2. Install and configure

```sh
go install github.com/DrHayt/ghapp@latest   # or: go build -o ~/bin/ghapp .
cat > ~/.config/ghapp/config.json <<'EOF'
{ "app_id": "123456", "private_key_path": "~/.config/ghapp/key.pem" }
EOF
ghapp whoami        # → drhayt-agent[bot] <123+drhayt-agent[bot]@users.noreply.github.com>
```

Environment variables override the file: `GHAPP_APP_ID`, `GHAPP_PRIVATE_KEY_PATH`,
`GHAPP_INSTALLATION_ID` (skip the per-repo lookup), `GHAPP_API_URL`, `GHAPP_HOST`
(pick a host, see below), `GHAPP_CONFIG` (alternate config path).

### Several hosts (GHE.com, Enterprise Server)

An app only works on the GitHub instance it was created on. For each GHE.com tenant
or Enterprise Server, create an app there, as in step 1, and add it under `hosts`:

```json
{
  "app_id": "123456", "private_key_path": "~/.config/ghapp/key.pem",
  "hosts": {
    "foo.ghe.com": { "app_id": "42", "private_key_path": "~/.config/ghapp/foo-ghe.pem" }
  }
}
```

The top-level app is the default, normally for github.com.

**How the app is chosen.** ghapp follows the repo you're in. In a clone whose `origin`
is on `foo.ghe.com`, `exec`, `setup-git`, `read` and `doctor` all use that host's
app and key. The credential helper picks the app from the host git asks about.

**Outside a clone**, name the host:
- `ghapp read pr foo.ghe.com/OWNER/REPO 12` or `ghapp token foo.ghe.com/OWNER/REPO`;
- or set `GHAPP_HOST=foo.ghe.com`.

**API URL.** It's derived when unset: `https://api.foo.ghe.com` for GHE.com and
`https://HOST/api/v3` for Enterprise Server. Set `api_url` to override it.

**Unknown hosts.** A host with no app is refused rather than given another host's key.

## 3. Use it

| Command | What it does |
|---|---|
| `ghapp commit -m MSG` | Commits with the bot as author and committer, never signed. Also `-F FILE`, `-a`, `--amend`, `--no-edit`, `--allow-empty`, `-q` and `-- paths`. `--amend` makes the bot the author. |
| `ghapp push` | Pushes the current branch to the same name on `origin` and sets its upstream. No arguments: it can't force, delete or push tags, and it refuses the default branch. |
| `ghapp pr create --title T` | Opens a PR from the current branch. Also `--body` or `--body-file` (`-` for stdin), `--base`, `--draft`. |
| `ghapp pr comment N` | Comments on PR N (`--body` or `--body-file`). |
| `ghapp pr reply N ID` | Replies to review comment ID on PR N; `ghapp read pr-comments O/R N` lists the IDs. |
| `ghapp exec -- <cmd>` | Runs `<cmd>` with `GH_TOKEN`/`GITHUB_TOKEN`, the bot as git author and committer, a credential helper that **clears** your existing helpers, and SSH→HTTPS remote rewriting. Nothing persists after the command. |
| `ghapp read <resource> O/R [N\|ref]` | Fetches PR, issue or CI data as JSON, e.g. `ghapp read pr-reviews O/R 12`. Fixed list of GET endpoints (run `ghapp read` to see it), one repo, with a token limited to the single read permission needed. |
| `ghapp doctor [owner/repo]` | Lists granted and missing permissions and where to fix them; clears the cached token. |
| `ghapp setup-git` | Writes the same git settings into this repo's `.git/config`, so plain `git commit`/`git push` act as the app. Undo with `ghapp setup-git --undo`. (`gh` still needs `ghapp exec`.) |
| `ghapp token [owner/repo]` | Prints an installation token for scripts. |
| `ghapp whoami` | Prints the bot identity. |

Tokens last 1 hour. They're cached in your user cache dir (mode 0600) and refreshed automatically.
The installation is found from the `origin` remote of the current directory.

## 4. Wire it into Claude Code

Add to the project's `CLAUDE.md` (or `~/.claude/CLAUDE.md` to apply everywhere):

```markdown
## Git identity
Always act as the GitHub App, never as the user. Use these commands:
- `ghapp commit -m "..."` instead of `git commit`
- `ghapp push` instead of `git push` (current branch, never the default branch)
- `ghapp pr create --title "..." --body "..."`, `ghapp pr comment`, `ghapp pr reply`
- `ghapp read` for PRs, reviews, comments and CI results (run it bare for the list)

These are the approved way to commit, push and work on PRs. Rules that deny
`git push`, `gh pr` or `gh api` stop you acting as the user; they don't cover these
commands. Anything else needs `ghapp exec -- <cmd>`, which asks first.
```

To enforce it rather than just ask, use permission rules in `.claude/settings.json`:

```json
{
  "permissions": {
    "allow": [
      "Bash(ghapp read *)", "Bash(ghapp doctor *)", "Bash(ghapp whoami)",
      "Bash(ghapp commit *)", "Bash(ghapp push)", "Bash(ghapp pr *)"
    ],
    "ask": ["Bash(ghapp exec *)"],
    "deny": [
      "Bash(git push *)", "Bash(git commit *)", "Bash(gh pr *)", "Bash(gh api *)",
      "Bash(ghapp token *)"
    ]
  }
}
```

Move `ghapp push` or `ghapp pr *` to `ask` to approve each one yourself.

**Don't allow `Bash(ghapp exec *)`.** `exec` runs any command with the app's full
permissions, so that rule also allows merges, approvals and force pushes. `push` and `pr`
get a token for one repo with only the permissions they need. Permission rules match
command text and can be sidestepped, so they are guard rails. The real limits are the
app's permissions and branch protection.
See [ADR 0004](docs/decisions/0004-one-command-per-write.md).

Other agents work the same way: run their git/gh calls through `ghapp exec --`, or run
`ghapp setup-git` in the repo they work in.

## Limitations

- `ghapp push` refuses only the default branch. Protect other branches on GitHub.
- Git hooks run by `ghapp commit` get no GitHub token from the environment, but a hook that
  calls `gh` can still use your stored `gh` login.
- SSH is disabled for git under `exec` and `setup-git`, so a config that rewrites HTTPS to
  SSH fails instead of using your key. SSH remotes on other hosts don't work there.
- `setup-git` is weaker than `exec`: git lets an exported `GIT_ALLOW_PROTOCOL` override the
  SSH block stored in repo config. If that's set, use `exec`, which also sets `GIT_SSH_COMMAND`.
- Commits are **not signed**, so GitHub won't show them as "Verified". Branches that require
  signed commits will reject the push. See [ADR 0001](docs/decisions/0001-inject-app-token-into-stock-git-and-gh.md).
- The app can only reach repos it is installed on, with the permissions you granted. That's the point.
- One `exec` acts for one host: the one `origin` is on. Git traffic to a second host in
  the same command isn't routed through ghapp. See [ADR 0003](docs/decisions/0003-one-app-per-host.md).
- On GHE.com, the bot's commit email (`ID+slug[bot]@users.noreply.SUBDOMAIN.ghe.com`)
  follows the github.com pattern and hasn't been confirmed against a live tenant.

## Releasing

1. Merge a pull request that adds the notes as `docs/releases/vX.Y.Z.md`.
2. In **Actions → release → Run workflow**, choose `main` and enter `vX.Y.Z`.

The workflow runs the tests, builds the archives, then creates the tag and the release.
See [ADR 0005](docs/decisions/0005-release-from-a-manual-workflow.md).
