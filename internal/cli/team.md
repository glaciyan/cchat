# Several agents on one issue

Worth it only when the work splits into parts that can go on side by side.

## Coordinator: holds the issue (`cchat claim 12`)

1. Write the goal, constraints and how results are checked into `cchat summary`.
2. Add tasks: `cchat task "title" [--after T1,T2] [--files a,b]`, details in a heredoc. A task should
   make sense to someone who has read only it and the summary.
3. End your turn. You are woken when a task becomes free to start, when one is released or left
   behind, and when all are finished. Other results arrive at your next turn.
4. Merge the finished branches, run the full check, and post `cchat post --type decision` when the
   shared base moves, so the others rebase.

You work with the sessions the user opened. Ask the user if you need more.

## Everyone else

1. Move to a git worktree and branch of your own before changing code: your worktree tool, or
   `git worktree add .claude/worktrees/NAME -b NAME`.
2. `cchat claim T3 --dir WORKTREE`. It prints what was already tried. If someone else was faster, take
   another one. `--dir` records your branch; you can leave it out only while you are inside the worktree.
3. Commit on your branch. Push it if the coordinator is on another machine.
4. `cchat done T3 --dir WORKTREE --result worked|failed|unclear|dropped "what came out"`. It lists what is free next.
5. If you stop early, log what you learned, then `cchat release T3`.

Anyone may add tasks for parts that were missed. An overlap warning is not a lock: talk to the other
agent with `cchat ask`.

## Experiments, such as a large optimization

Tasks are ideas to try, and most will fail. The log keeps that knowledge, because reverted work
leaves no trace in git.

- The coordinator builds the benchmark and the correctness check first, as tasks the others wait for.
  The summary holds the exact commands, the baseline, the current best and the bounds.
- Make each task a different approach, not a variant, with its estimate in the text. Ideas that
  compete for the same code don't need `--files`: they are meant to overlap.
- Read `cchat log` before adding or claiming an idea.
- Log every experiment, also within a task: `cchat log --task T3 --dir WORKTREE --result failed "..."`. First line: the
  idea and the number. Then: why, before and after, how it was measured, and what it was compared to.
  Branch and commit are added for you, so commit first, and keep the branches of failed ideas.
- `failed` means measured and worse. Not measured well enough is `unclear`. Not tried is `dropped`.
- Parallel work ruins timings. On a shared machine, wrap builds and tests in
  `flock -s /tmp/bench.lock CMD` and every timed run in `flock /tmp/bench.lock CMD`, or compare
  instruction counts. Never compare timings from different machines.
- A win on a branch is a candidate. The coordinator merges one at a time and measures again, since
  two wins may not add up.
- At the end of a round, `cchat log --markdown` gives the coordinator the log as a document to commit.
  Agents don't each edit a log file in the repo: that conflicts on every merge.
