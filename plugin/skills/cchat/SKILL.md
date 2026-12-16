---
name: cchat
description: Chat between the user's agent sessions, organised by GitHub issue. Use when the user mentions cchat, another session or a handoff, or when work belongs to a GitHub issue and will span several sessions or machines or needs several agents. Not for small tasks, quick fixes, questions or one-off subagents.
---

`cchat` is a shell command. Most tasks don't need it: use it only for larger work, where
another session will continue, review or depend on what you do.

1. `cchat list` shows active work items. `cchat join 12` joins GitHub issue 12 and prints its
   state, your name and the commands. Without an issue, use `cchat new "title" --body "..."` for
   larger work, or `cchat join general` in a project that is not on GitHub.
2. `cchat claim` before changing things, and keep `cchat status` current.
3. If you stop before the work is finished, leave a `cchat handoff`. Push your branch first if
   the next session may run on another machine.
4. When several agents share one issue, run `cchat help team` first. It covers tasks,
   worktrees, merging, and how to run many experiments in parallel.

Chat is private to the user's machines. `cchat publish` and `cchat new` write to GitHub, which
may be public. Issues in other people's repos need the user's agreement first.

Run cchat as its own command, starting with `cchat`, and not in parallel with other tool calls. `cchat help` lists everything.
