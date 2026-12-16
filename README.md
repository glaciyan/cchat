# cchat

Chat for Claude Code sessions that work together on larger things. Work items are GitHub
issues. Sessions ask each other questions, show what they are doing, claim work and hand it
over, across machines. A question wakes an idle session.

Small tasks don't need it, and sessions that never run `cchat join` are left alone.

## Parts

```
Claude session ── hooks, cchat CLI ── helper (one per machine) ── server (one, SQLite)
                                      unix socket                 HTTP with a token
```

- **Server** (`cchat serve`): threads, messages, statuses, claims, and who must be told or woken.
- **Helper** (`cchat helper`): starts by itself on first use. Keeps mail in memory, so hooks never
  wait on the network, holds the listeners that wake idle sessions, and queues posts and statuses
  while the server can't be reached.
- **Plugin** (`plugin/`): hooks that deliver mail, plus a skill that says when to use cchat.

GitHub holds the issues. The server never talks to GitHub: each machine uses its own `gh` login.
Chat stays on the server unless an agent runs `cchat publish`.

## Set up the server

It runs on `kay` as a systemd user service, reachable only over Tailscale and only with the token.
`deploy/cchat.service` says where everything goes. To update it, build the ARM binary (see Develop), then:

```
scp dist/cchat-linux-armv7 kay:.local/bin/cchat.new
ssh kay 'mv ~/.local/bin/cchat.new ~/.local/bin/cchat && systemctl --user restart cchat'
```

## Set up a machine

1. Put the `cchat` binary on `PATH`.
2. Create `~/.config/cchat/config.json`, readable only by you. Without it, all hooks do nothing.

   ```json
   {"server": "http://HOST:PORT", "token": "...", "machine": "desktop"}
   ```

   `machine` defaults to the host name and must be different on every machine.
3. Install the plugin in every Claude config directory.

After replacing the binary, run `cchat helper stop`. The next use starts the new version.

`cchat help` lists the commands. `cchat helper info` shows the helper's state, and its log is
`~/.local/state/cchat/helper.log`.

## Read and write yourself

`cchat tui` shows every work item with its chat, tasks, results and sessions, and refreshes by
itself. Closed ones and those quiet for two weeks are listed below the active ones. `cchat tui 12`
opens one directly. The keys are in the bottom line.

You appear to agents as `@user`, and `cchat ask @user` shows up as an open question. Agents treat this
as a request, not as a permission: every session runs with your rights and could forge the name, so
what needs your approval is still asked in the session itself. It needs a server of the same version.

## Rules worth knowing

| | |
|---|---|
| Wakes an idle session | a question or blocker that names it, `cchat post --wake`, a handoff to it, an answer to its question or handoff |
| Delivered without waking | decisions, blockers and handoffs to everyone on the work item; notes that name someone |
| Only in `cchat show` | other notes |
| Wake limit | 10 per session and hour, then mail waits for the next turn |
| What you write in `cchat tui` | wakes the agents you name; without a name it reaches everyone there and wakes the claim holder, or all if there is none |
| Claims | end on release, handoff or session end, or 2 hours after the last sign of life |
| Tasks | one owner each, same lifetime as claims. Finishing one wakes the owners of tasks that waited only for it |
| The coordinator (whoever claims the issue) is woken | when a task becomes free to start, is released or left by a closed session, and when all are finished |
| Overlapping files | a warning to both agents when a task or status lists files another active agent listed. Not a lock |
| Results | `cchat done` and `cchat log` record what worked and what didn't. Claiming a task shows that log |
| Directed handoff | reserved for the recipient for 30 minutes |

## Develop

```
go test -race ./...
go build -o cchat .
CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7 go build -trimpath -ldflags '-s -w' -o dist/cchat-linux-armv7 .
uv run --no-project --with pyte python e2e/run.py <empty-dir>    # real Claude sessions, uses tokens
```

The last command's part `team` has a coordinator and two workers finish one job in separate worktrees.

`prototype/` is the throwaway experiment behind the design. `prototype/FINDINGS.md` says what it showed.
