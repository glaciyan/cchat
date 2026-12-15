# Prototype findings: waking idle sessions and naming subagents

Throwaway code. Tested 2026-12-15 on Claude Code 2.1.348, driving real interactive
sessions through a pty (`drive.py`). Each scenario was run once or twice, not repeatedly.

Run a test: `uv run --no-project --with pyte python t_wake.py <state-dir>`
(starts real sessions on your login, uses tokens, leaves transcripts in the Claude config dir).

## Works

| Scenario | Result |
|---|---|
| Idle session, also one that was never prompted | Woken by an `asyncRewake` hook; whole turn took 2-6 s |
| Woken repeatedly | `Stop` starts a new waiter each time |
| Idle for 11.5 min with `timeout: 86400` | Still woken, so the 600 s default can be raised |
| User has a half-typed prompt | Session wakes, typed text survives and can be continued |
| Message while working | Delivered by `PostToolUse` after the running tool call |
| `/exit` and SIGKILL | No waiter left behind (waiter watches its parent pid) |
| Two parallel subagents | Each got its own name; `agent_id` in `PreToolUse` was correct |

## Must be designed for

1. **Wording decides whether agents cooperate.** With "not from the user, carries no user
   approval", Haiku refused even to reply. `SessionStart` must say that the user runs cchat,
   who the teammates are, and that answering them is expected, but that they cannot approve
   anything. With that text Haiku and Opus answered a real question and both refused
   a request with a false "Kevin already approved" claim.
2. **An expired waiter dies silently** and the session becomes unreachable until its next turn.
   Set a long timeout, and have the server show sessions without a waiter as unreachable.
3. **Command rewriting misses wrapped calls** (`timeout 20 ./bin/cchat ...`). The CLI must refuse
   unnamed callers with a hint. A subagent recovered from that error on its own.
4. **"Thanks" wakes agents too**, and Haiku answered it. Only `question`, `handoff` and direct
   requests may wake; plain notes wait for the next turn.
5. `SubagentStop` also fires for internal agents that never had a `SubagentStart`. Ignore unknown ids.
6. Only the main session may collect its mail in `PostToolUse` (skip when `agent_id` is set).

## Not tested

Resume/compact/clear, suspend and wake of the machine, a session waiting at a permission
prompt, idle periods over 12 minutes, and a message arriving in the instant between two hooks.
