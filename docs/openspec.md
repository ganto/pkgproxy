# OpenSpec

[OpenSpec](https://openspec.dev/) is a spec-driven planning layer for AI coding agents. It generates proposals, technical designs, and implementation tasks before code is written, and stores specifications alongside the repository for persistent context across sessions.

## Installation

Install the OpenSpec CLI (version 2.x) system-wide, so `openspec` is on the `PATH`.

The OpenSpec skills are installed at project scope (`skillsScope: project` in `openspec/config.yaml`) and committed under `.agents/skills/`. Claude Code reads them from `.claude/skills/`, which is gitignored, so link them once per clone or worktree:

```bash
openspec init --tools claude --scope project
```

After upgrading the CLI, refresh the committed skills and commit the result:

```bash
openspec update
```

## Usage

### CLI commands

| Command | Description |
|---------|-------------|
| `openspec init --tools claude --scope project` | Install or link the Claude Code skills |
| `openspec update` | Refresh the skills after upgrading the CLI |
| `openspec config profile` | Select a workflow profile |
| `openspec list` | List active changes (`--specs` for specs) |
| `openspec validate --all` | Validate all changes and specs |

### Skills (Claude Code)

The `core` profile provides these skills:

| Skill | Description |
|-------|-------------|
| `/openspec` | Entry point: where a change stands, what to do next |
| `/openspec-propose` | Create a new change with proposal, design, specs, and tasks |
| `/openspec-explore` | Think through an idea before or during a change |
| `/openspec-apply-change` | Implement tasks from a change |
| `/openspec-update-change` | Revise a change's planning artifacts |
| `/openspec-sync-specs` | Merge a change's delta specs into the main specs |
| `/openspec-archive-change` | Archive a completed change |

More workflows (new, continue, ff, bulk-archive, verify, onboard) can be enabled with `openspec config profile`.

### Spec format

Main specs in `openspec/specs/<capability>/spec.md` must contain a `## Purpose` section (at least 50 characters) followed by `## Requirements`, and every requirement needs at least one `#### Scenario:`. Run `openspec validate --specs` to check.

## Removal

Delete `.agents/skills/openspec*`, the `skillsScope` line in `openspec/config.yaml`, and uninstall the CLI.
