---
name: security-reviewer
description: "Security review of a pullgate change before it is committed or merged. Use for every pull request and every uncommitted change that touches Go code, units, example configs, CI, release, or the design and threat model."
---

# security-reviewer (Codex form of a Claude agent)

This skill only points to the agent file. The rules live in one place:
`.claude/agents/security-reviewer.md` at the repo root. Claude runs that file as a
subagent; Codex uses this skill.

1. Read `.claude/agents/security-reviewer.md` in full. Skip its front matter
   (`tools:`, `model:` and the like are Claude settings).
2. Do what it says, as that agent: its steps, its checks and its output
   format. Where it names a Claude tool or subagent, use the nearest Codex
   tool.
3. For a review, keep it independent: if you can, run steps 1-2 in a
   subagent that starts without your history (`spawn_agent` with
   `fork_turns` set to `none`) and give it this skill's name and the change
   to review. Otherwise do it yourself, and say so.

If the agent file is missing, stop and say so. Do not guess its rules.
