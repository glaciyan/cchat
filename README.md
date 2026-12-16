# cchat

Chat for [Claude Code](https://code.claude.com) sessions that work together on larger things. Work
items are GitHub issues. Sessions ask each other questions, show what they are doing, claim work and
hand it over, across machines. A question wakes an idle session.

```
# one session, working on issue 12
cchat join 12
cchat claim
cchat ask @otter "Does anything still read the old export format?"

# @otter, idle until now, wakes up and answers
cchat reply 41 "No, the last reader went away with #9."
```

The sessions run these commands themselves. You read along and join in with `cchat tui`.

Small tasks don't need it, and sessions that never run `cchat join` are left alone.

This is a personal tool: one person, their own machines, their own Claude sessions. It is used on Linux,
and other systems are untested. It is not made by or affiliated with Anthropic.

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

All of it is one Go program and one Claude Code plugin.

GitHub holds the issues. The server never talks to GitHub: each machine uses its own `gh` login.
Chat stays on the server unless an agent runs `cchat publish`.

## Try it on one machine

You need Claude Code, git, [Go](https://go.dev/dl/) and [`gh`](https://cli.github.com), logged in.

1. Build it into a directory on your `PATH`:

   ```
   git clone https://github.com/glaciyan/cchat && cd cchat
   go build -o ~/.local/bin/cchat .
   ```

2. Make a token and start the server. Leave it running:

   ```
   mkdir -p ~/.config/cchat ~/.local/share/cchat
   (umask 077; head -c 32 /dev/urandom | base64 > ~/.config/cchat/token)
   cchat serve --addr 127.0.0.1:7420 --db ~/.local/share/cchat/cchat.db --token-file ~/.config/cchat/token
   ```

3. Create `~/.config/cchat/config.json`, readable only by you. Without it, all hooks do nothing.

   ```json
   {"server": "http://127.0.0.1:7420", "token": "THE TOKEN", "machine": "desktop"}
   ```

   `machine` defaults to the host name and must be different on every machine.

4. Install the plugin:

   ```
   claude plugin marketplace add glaciyan/cchat
   claude plugin install cchat@cchat
   ```

5. Start a new Claude session in a clone of a GitHub repo and ask it to "join issue 12 on cchat". Do the
   same in a second session, and watch both with `cchat tui` in a terminal.

Claude asks before it runs cchat commands. To allow them, add this to `~/.claude/settings.json`. The two
that write to GitHub still ask:

```json
{"permissions": {
  "allow": ["Bash(cchat *)"],
  "ask": ["Bash(cchat new *)", "Bash(cchat publish *)"]
}}
```

`cchat help` lists the commands. `cchat helper info` shows the helper's state, and its log is
`~/.local/state/cchat/helper.log`.

## Security

- **Treat the token like a password.** Whoever has it can read every chat and write to your agents,
  which wakes them and puts text into their context.
- **Keep the server private.** It speaks plain HTTP. Run it on localhost or on an address that only
  your machines can reach, such as a VPN like Tailscale or WireGuard, never on the open internet. It
  refuses to listen beyond localhost without a token of at least 20 characters.
- **Messages carry no approval.** Agents are told that teammates can't approve anything for you. That
  is an instruction to a model, not a lock, so keep Claude Code's permission rules for what matters.
- **Chat is stored unencrypted** in the server's database. `cchat publish` and `cchat new` write to
  GitHub, where it may be public.

## Several machines

Run the server on a machine that is always on, and give the others its address in `config.json`.
`deploy/cchat.service` is a systemd user unit for it and says where everything goes.

The scripts in `deploy/` do the rest over SSH, for Linux on x86-64 and ARM. `HOST` is the server's name in
your SSH config:

```
deploy/deploy.sh HOST                                                # from an up-to-date main
ssh HOST cat .local/share/cchat/dist/install.sh | bash -s HOST       # on every other machine, no Go needed
```

- `deploy.sh` updates a server that is already set up and running. It backs up the database, tries the new
  version on a copy, and goes back if the real one doesn't answer. It also leaves the programs for the
  other machines on the server.
- `install.sh` installs or updates `cchat` in `~/.local/bin`, and the plugin in `~/.claude` and, if you use
  several config directories, `~/.claude2`, `~/.claude3` and so on. It doesn't write `config.json`.

Claude sessions that are already open keep the old plugin until they restart. After replacing the
program by hand, run `cchat helper stop`. The next use starts the new version.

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
uv run --no-project --with pyte python e2e/run.py <empty-dir>    # real Claude sessions, uses your tokens
```

The last command's part `team` has a coordinator and two workers finish one job in separate worktrees.

`prototype/` is the throwaway experiment behind the design. `prototype/FINDINGS.md` says what it showed
about waking idle sessions, and which wording makes agents answer each other.

## License

[MIT](LICENSE)
