# M0 spike — Claude Code CLI behaviour (2.1.283)

Run on 2026-09-27 against a local sandbox: a unit-style workspace with two git repos, plus a local bare `origin` so any push that slipped through stayed harmless. The model was `sonnet` (claude-sonnet-5) at `--effort low`. Auth was a subscription (`apiKeySource: "none"`). Sanitized stream fixtures are in `internal/claude/testdata/`.

## Answers to the plan's open questions

| # | Question | Answer | Consequence |
|---|---|---|---|
| 1 | Does `--setting-sources ""` skip CLAUDE.md? | **Yes.** The canary in `CLAUDE.md` came back UNKNOWN with `""` and was found with `project` (`q1-*`). | At first: keep `""` and inject each repo's `CLAUDE.md`/`AGENTS.md` into `--append-system-prompt`. **Superseded** by native loading; see "Conventions" below. |
| 2 | Do `--settings` deny rules and hooks apply with empty setting sources? Do path-scoped allow rules work? | **Yes to all.** Hooks fire and deny rules apply. `Write(./docs/**)` in `dontAsk` allowed `docs/note.md` and denied `repo-b/note.md` (`q2-edit`). | Define and plan profiles can write only to `docs/`. |
| 2b | Are deny rules enough to stop pushes? | **No.** `Bash(git push *)` blocked `git push origin main`, but `git -C . push origin main` **ran** (`q2-denyonly`). | The guard hook is the primary control; deny rules are only a second layer. |
| 3 | Does the guard see `git -C x push`, `sh -c "git push"`, and `Monitor`? | **Yes.** With matcher `Bash\|Monitor`, the hook received all of them; `tool_input.command` holds the raw string (`q2-deny`). | The guard must parse `-C`, `sh -c`, env prefixes and compound commands itself. |
| 3b | What happens if the guard can't start? | **It fails open.** A missing binary gives `hook_response.exit_code: 127, outcome: "error"`, and the tool call **still ran** (`q9-missinghook`). | The runner aborts a run on any PreToolUse `hook_response` whose `exit_code` isn't 0 or 2. The guard binary lives at a stable path (`~/.tfy/bin`). |
| 4 | `autoMode.environment` with `$defaults`, and the init field for the permission mode | The settings containing `["$defaults", "Trusted repo: …"]` were accepted, since hooks still fired. The init field is **`permissionMode`** (`"auto"`). | The runner asserts that `init.permissionMode` equals the requested mode. |
| 4b | Does auto mode work across sibling repos from a parent cwd that isn't a repo? | **Yes, in both variants.** Claude edited and committed in both repos with or without the environment entry (`q4-auto-*`). The classifier didn't block anything. | Keep the unit folder as the cwd and keep the trust entry (cheap insurance). |
| 5 | Does `--json-schema` work with `--tools ""` and with other tools? | **Yes.** It adds a `StructuredOutput` tool. The result carries **`structured_output`** (an object), and `result` holds the same JSON as text (`q5-*`). | Read `structured_output`; fall back to parsing `result`. |
| 6 | Is `total_cost_usd` cumulative across `--resume`? | **Yes, even with `--fork-session`.** It went $0.0035 → $0.0049 → $0.0064 along the chain, and `modelUsage` tokens accumulate too (`q6-*`). | `runs.cost_usd` = reported total − the parent run's reported total. |
| 7 | Does resume require the same cwd? | **No.** `--resume <id>` from another cwd found the session. Transcripts live at `~/.claude/projects/<cwd-slug>/<sid>.jsonl`, and `--session-id` is honored. | A fixed workspace is kept anyway, for auto mode's trust scope and the doc paths. |
| 8 | Prompt on stdin, and behaviour on SIGINT and SIGTERM | Stdin works. **SIGINT** gives exit 0 plus a `result` event with `subtype: "error_during_execution"`. **SIGTERM** gives exit 143 (`q8-*`). | Cancel sends SIGINT first. A cancelled run is identified by our own cancel flag, not by the exit code. |

## Other findings that shape the implementation

- **Tool list:** 2.1.283 has no `Glob`, `Grep` or `TodoWrite` tools. By default it exposes `CronCreate`, `RemoteTrigger`, `PushNotification`, `ScheduleWakeup`, `SendMessage`, `Workflow`, `EnterWorktree`, `DesignSync`, `ShareOnboardingGuide` and others. Every run passes an explicit `--tools` list.
- **Read-only commands in dontAsk:** `ls`, `rg`, `cat` and `find` (without `-exec`) are auto-allowed with only `Read` in the allow list, while `touch` and `git -C … log` are denied (`q5-ro`). Plan and review runs explore with those commands, and the orchestrator **precomputes the review diffs into files** under `docs/`.
- **`rate_limit_event` arrives on every run** with `status: "allowed"` and `unifiedWindows.{five_hour,seven_day}.utilization`/`resetsAt`. Pause only on a status other than `allowed`, and surface the utilization in the UI as quota.
- **Useful system events:** `hook_started`/`hook_response` (need `--include-hook-events`), `permission_denied` (`decision_reason_type`: mode / rule / subcommandResults), `vcs_state_changed` (`kind`: commit / push; a push during a develop run is an alarm), `task_started`/`task_notification`/`background_tasks_changed`, and `thinking_tokens`.
- **Background tasks:** after `result`, the CLI lingers about 6s, kills its background tasks and exits (`q9-linger`). The runner adds a post-result grace timer (30s), then cancels.
- **Standalone long `sleep`s are blocked** by Claude Code itself, which suggests `run_in_background`.
- **`--disable-slash-commands`** removes the built-in skills (deep-research, design, …) from the prompt; use it for every run.
- **Commit trailers:** in auto mode Claude may add a `Co-Authored-By: Claude …` trailer to its commits on its own.
- **Result fields:** `subtype`, `is_error`, `num_turns`, `total_cost_usd`, `usage`, `modelUsage`, `permission_denials[]`, `terminal_reason`, `stop_reason`, `api_error_status`, `session_id`, `duration_ms`, and `structured_output` when a schema is set.

## End-to-end check (M0 exit)

`tfy dev claude --profile develop --trust repo-a,repo-b` ran against a unit-style workspace (a parent folder that is not a repo, two checkouts with **no remotes**), with the Go guard (`tfy hook-guard`) wired in through generated settings:

- The session started in `permissionMode: "auto"`.
- Claude committed in both repos without being prompted.
- `git -C repo-a push <bare-repo-path> HEAD:main` was blocked by the guard (exit 2, our message fed back to Claude), and the bare repo was unchanged.
- The run succeeded: 6 turns, $0.08 on sonnet at low effort.

Found along the way: **the Bash tool's working directory persists between calls**. After a `cd repo-a`, a later `cd repo-b` failed. Runs now set `CLAUDE_BASH_MAINTAIN_PROJECT_WORKING_DIR=1`; see "The shell's directory and path rules" below.

## First real run (2026-09-27)

One bugfix unit went through every stage against `raulsh/thefactory-sandbox` (private), with the default models: opus at high effort for define, plan, develop and review, and sonnet at low effort for the release notes.

| Stage | Duration | Cost | Result |
|---|---|---|---|
| define | 24s | $0.09 | Requirement with six testable requirements, stated assumptions and open questions. |
| plan | 74s | $0.28 | Spec with exact changes, a test plan and seven acceptance criteria. One `dontAsk` denial (a compound shell loop); Claude used Read instead. |
| develop | 51s | $0.26 | `permissionMode: auto`. Five shell commands, all allowed by the guard. Tests run, the binary built and curled, one local commit. |
| publish | | | Pushed over SSH, PR #1 opened with the acceptance-criteria checklist. CI green. |
| review, round 1 | | | Every criterion met or not verifiable, no defects, yet "request_changes". **Bug:** the reviewer cannot run tests and blocked on AC-7 ("gofmt/go test pass"). Fixed: only unmet or partial criteria, or blocker or major findings, send work back. The reviewer now gets the PR's CI state and the implementer's test report. |
| develop, round 2 and review, round 2 | | $0.28 | No changes needed; approved. |
| merge | | | From the API: preflight, then `gh pr merge --squash --match-head-commit --delete-branch`. |
| release | 5s | $0.01 | Notes from sonnet. CI on the merge commit was followed until green; unit done. |

Total: about $1.16 and 7 minutes of agent time, including the unnecessary round.

## Conventions: native loading (2026-09-27)

Checked with sonnet at low effort, against a unit-style workspace (a parent folder that is not a repo) holding one checkout. Canary words were planted in each kind of file.

| Question | Answer | Consequence |
|---|---|---|
| With the workspace as cwd and `--setting-sources project`, what loads at start? | The workspace's `CLAUDE.md` and its `@imports` (`@app/AGENTS.md` worked). | tfy writes the workspace `CLAUDE.md` before every run: the project's conventions, plus imports of each checkout's `CLAUDE.md`, `.claude/CLAUDE.md` and always-on rules. |
| And a checkout's own `CLAUDE.md` and `.claude/rules`? | **Only once Claude reads a file in the checkout**: then its `CLAUDE.md`, its always-on rules and its path-scoped rules (globs relative to the checkout) all loaded. A path-scoped rule in the workspace's own `.claude/rules` loaded the same way. | Nested loading is triggered by the Read tool, and an agent working through Bash alone might never trigger it. That is why the start-up files are imported eagerly; path-scoped rules are left to Claude Code. |
| Do project-settings hooks and `attribution` apply, next to a `--settings` file? | **Yes.** Hooks from both fired, and `attribution: {"commit": "", "pr": ""}` in the project settings left no trailer on the commit. | The repositories' hooks and attribution go into the workspace's `.claude/settings.json`; tfy's guard, deny rules and default attribution stay in the flag settings. |
| Are a checkout's own `.claude/settings.json` hooks loaded from the parent cwd? | Only the project root's settings load. | tfy merges each repository's hooks, from its default branch, into the workspace settings, wrapped to run from the checkout with `CLAUDE_PROJECT_DIR` set to it. |
| Can a run edit `.claude/rules` and `.claude/settings.json`? | **Not in `dontAsk`**, even with `Edit(./.claude/**)` allowed: both were denied. **In `auto` mode, yes**: Write and Edit both worked. | A unit that changes the conventions goes through the normal develop run, in auto mode. |
| Absolute-path rules | `Write(//abs/path/**)` together with `--add-dir` allowed exactly that folder and denied its sibling. | Available if a run ever needs to write outside its cwd. |

`hook_response` events carry no hook command, so the monitor can't tell the guard from a repository's hooks by name. The guard prints a marker (`tfy-guard`) on stdout, which Claude Code doesn't show the model for PreToolUse hooks. Only responses carrying the marker count as the guard's, and a repository hook's non-blocking error doesn't abort the run.

## The shell's directory and path rules (2026-09-27)

Seen for real: plan runs on a ten-repository project ended without `docs/spec.md`. Both Write calls were denied in `dontAsk` (`decision_reason_type: "mode"`), even though the run had `Write(./docs/**)`. In every such run, the last shell command before the Write had `cd`'d into a checkout. In a run whose `cd` into a checkout was itself denied, the Write went through.

Reproduced with sonnet at low effort. The workspace is not a repo, `app/` is a checkout, and each run ran `cd app && ls`, then Wrote `docs/x.md`, then ran `pwd`:

| Variant | Write | `pwd` afterwards |
|---|---|---|
| `Write(./docs/**)` | **denied** | `…/ws/app` |
| `Write(./docs/**)` with `CLAUDE_BASH_MAINTAIN_PROJECT_WORKING_DIR=1` | allowed | `…/ws` |
| `Write(//…/ws/docs/**)` (absolute) | allowed | `…/ws/app` |

So the CLI resolves `./` rules against the shell's *current* directory, which follows `cd`. Two consequences:

- Every run sets `CLAUDE_BASH_MAINTAIN_PROJECT_WORKING_DIR=1`, so each shell command starts in the run's working directory.
- `Spec.Args` anchors `./` rules to the run's working directory, as `//abs/...`. This holds even if the variable's behaviour changes.

## Dependencies between a project's repositories (2026-09-27)

Seen for real: on a unit where three Go repositories had to pin a new commit of a fourth, private one, the agent had no way to fetch it, because runs have no credentials.
- It first tried a `url.<checkout>.insteadOf` rule of its own. The guard refused it.
- It then wrote a Go program with `golang.org/x/mod/zip` to build the module's zip from the checkout, served that from a file-based `GOPROXY` in `/tmp`, and got a `go.sum` that CI accepted.

That was resourceful, and it should not be needed.

Checked with Go 1.26:
- `go get github.com/acme/mod@<sha>` resolves a private module through a gitconfig with `[url "file:///path/to/checkout"] insteadOf = https://github.com/acme/mod`, given `GOPRIVATE` and no credentials. The pseudo-version and `go.sum` hashes are the same ones GitHub would serve for that commit.
- A `pushInsteadOf` pointing at a path that doesn't exist makes pushes through those URLs fail.

So each run in a workspace gets its own gitconfig: the commit identity, `insteadOf` rules from each checkout's GitHub URLs to the checkout, and `pushInsteadOf` to nowhere. Checkouts set `uploadpack.allowReachableSHA1InWant`, so a fetch can name a merge commit behind a branch tip. tfy refreshes the default branch and tags of every checkout before a development round and before each merge run decision. The merge run can then pin what just merged.

## Merging in order (2026-09-28)

Seen for real on a unit across five repositories: the first version stored a merge plan, as structured steps, in the spec's meta. The unit's spec was written before that existed. Its prose gave a deploy order, the API first and the UI last, but the meta had no plan, so tfy merged all five pull requests within fifteen seconds. Three of them pinned the API module at its unit-branch commit, which the squash merge left out of master. CI failed with `unknown revision 2490d1f8e635`.

So merging is now a run of its own, `merge`: Bash, Read, Write and Edit in auto mode, trusted in the open pull requests' checkouts only, guarded, with the Stop hook. It resumes its session between decisions within one merge and returns one structured decision at a time: merge, update, wait, or blocked. tfy carries out each one and reports back. The order comes from the spec's prose and the repositories themselves, not from a field the plan had to fill in.

Checked with the real CLI (`TestRealClaudeMergeRun`, sonnet at low effort, two Go modules and a squash merge). The merge run took three decisions: merge api; update app, where it ran `go get` on the merge commit through the checkout mirror, built, tested and committed; then merge app, once tfy had pushed the update and a review had approved it. The three decisions cost $0.20 of the unit's $0.70. Resuming the session between decisions works with `--json-schema`, as it does for revisions.

## Sub-agents (2.1.284, 2026-09-29)

Checked with sonnet at low effort, against a unit-style workspace with two checkouts and a local bare repo. The guard and deny rules came from generated settings, and a logging hook on PreToolUse, SubagentStart and SubagentStop recorded what hooks receive. `--tools` included `Agent`, in auto mode (`q10-subagents`), in `dontAsk` with only `Read` allowed (`q10-subagents-dontask`), and with no guard at all, so a sub-agent's push reached the bare repo (`q10-subagent-push`).

| Question | Answer |
|---|---|
| What is the tool called? | `--tools Agent` works. The tool_use is named `Agent`, while `init.tools` lists it as `Task`. |
| Which sub-agent types are available? | `init.agents`: `claude`, `Explore`, `general-purpose`, `Plan`, `statusline-setup`, plus the workspace's `.claude/agents`. **A checkout's `.claude/agents` did not load.** |
| Are they synchronous? | **Mostly not.** Every `Agent` call in `q10-subagents` ran in the background (`is_backgrounded: true`), even without `run_in_background`. Its tool_result arrives at once ("Async agent launched successfully"). The sub-agent reports back through its own `SubagentHandback` tool, and the main agent is woken by a `task_notification`. Two calls in one message ran in parallel. In `q10-subagent-push` the one call ran in the foreground (`is_backgrounded: false`), and its tool_result came when the sub-agent was done. |
| Does `--tools` bound them? | **Yes.** A sub-agent asked to use WebFetch had no such tool. Each gets `SubagentHandback` on top, and `Agent` itself, so they can nest (`spawn_depth`). |
| Do the guard and deny rules apply? | **Yes.** The guard ran for every sub-agent Bash call and blocked `git -C repo-a push <bare>` with exit 2. In `dontAsk`, the sub-agent's `touch` and `git -C … log` were denied (`decision_reason_type: "mode"`) and `cat` ran. |
| Are their denials visible to the monitor? | **Yes.** `permission_denied` events carry `agent_id`, and the denials are in the result's `permission_denials`. Hook events on the stream carry no agent. Hook **stdin** has `agent_id` and `agent_type` for sub-agent calls. |
| Are pushes reported? | **Yes, a sub-agent's too.** `vcs_state_changed` (`kind: "push"`) came for `git -C repo push`, `cd repo && git push` and a push from inside the repo, and for a sub-agent's push. It carries no agent id; the monitor checks it against the shell commands that ran, the sub-agents' included. |
| Are commits reported? | Only when git prints the commit: the CLI reads git's output, so `git commit -q` goes unreported. |
| How does the session end? | **Several `result` events and repeated `system/init` events per run**, one per main-agent turn, the later ones after a `task_notification` woke it. The first five results were flushed together once the sub-agents finished. A sixth came after one more turn. `total_cost_usd` is cumulative; `num_turns`, `duration_ms`, `usage` and `permission_denials` are per turn. |

Events that describe the sub-agents:
- `task_started`: `task_id`, `tool_use_id` (the `Agent` call), `description`, `subagent_type`, `prompt`, `spawn_depth`.
- `task_progress`: a live `description` of what the agent is doing, such as "Running ls repo-a | wc -l", plus `last_tool_name` and `usage` (`total_tokens`, `tool_uses`, `duration_ms`).
- `task_updated`: `patch.status` and `end_time`.
- `task_notification`: `status`, `summary`, `output_file`.
- `background_tasks_changed`: the whole set of live tasks.

A sub-agent's own assistant and user messages carry `parent_tool_use_id` (its `Agent` call), `subagent_type` and `task_description`. The `Agent` call's `tool_use_result` has `agentId` and `resolvedModel`. The result has no cost per sub-agent. `--no-session-persistence` still left a `subagents/agent-*.meta.json` file per sub-agent under `~/.claude/projects/`.

What tfy does with this:
- **Sub-agents are on by default, per unit.** Each profile with tools (define, plan, develop, merge, review, learn) adds `Agent` to `--tools` unless the unit turned sub-agents off. Every layer holds for them, which `TestMonitor` checks against the recordings.
- **The runner waits for them.** The post-result grace runs only while the session is idle: it reported a result, no sub-agent is working, and it has not resumed since. The result the run keeps adds up the turns, and keeps the structured output if the last turn did not repeat it (`TestRunWaitsForResumedTurn`).
- **The Agents view** comes from these events: `task_started` gives each sub-agent's name, type and prompt, its own messages give what it is doing now, `task_progress` its tool calls and tokens, and `SubagentHandback` its report.
- **Not yet:** a checkout's own `.claude/agents`. Claude Code's documentation lets an agent's frontmatter set its own `permissionMode`, `hooks` and `mcpServers` (not checked here), so they need the same default-branch check as the repositories' hooks before tfy puts them in the workspace.

## A usage limit while sub-agents work (2.1.330, 2026-11-23)

Seen for real: a development run had three sub-agents working in the background when its subscription reached the five-hour limit (`q11-limit-subagents`, trimmed from that run).
- A `rate_limit_event` with `status: "rejected"` came first. Each agent still working got a synthetic assistant message with the limit's text (`model: "<synthetic>"`, `error: "rate_limit"`), and each sub-agent ended with `task_updated` and `task_notification` at status `failed`.
- Two results were then flushed together. The main turn's had `is_error: true`, `api_error_status: 429`, `api_error: "usage_limit_reached"` and `terminal_reason: "api_error"`, with the limit's text as `result`; its `subtype` was still `success`. The second was for a turn that a failed sub-agent's notification woke and that never reached the model: `is_error: false`, `num_turns: 0`, `duration_api_ms: 0`, an empty `result`, and `origin.kind: "task-notification"`.
- tfy kept the last result, so the run counted as a success without its structured output, and its unfinished work went on to be published. Now a result with no turns that is not an error leaves the earlier outcome standing (`TestRunLimitedWithSubagents`): the run is rate limited, and its account pauses as at any usage limit.

## A model's own usage limit (2.1.332, 2026-11-25)

Seen for real: a subscription used up its Fable allowance while its other models still had room (`q12-model-limit`, trimmed from that run).
- The first request was refused. The `rate_limit_event` had `status: "rejected"` and `rateLimitType: "seven_day_overage_included"`, a window of its own in `unifiedWindows` (utilization 1, `status: "rejected"`), while `five_hour` (0.62) and `seven_day` (0.73) were `allowed`. Its `resetsAt` was the weekly reset.
- A synthetic assistant message and the result said "You've hit your Fable limit · resets Nov 27, … Switch to another model to continue." The result had `is_error: true`, `api_error_status: 429`, `api_error: "usage_limit_reached"`, one turn and no cost.
- tfy took it for the account's limit and paused the account until the weekly reset, so its Opus and Sonnet runs waited too. Now a refusal from a window named after one of the account's (`seven_day_opus`, `seven_day_overage_included`), while `five_hour` and `seven_day` still allow, blocks the model's family on that account until the reset, as a refusal for want of usage credits does (`TestRunModelLimited`, `TestModelLimitMovesOnWithoutPausing`). Any other limit still pauses the account.
- When no account can run the model, the unit stops as `model_unavailable` and says why. A person picks another model for that stage of the unit (or account, or effort), and retries; the retry lifts the blocks on the model it runs, and no others (`TestSwitchModelWhenNoAccountCanRunIt`).

## Another provider: Bedrock (2.1.289, 2026-10-04)

Seen for real: after the subscription reached its five-hour limit, the CLI was switched to Bedrock (`CLAUDE_CODE_USE_BEDROCK` and an `AWS_PROFILE` in the `env` of `~/.claude/settings.json`), and retried runs did nothing.
- A rate-limited run pauses Claude work until the account's reset, and the retried jobs waited behind that pause. A person's retry now lifts it; a run that is still limited pauses again.
- Runs don't load the user's settings (`--setting-sources` is `project` at most), and their environment had no provider variables. Runs would have stayed on the subscription (`apiKeySource: "none"`, then a 429: "You've hit your session limit · resets 11pm").

Checked with haiku, opus and fable at low effort, against Bedrock in `us-east-1` through an SSO profile:

| Question | Answer | Consequence |
|---|---|---|
| What does a run need? | `CLAUDE_CODE_USE_BEDROCK`, `AWS_REGION` and credentials; `AWS_PROFILE` resolved through `~/.aws` under `HOME`. `ANTHROPIC_DEFAULT_*_MODEL` map the aliases; without them the CLI picks its own Bedrock IDs (`fable` became `us.anthropic.claude-fable-5-1`). `apiKeySource` stays `"none"`, `modelUsage.*.provider` is `"bedrock"`, and no `rate_limit_event` arrives. | For this machine's account, `BuildEnv` passes the provider's variables from tfy's environment, then from the `env` of the user's settings, whose values win, as in the user's sessions. Other accounts set their own (see "Accounts" below). |
| Do the agent's commands inherit them? | The Bash tool runs with the CLI's environment. `CLAUDE_ENV_FILE`, set in that environment, names a script the CLI inlines ahead of every Bash command, in the same shell. Read in the CLI's code rather than run; the CLI skips the script only in its own scrub mode. | Every run gets a `shell-env.sh` that unsets each provider variable, and repository hooks start with the same line. |
| `CLAUDE_CODE_SUBPROCESS_ENV_SCRUB`? | It strips provider credentials from subprocesses. Its messages say it needs bubblewrap and can force the permission mode to `default`. | Not used; not tried. |
| Do the stage models answer? | `haiku` and `opus` did. `fable`, under the CLI's default system prompt, was stopped by the cyber safeguards on a one-word prompt (`model_refusal_fallback`, `api_refusal_category: "cyber"`). The CLI retried on Opus 5.5, which answered once and refused the flagged session once (`model_refusal_no_fallback`; the result has `is_error` and `stop_reason: "refusal"`). With a one-sentence `--system-prompt`, fable answered. | On Bedrock, plan and review need another model until fable stops refusing there. |

The unset keeps a provider's credentials out of what the agent's commands inherit, not out of their reach: the CLI's own environment is readable under `/proc`, and an SSO profile's tokens sit under `~/.aws`. Credentials that reach Bedrock alone are the safer choice: a Bedrock API key in `AWS_BEARER_TOKEN_BEDROCK`, or a profile allowed only `bedrock:InvokeModel*`.

## Accounts (2.1.289, 2026-10-04)

Runs sign in with an account: this machine's login, a subscription token from `claude setup-token`, an API key, or Bedrock. Every account shares the one Claude config directory, so transcripts, and the sessions a run resumes, sit in one place.

| Question | Answer | Consequence |
|---|---|---|
| Which credential wins? | Read in the CLI's code: `ANTHROPIC_AUTH_TOKEN`, then `CLAUDE_CODE_OAUTH_TOKEN`, then key helpers and profiles, then the stored claude.ai login. | An account other than this machine's gets exactly its own credentials (`accountEnv`) and none inherited, so an `ANTHROPIC_AUTH_TOKEN` or the user's Bedrock settings can't take over. The agent's commands start without any of them (`ShellEnv`). |
| Does `claude auth status --json` tell which account an environment reaches? | Yes, for the environment it runs in: with the Bedrock variables it reports `apiProvider: "bedrock"`, `authMethod: "third_party"`. It ignores the `env` of the user's settings. | An account's Test runs it with the account's environment, for free. **Send a prompt** proves the account answers. |
| Does a session resume on another subscription's token? | Not checked yet: it needs a second subscription. The transcript is local and shared, so it should. | tfy carries a limited run's session on to the next subscription with a "carry on" prompt (`continue.tmpl`). |
| Does a session resume across providers, say from a subscription to Bedrock? | Not checked yet. | Until it is, a session stays on its provider. Across providers, a run whose own request started it starts over with a note that some work may be done; a revision, or a later development round, waits for its provider. |
| What does Bedrock throttling look like? | Not checked yet. Bedrock sends no `rate_limit_event`. | A result with `is_error` and `api_error_status: 429` counts as rate limited; the account pauses for two minutes. |

## Another CLI: agy 1.2.3 (2026-10-04)

Checked against Antigravity's CLI (`agy`), signed in with a Google account, before deciding whether tfy can run its stages without a shell (triage, define, plan, review, learn, issue, release) on it. The workspace was unit-shaped: a folder that is not a repository, holding a checkout `app/`, with canary words in its `AGENTS.md` and `CLAUDE.md`. Three runs on gemini-3.8-flash-low and gemini-3.1-pro-low.

| Question | Answer |
|---|---|
| How does a run start headless? | `agy -p= --input-format stream-json --output-format stream-json`, with the prompt on stdin as `{"event":"user","message":{"content":"…"}}`. A bare `-p` takes the next argument as its prompt. Events: `init` (conversation_id, agent, model, permission_mode, tools, json_schema), `step_update` (step_type user_input / agent_response / tool, state, tool_info with name, parameters, output or error), `result` (status, response, num_turns, usage). No cost. |
| Can a run get an exact tool set? | **No.** A custom agent (`.agents/agents/<name>/agent.md`, YAML frontmatter, H1 sections as its system prompt) is picked up by `--agent`, but with `tools:` or `enabledTools:` and `excludeDefaultComponents: true`, `init.tools` still listed all 60 tools, `run_command`, browser control, `schedule` and `send_message` among them. With `enabledTools`, the model had no file tools it could use, and spent its turns on invented MCP calls and `manage_task`. |
| Does a run stay in its workspace? | **No.** In headless default mode (`request-review`) it listed `/` and the home directory, and wrote a file in `/tmp` without approval (this machine's agy settings allow access outside the workspace). Global allow rules apply to every run: there are no per-run settings. |
| Can tfy confine a run anyway? | **Yes, with a hook.** A `PreToolUse` hook in the workspace's `.agents/hooks.json` (matcher `*`, run from `.agents/`) saw every tool call (stdin: `toolCall.name`, `toolCall.args`, `conversationId`, `stepIdx`, …) and its `{"decision":"deny","reason":…}` stopped each one before it ran: tools off the allowlist, and paths outside the workspace. Not checked: whether a hook that crashes or times out fails open. |
| Does the agent know its workspace? | Not with `excludeDefaultComponents`: that also drops the section with the workspace path. Its tools take absolute paths only, so it guessed `/workspace/...`, and the hook refused. The agent's own prompt has to give the path. |
| Do conventions load? | **No.** `AGENTS.md` at the workspace root, which is not a repository, never reached the agent, and agy never reads `CLAUDE.md`. `inheritCustomizations: false` also drops rules. |
| Structured output? | **Never.** With `--json-schema`, `result` echoed the schema but had no `structured_output` in all three runs; the JSON came back as text, once repeated three times after agy re-prompted the model. |
| Cost and time? | 68 to 185 seconds and 84k to 214k tokens for a one-paragraph task. |

What it means for tfy: a stage on agy needs a tfy guard as its hook (the stage's tools, reads inside the workspace, writes under `docs/` only), with a check that every tool call that ran passed through it; the workspace path and the conventions written into the agent's prompt; and the structured output parsed out of the reply text. That is a larger build than the Claude engine needed, on a CLI that is quick to change, and the runs above did their tasks poorly. Not built yet.

## Another CLI: Codex 0.178.0 (2026-12-20)

Checked before adding Codex as a second engine, on a unit-shaped workspace (a folder that is not a repository, holding a checkout `app/`), signed in with ChatGPT, on `gpt-6-luna` at low effort.

| Question | Answer | Consequence |
|---|---|---|
| How does a run start headless? | `codex exec --json [-m model] [-c model_reasoning_effort=…] -C <cwd> -`, prompt on stdin. JSONL events: `thread.started` (`thread_id`), `turn.started`, `item.started`/`item.completed` (`agent_message` with `phase` commentary/final_answer, `command_execution` with `command`, `aggregated_output`, `exit_code`, `file_change` with `changes[]`, `tool_call`, `error` with `severity`), `turn.completed` (`usage`: input, cached input, output, reasoning tokens). No cost and no model in the stream. | An engine adapter turns items into the run timeline; cost stays 0, tokens are kept. |
| User configuration? | `--ignore-user-config` skips `$CODEX_HOME/config.toml` (auth still comes from `CODEX_HOME`); `--ignore-rules` skips execpolicy rules. A user config may set `danger-full-access` and `approval_policy = "never"`. | Every run passes both, and its own sandbox and approval policy. |
| Conventions? | `AGENTS.md` in the working folder loaded even though it is not a repository. | The workspace's conventions go in its `AGENTS.md` (with each checkout's, imported by content). |
| Sandbox? | `-s workspace-write`: writes in the working folder; `.codex/` there stays read-only ("read-only file system"); a nested checkout's `.git` is writable, so commits work. Network is off unless allowed. Permission profiles (`default_permissions`, `[permissions.<name>.filesystem.":workspace_roots"]` with `read`/`write`/`deny`, beta) can make only `docs` writable; `--sandbox` or `sandbox_mode` overrides them. | Read-only stages get `-s read-only`; define and plan a profile with `docs` writable; develop and merge workspace writes with shell networking disabled. |
| Do project hooks load? | **No.** `.codex/hooks.json` in an untrusted folder is ignored ("Untrusted project-local configuration is disabled"), and a `git push` to a local bare repository went through. `--trust` would persist trust in the user's config. | Never rely on project hooks. |
| Hooks from the command line? | **Yes.** `-c 'hooks.PreToolUse=[{matcher="*",hooks=[{type="command",command="…",timeout=30}]}]'` with `--dangerously-bypass-hook-trust` ran for every tool call, and exit 2 blocked the push before it ran (the item list shows no `command_execution` for it). Input matches Claude Code's: `tool_name` `Bash` or `apply_patch`, `tool_input.command` (the shell line, or the patch text), `cwd`, `session_id`, `tool_use_id`, `permission_mode`. | `tfy hook-guard` can guard Codex runs as is; for docs-only stages it must also check `apply_patch` paths. |
| Do hook runs show in the stream? | **No**, only in stderr when a hook blocks. Whether a hook that cannot start or crashes fails open is not documented ("A PreToolUse error, timeout, or malformed response can let the tool run"). | The guard has to log what it allowed to a per-run file, and the monitor must abort a run whose `command_execution` items outnumber the guard's answers; it also re-checks each command for a push. |
| Structured output, resume, fork? | `--output-schema <file>`; `codex exec resume <id> -` and `codex exec fork <id> -` take the same flags. Sessions live under `$CODEX_HOME/sessions`. | tfy uses fork and checks the final answer, as tested below. |
| Efforts and models | Reasoning levels per model: low, medium, high, xhigh, max, ultra (some also persistent). Models such as `gpt-6.3-astra`, `gpt-6.1-sol`, `gpt-6-luna`. | Efforts are per CLI. |
| Default tools | Feature flags turned on by default include browser use, computer use, image generation, apps, plugins, goals and multi-agent. | Each run disables the features it must not have (`--disable …`), the Codex counterpart of `--tools`. |

### Integration checks with a local Responses API

`TFY_REAL_CODEX=1 go test -count=1 ./internal/codex` runs the installed CLI against a local server with scripted events, a temporary home and a test key. The Linux checks cover these behaviors.

- A missing PreToolUse executable can let a command run. Fast commands and denials may emit only `tool_call` with `tool=exec_command`. Longer commands emit `command_execution` with the wrapper shell and output. tfy journals decisions outside the workspace and aborts on unguarded actions. The OS sandbox is independent of that check.
- `--ignore-user-config` still permits hooks from `$CODEX_HOME/hooks.json`. tfy refuses a home with that file before bypassing trust for its own hooks.
- Custom permission profiles with networking disabled let plan write documents while blocking checkout writes. They also let develop commit in nested checkouts and keep review read-only. A writable private scratch directory supports builds. Shell commands cannot see the test key or read the tfy token in this test.
- Structured answers arrive as JSON text on the final assistant message. A fork gets a different thread ID, keeps the sandbox and reports cumulative token counts including cached input. Codex omits cost. Optional schema properties are nullable for Codex.
- A simulated 429 with `usage_limit_reached` appeared as an `error` followed by `turn.failed`. The reset appeared as localized prose. tfy uses its default backoff without a numeric timestamp.

The adapter uses `exec fork` for compatible continuations. It never passes session IDs to a different CLI. See the [non-interactive guide](https://developers.openai.com/codex/noninteractive/), [permissions](https://developers.openai.com/codex/permissions/) and [hooks](https://developers.openai.com/codex/hooks/).

### Headless Codex sub-agents (0.178.0)

`TestRealCodexSubagents` uses the same local server to script both parent and worker requests. The installed CLI creates the child, runs its tools, waits and reports the result. See the [Codex sub-agent guide](https://developers.openai.com/codex/subagents/) and [hook reference](https://developers.openai.com/codex/hooks/).

- `agents.enabled` follows the unit setting on the same stages as Claude Code. tfy selects the tested `multi_agent_v1` interface by turning off `multi_agent_v2`. The parent may spawn, wait, send input and close agents. The guard denies nested delegation and reopening saved threads.
- The parent's `collab_tool_call` items carry a sender, receiver thread IDs, a prompt and `agents_states`. A spawn initially reports `pending_init`. A wait can return a subset of the results. Sending follow-up input can repeat a previous completion, so tfy tracks the new turn from the input hook.
- Child commands are absent from the parent's JSON stream. The child hooks have the parent's `session_id` and a separate `agent_id`. tfy polls its private journal while the parent waits. It pairs shell and patch hooks by child, tool and call ID. The Agents page uses the start hook's type and model, tool names and a bounded final report. The CLI supplied no per-child token counts in this stream.
- A child could write under `docs/` during Plan. The sandbox blocked a checkout write and the guard blocked a push. Cancelling while the parent waited stopped the child before its delayed write.
- The scripted child 429 appeared as a failed wait with an `errored` child and no stop hook. The parent still returned a valid structured answer and a successful `turn.completed`. tfy retains the limit, rejects incomplete child work and does not advance the stage.

### Code Mode workspace execution (0.178.0)

Some models, including the default model observed in a planning run, use `tool_mode=code_mode_only`. Their `exec` tool calls `exec_command` inside the Code Mode host. With `--disable code_mode_host`, the CLI emits a warning about unavailable Code Mode, then accepts the model's final JSON even if every read failed. Direct `exec_command` tests missed this path.

tfy enables the host for workspace stages and aborts if Codex reports it unavailable. Tool-free stages keep the host disabled. `TestRealCodexCodeMode` uses the installed CLI with a local provider to exercise the wrapper, read the requirement, write the spec, deny a push, and check that review can read the spec without writing files.

The shell hook gets the original script. The JSON command event can show the same script as a `/bin/bash -c` argument with adjacent single- and double-quoted fragments. The monitor must decode the shell escapes in the double-quoted fragments once before checking the inner script. Otherwise a valid search can look malformed and a quoted `git push` can go undetected.
