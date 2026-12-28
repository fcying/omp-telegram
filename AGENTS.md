# Project Guidelines

## Goal

Build a Go Telegram daemon that manages an independent `omp --mode rpc` process for each topic. Follow architecture.md for design and acceptance criteria.

## Communication

Use Chinese for conversations and explanations, and English for code comments, this file, and the default README.md. Maintain the Chinese translation in README.zh.md, with links between the two README files. Keep both versions consistent. Use ASCII punctuation. State assumptions and acceptance criteria before making changes.

## Documentation Scope

- `README.md` and `README.zh.md` are user/operator guides. Include purpose, requirements, installation and upgrades, configuration keys and defaults, minimal working examples, Telegram commands and controls, visible output, actionable troubleshooting, and security or permission requirements needed to operate the feature.
- Both README files must include a Roadmap section for planned or blocked features. Keep the two roadmaps consistent and update their status as capabilities change.
- Keep README additions concise: what the feature does, how to enable/use it, and user-visible limitations. List required permissions and optional permissions tied to a stated capability; do not list unused permissions. Configuration examples should contain only settings needed for the demonstrated use case.
- `doc/architecture.md` and `doc/architecture.zh.md` are contributor references. Include component responsibilities, data flow, ownership and invariants, state transitions, RPC/API contracts, persistence, concurrency and fencing, timeouts, retries, caching, failure/recovery mechanisms, design tradeoffs, and development/verification/release workflows.
- Document the observable contract in README and the implementation mechanism in architecture. For example, README explains quota configuration, permissions and displayed values; architecture explains request-ID attribution, endpoint/response validation, cache keys/TTL and stale-result fencing. Do not append these internals to README just because a feature was added.
- Link to architecture for implementation details instead of duplicating them in README. Neither document is a changelog, work log or transcript of test runs. Keep each English/Chinese pair consistent and update the document whose contract actually changed.

## Pull Requests

- When asked to create a pull request, use `gh pr create -f` to generate its title and description from commit messages. Do not supply a custom title or body unless the user explicitly requests it.

## Shell Paths

- Write every filesystem path in shell commands and redirections as a full literal path. Do not use variables, command substitutions, or `~` in paths. The workspace protection plugin may flag unresolved paths such as `chmod 700 "$tmp/omp"` as writes outside the workspace.
- For dynamically created paths, run the creation command first, read the actual path, then use that exact path in a separate command. This also applies to cleanup.

## Engineering

- Keep the implementation minimal. Do not parse PTY/ANSI output or introduce leader/follower coordination or a generic backend framework.
- Identify topics by bot ID, chat ID, and thread ID. Persist session paths as session identities, not PIDs.
- Process ordinary prompts sequentially within each topic and concurrently across topics. Control commands must not wait behind the prompt queue.
- Read RPC stdout continuously, independently of Telegram network delivery. Distinguish request acceptance from task completion.
- Preserve omp's own session history. Do not maintain a second copy of model context.
- Own only process startup, RPC communication, and shutdown. Do not modify omp configuration or automatically override its models, credentials, tools, approval policies, extensions, or session storage. Apply settings only through explicitly configured `omp.args` or user-requested RPC commands; pass argv directly without a shell and preserve bridge-owned RPC/session lifecycle options.
- Attachment delivery may register the bridge-owned `telegram_send` RPC host tool. Keep file access confined to the current worker workspace, authorize downloads before network access, and never change omp's approval policy or infer attachments by scanning directories.
- Keep bridge defaults (`config.toml`, `omp-telegram.db`, lock, and workspaces) relative to the real executable directory after resolving symlinks, never the launch working directory. Explicit relative `-config` paths remain caller-relative. Keep `omp` resolved through PATH by default and leave omp's own defaults untouched.
- Events and callbacks from an old generation must not affect a new worker.
- Never automatically replay tasks with uncertain execution status or promise exactly-once execution.
- Launch processes with explicit argument arrays, not shell string concatenation. Do not enable automatic tool approval by default.
- Authorize every message and callback. Never log tokens, authentication headers, system prompts, or raw RPC state, and never send whole RPC frames, provider headers, or system prompts to Telegram. `telegram.progress_mode=verbose` is an explicit opt-in exception for bounded, unredacted tool arguments and results in live progress: those fields may contain credentials and private content, must not be logged or persisted by the bridge, and can be seen by anyone with access to the conversation.
- Do not equate process isolation with filesystem or credential isolation. Do not delete user workspaces or historical sessions.

## Verification

- Exercise the affected scenario after behavioral changes. Prefer smoke tests against a real omp RPC process.
- Changes to RPC event buffering, filtering, ordering, acknowledgment, or task lifecycle must cover an interactive native command through the production event path. Test both a dialog that blocks acknowledgment and events arriving after acknowledgment. A direct UI handler test, a prompt with arguments, or a race check alone is insufficient.
- The RPC subprocess fixture must withhold the prompt acknowledgment until it receives the matching dialog response. Drive a Telegram update through menu delivery and a real callback update, then check the persisted outcome, cancellation, Stop, and subsequent work. Use bounded waits on observable events, not sleeps.
- Before merging RPC changes, require a passing `just smoke-omp /absolute/path/to/omp` run with the affected native behavior covered. Name real compatibility tests `TestRealOMP<Feature>Compatibility` so the recipe and PR workflow include them. A skipped test is not evidence of compatibility.
- Every test, smoke test, or diagnostic that launches a real omp process, including throwaway scripts and manual commands, MUST explicitly set `--session-dir` to an absolute path inside a dedicated temporary test directory. A temporary working directory alone does not isolate session storage. Never fall back to the user's default session store; if isolation cannot be established, stop instead of launching omp.
- Isolate writable agent state in a temporary agent directory when the scenario may modify it. Stop all test-owned omp processes before cleaning up temporary directories. Preserve temporary artifacts only deliberately for diagnosis. Access to real user sessions requires explicit user authorization. These testing rules do not change normal bridge session persistence or permit deleting existing user history.
- Keep tests that prevent observable behavioral regressions. Do not test source text or trivial field forwarding.
- Run `just fmt` after integration; it uses the Go version declared in `go.mod`, matching CI. Do not format with an unrelated default `gofmt` version. Use `just` for all subsequent builds and test execution: `just` or `just build` compiles, `just test` runs unit tests without starting or restarting a service, `just check` runs unit tests, race checks, and vet, and `just deploy` installs then restarts the existing supervisor service. For configuration validation, build with `just build` then run `./omp-telegram --check`. Do not bypass these recipes with direct Go build/test commands.
- If Telegram credentials are unavailable, report unverified scenarios explicitly. Never fabricate live verification results.
