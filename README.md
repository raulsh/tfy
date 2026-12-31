# tfy (thefactory)

tfy, short for thefactory, takes a **unit** of work (a feature, bug fix, improvement or chore) from an idea to a merged pull request. Choose [Claude Code](https://claude.com/claude-code) or [Codex CLI](https://developers.openai.com/codex/noninteractive/) for each stage. Both run headless on your machine.

```
 feedback ─▶ definition ─▶ planning ─▶ executing ─────────────────▶ release
 (Slack)     requirement    spec with    develop → PR(s) → review     CI, notes
             you approve    acceptance   → you merge
                            criteria
```

- **Definition.** The agent writes the requirement: what is needed, and why. You edit it, or ask for a revision, then mark it ready.
- **Planning.** The agent reads the linked repositories and writes a spec with numbered acceptance criteria. You approve it.
- **Executing.** The agent implements the spec in isolated checkouts and commits locally. tfy pushes the branches and opens the pull requests, across as many repositories as the spec touches.
- **Review.** A reviewer run checks each acceptance criterion against the diff. If any criterion is unmet or a finding blocks, the work goes back to development automatically, for a limited number of rounds. Once the pull requests are open you can **Request changes** yourself, even after the review approved. The agent makes them as your request, beyond the spec if need be, and the next review counts them as asked for. **Back to merge** undoes a review you asked for by mistake, as long as the pull requests haven't changed since the approval.
- **Merge.** You merge from the UI, and a merge run takes it from there: it decides the order, and tfy checks each pull request before merging it (unchanged since the review, green, no conflicts). You can also merge on GitHub; tfy notices. If GitHub's rules for the base branch refuse the merge, for example because it needs an approval, tfy hands the unit back to you. You can then tick **Merge as an administrator** to bypass the rules (`gh pr merge --admin`) for that merge only.
- **Release.** The agent writes release notes for users, and tfy follows CI on each merge commit. If CI fails, it offers a follow-up bugfix unit.
- **Feedback.** Units can also start from Slack. tfy polls your channels through `slk` and triages every new message:
  - actionable ones become **proposals** for you to accept;
  - messages about tracked work are attached to it;
  - the rest is set aside as noise.

  You can also pick messages in the Inbox and turn them into a unit yourself.

It runs locally. `tfy serve` is the backend and serves the UI on `127.0.0.1`; `tfy serve --host 0.0.0.0` (or `host: 0.0.0.0` in `~/.tfy/config.yaml`) serves it to your private network too.

## Requirements

- At least one of Claude Code 2.1+ or Codex CLI (tested with 0.178.0 on Linux). Install both to mix them within a unit. See [Accounts](#accounts) for sign-in options.
- [GitHub CLI](https://cli.github.com), signed in (`gh auth login`)
- git
- [slk](https://github.com/raulsh/slk), signed in (`slk configure`); optional, needed only for Slack feedback intake
- To build: Go 1.26 and pnpm

## Install

Every [release](https://github.com/raulsh/tfy/releases) has a `.deb` and a tarball for Linux, amd64 and arm64. Swap `amd64` for `arm64` below as needed.

```sh
# Debian and Ubuntu
gh release download -R raulsh/tfy -p '*_amd64.deb'
sudo apt install ./tfy_*_amd64.deb

# Any Linux: the binary alone, into ~/.local/bin
gh release download -R raulsh/tfy -p '*_linux_amd64.tar.gz'
tar -xzf tfy_*_linux_amd64.tar.gz -C ~/.local/bin tfy
```

From source, `make install` builds the UI and the binary into `~/.local/bin`.

## Quick start

```sh
tfy init         # creates ~/.tfy (moves ~/.thefactory there, if you used the old name)
tfy doctor       # checks claude, codex, gh, git, slk
tfy serve --open # prints a link with a token, and opens it
```

1. Create a project, link its GitHub repositories, and optionally its Slack channels (Projects → Slack).
2. Create a unit, or accept a proposal from the Inbox, and follow its runs live.
3. At each gate, decide:
   - mark the requirement ready;
   - approve the spec;
   - answer when development needs something it cannot get itself, such as a value from a registry: tfy publishes the work and stops before the review;
   - merge once the review approves.

To try the whole pipeline without spending tokens or touching GitHub, run `make demo`. It serves on port 7430 against fake `claude`, `codex` and `gh` and a local "GitHub". Link `acme/app` to a project to start.

## Accounts

The initial account uses this machine's Claude login. To mix CLIs, open **Settings → Accounts → Add account**, choose a CLI and give the account a name.

- **Codex** uses the server's `codex login` or an OpenAI API key. Each API key account gets a separate session directory under `~/.tfy/codex/<id>`. For machine login, tfy uses the server's `CODEX_HOME` or `~/.codex`. Use a home without `hooks.json` because Codex can load those hooks even when it ignores user configuration.
- **Claude Code** uses the machine login, a subscription token from `claude setup-token`, an Anthropic API key or Amazon Bedrock. For Bedrock, choose a region and supply an AWS profile or Bedrock API key. You can map each Claude alias to a Bedrock model ID.

tfy stores account secrets under `~/.tfy/accounts` with owner-only access. Use localhost when entering secrets. To replace an existing secret on the server, use `tfy account secret <id>`. **Test** checks local sign-in or key configuration. **Send a prompt** makes a model request and consumes quota.

In **Settings → Run stages**, add the accounts to the ordered list. Select the CLI and account together in each stage's dropdown. For example, choose Claude Code for planning, Codex for development, then Claude Code for review. An empty stage uses the first account. A project's **Accounts** tab can override the global choices. A unit's **Details → Accounts and models** takes precedence from its next run. A Codex-only installation should make a Codex account the first one.

A blank Codex model or effort uses the CLI default. The configuration file's models, efforts and dollar budgets apply to Claude Code. Both CLIs use the stage timeouts. Codex reports tokens but no dollar amount, so its runs are excluded from spend totals. Override the executable with `codex_bin` or `TFY_CODEX_BIN`.

**Context between steps.** Both agents work in the unit's workspace and use the current documents and checkouts. Revisions, later development and merge rounds, and interrupted work at a usage limit can fork a compatible session. When the CLI changes or a session cannot transfer between accounts, tfy starts fresh and sends the task with recent unit feedback, visible assistant text and the previous result. The handoff is bounded and appears in unit activity. It excludes raw tool calls, command output and private reasoning. Triage and separate issue checks use only their own inputs.

**Usage limits.** tfy pauses the limited account and tries the next listed account using the same CLI. If all are limited, the unit waits. **Resume now** on an account or **Retry** on a unit tries again immediately.

A limit on one model, such as Fable's weekly allowance, or a model the plan needs usage credits for, blocks that model alone on the account: its runs of other models go on. When no account can run a stage's model, the unit stops and says so; **Change model** on it picks another model, account or effort for that stage of the unit, and retries.

## Conventions

Projects want consistency: how commits are written, how pull requests are opened and described, how code is tested. Claude Code already knows how to follow such rules, so tfy does not reinvent them. It keeps them where Claude Code reads them, and makes its runs load them the way a session started in the repository would.

- **In each repository**, versioned and reviewed with the code, so people using Claude Code by hand follow the same rules:
  - `CLAUDE.md` for what every session must know, and `.claude/rules/*.md` for topics or areas (`paths:` frontmatter scopes a rule to matching files);
  - hooks in `.claude/settings.json`, with scripts in `.claude/hooks/`, for checks that must never be skipped, like rejecting a commit message that breaks the rules;
  - `attribution` in `.claude/settings.json`; where a repository doesn't set it, tfy's runs add no `Co-Authored-By` trailer;
  - the pull request template, `.github/pull_request_template.md`.
- **Across a project**, for rules its repositories share: the project's Conventions tab in tfy.

Before each Claude run, tfy writes the unit workspace's `CLAUDE.md`, which holds the project's conventions and imports each checkout's `CLAUDE.md` and always-on rules, and its `.claude/settings.json`, with the repositories' hooks and attribution. Claude Code does the rest itself: path-scoped rules, nested `CLAUDE.md` files and imports. The agent writes the commit messages and the pull request title and description following those conventions; tfy only pushes and opens the pull request with them. Branch names follow the project's template (Pipeline tab, `tfy/u{seq}-{slug}` by default).

For Codex, tfy writes a workspace `AGENTS.md` with project conventions and each checkout's first available instructions from `AGENTS.override.md`, `AGENTS.md`, `CLAUDE.md` or `.claude/CLAUDE.md`. Claude-specific hooks and path-scoped rules apply to Claude runs.

Hooks run outside the permission system, so tfy only takes them from the default branch, the reviewed version. It leaves a repository's hooks out of a run when that checkout's `.claude/hooks` differs from the default branch, and says so in the unit's activity.

**They improve unit after unit.** When a unit is done, a retrospective run looks at what went back and forth: review rounds, what people asked to change, comments on the pull requests, refused commands, failed CI. If that shows a gap in the conventions, it opens a unit (origin *retrospective*) proposing the change to `CLAUDE.md`, a rule, a hook or the pull request template. You accept or reject it like any proposal, and an accepted one lands as a reviewed pull request in the repository. The Conventions tab shows what each repository has today, and **Propose a change** starts such a unit by hand. Turn retrospectives off per project in the Pipeline tab.

## Changes that merge in order

Some changes across repositories cannot merge at once. A shared module has to be merged before the repositories that use it can pin its merged commit. A service has to be deployed before the clients that need it. The plan run then writes a **Merge order** section in the spec: what merges first, what the rest waits for, and what must change in them once it is so, such as "pin github.com/acme/api to the commit it merged as".

The whole change is developed and reviewed at once, as usual. Where one repository depends on another, development pins that repository's commit on the unit's branch. When you click **Merge**, a **merge run** takes over. It reads the spec and the repositories, then decides each next step:

- **merge** some pull requests together: all of them at once when nothing needs an order;
- **update** open pull requests for what merged, such as moving a pin from a branch commit, which a squash merge leaves behind, to the merge commit or its tag. The run makes the change in the checkouts and tests it. tfy pushes it and reviews the update on its own, and a review that asks for changes goes back to the merge run;
- **wait** until what merged is `released` (CI, deploys included, is green on its merge commits) or `tagged` (a tag contains them);
- **stop** when it cannot go on safely, and hand the unit back to you. When it stopped for something only you can check or decide, answer in the note when you click **Merge** again.

tfy carries out each decision and tells the run what happened, until everything is merged. The run can change checkouts as a development run can, but it can neither merge nor push: tfy does both, with the same checks as always. The Merge card on the Execution tab lists its decisions. Release notes and the retrospective come once everything is merged.

**The unit's repositories are available as dependencies.** Agents have no credentials, so private repositories would be out of reach as dependencies. Each run's git config serves `github.com/<owner>/<repo>` URLs from the unit's checkouts, which hold its branches, the default branch as last fetched, and tags. tfy also adds them to `GOPRIVATE`. `go get github.com/acme/api@<commit>`, or an npm or pip git dependency, then works for a commit merged a minute ago or one that only exists on the unit's branch. Pushes through those URLs go nowhere, and the guard blocks pushes anyway.

## GitHub issues

A unit can be linked to GitHub issues: create it from one (New unit → GitHub issue, or paste a link), or link it on the unit page.

- **The agent reads them.** The define run gets each issue and its comments, fenced as information rather than instructions. Every later run finds the full text in the workspace's `docs/issues/`. Agents have no GitHub access, so tfy reads the issues with your `gh`.
- **GitHub links and closes them itself.** Each pull request references the unit's issues: `Closes #12`, so merging closes the issue, or `Refs #12` when you switch off *closes on merge* for that issue. tfy doesn't repeat a reference the agent already wrote. For an issue that must stay open, it turns the agent's `Fixes #12` into `addresses #12`.
- **tfy can suggest how an issue could say more.** **Suggest improvements** weighs the issue against what tfy has gathered: the Slack reports behind the unit, the requirement and spec, the pull requests and the release notes. The agent answers either "nothing to add", or a comment and, when the issue is unclear, a better title and description. You edit the suggestion and post it with your account, or dismiss it.
  - For public repositories the check leaves out who said what in Slack, and anything internal.
  - An edit is refused if the issue changed on GitHub after the check read it.
  - The Pipeline tab can run the check automatically once a requirement is marked ready. It still posts nothing on its own.

## How agents are kept in their lane

Only tfy publishes changes.

- **Isolated checkouts.** Every unit works in its own `git clone --local` checkouts, **with no remote**. Only tfy pushes and opens pull requests, using your credentials.
- **No publishing credentials.** Runs start from a scrubbed environment: no `GH_TOKEN`, no SSH agent, an empty `gh` configuration, and a gitconfig with no credential helper. The CLI gets its account's credentials, which the agent's shell commands start without.
- **A guard hook.** Every shell command passes through `tfy hook-guard`, which parses it and blocks pushes, remote and credential changes, and `gh`. It catches `git -C`, `sh -c`, `eval`, wrappers, and command substitutions. If the guard fails to run, the run is aborted, because the CLI itself would fail open.
- **Claude Code settings.** Claude runs load only the workspace as a Claude Code project (`--setting-sources project`), whose settings tfy rewrites before every run; user settings, MCP servers (strict, none) and anything an agent left in the workspace's `.claude` stay out. Each run has an explicit tool list and a permission mode per stage:

  | Stage | Mode | Access |
  |---|---|---|
  | define | `dontAsk` | writes `docs/` only |
  | plan | `dontAsk` | writes `docs/` only; read-only commands |
  | develop | `auto` | the checkouts |
  | review, retrospective | `dontAsk` | read-only commands |

- **Codex settings.** tfy disables external tools, user configuration and shell networking. Builds need locally available dependencies. Define and plan can write only under `docs/`. Develop and merge can edit the workspace and commit locally. Review and learn have read-only access. Triage, issue checks and release notes run without shell access. The monitor checks emitted commands and file edits against a private journal of guard decisions.
- **Sub-agents.** Claude Code and Codex can delegate during Define, Plan, Develop, Review, Merge and Learn. The unit's **Sub-agents** switch defaults to on and takes effect at the next run. Open **Agents** for live activity or expand a run for its history. Codex can launch several children in parallel. Only the parent can delegate, and each child inherits the stage sandbox and guard. tfy fails a Codex stage if a child fails or finishes without a confirmed stop. A reported child usage limit follows the same account recovery path as a parent limit.
- **Two human gates.** No code is written until you approve a spec, and nothing merges until you do.
- **Local server.** It binds to 127.0.0.1 unless you choose another `host`, checks `Host` (against DNS rebinding) and `Origin`, and requires a per-install token. Served to the network, it admits IP addresses and this machine's name as `Host`, and talks plain HTTP: the printed link is the only key, so use it only on networks you trust.

`docs/spike.md` records how both CLIs behaved when all of this was checked.

## Development

```sh
make dev    # Go server with --dev on :7420, plus Vite on :5174 with hot reload
make test   # go test -race, tsc, biome
make demo   # full pipeline on fakes
TFY_REAL_CODEX=1 go test -count=1 ./internal/codex  # installed CLI against a local mock API
```

To release, push a tag: `git tag v0.1.0 && git push origin v0.1.0`. The release workflow runs the tests, then GoReleaser (`.goreleaser.yaml`) builds the binaries and `.deb` packages and publishes them with a changelog. `goreleaser release --snapshot --clean` builds the same locally, into `dist/`.

| Path | What it holds |
|---|---|
| `cmd/tfy` | Entry point. |
| `internal/codex` | Runs `codex exec`, applies stage permissions and translates JSON events into run history. |
| `internal/claude` | Runs `claude -p`: args, isolated env, stream parser, and a safety monitor that aborts on guard failures, the wrong permission mode, or pushes. |
| `internal/guard` | The PreToolUse guard: a shell parser plus rules. |
| `internal/pipeline` | Every stage (triage, define, plan, develop, publish, review, merge, release), managed clones and checkouts, the pollers, and restart recovery. |
| `internal/slack` | The `slk` adapter. It reads the `--json` envelope, so truncation is never silent. |
| `internal/jobs` | SQLite-backed job queue: one active job per unit, a boot sweep, and rate-limit pauses. |
| `internal/store` | SQLite with goose migrations; sqlc queries live in `queries/`. |
| `internal/api` | Fiber v3 JSON API, SSE streams, and the embedded UI. |
| `ui` | React 19, antd 5, TanStack Query. The design follows groundcover. |

Data lives in `~/.tfy`, or `$TFY_HOME`:

- `tfy.db`, the database
- `repos/`, fetch-only bare clones
- `workspaces/<unit>/`, the unit's documents and checkouts
- `config.yaml`, models, budgets and timeouts per stage
