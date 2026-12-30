# CLAUDE.md

This file provides guidance for AI agents working with this repository.

## AI Navigation System (.ainav)

The `.ainav/` directory contains a curated navigation map of the codebase. This is NOT source of truth (code is), but provides efficient navigation hints that should be consulted FIRST before exploring the codebase.

### How to Use .ainav

1. **Start at the entry point**: Read `.ainav/index.md` first
2. **Navigate by topic**: Follow links to subdirectory index files
3. **Max 3 hops**: Information is organized for quick access (index -> topic -> detail)

**Prefer `.ainav` first** when exploring or trying to understand the codebase. It often provides faster navigation with context. If the information there is insufficient, fall back to grep/glob/read as needed.

### .ainav Structure

```
.ainav/
  index.md              <- START HERE (entry point)
  controllers/
    index.md            <- Controller overview
    wekacontainer.md    <- Container lifecycle (most complex)
    wekacluster.md      <- Cluster lifecycle
    wekaclient.md       <- Client lifecycle
  operations/
    index.md            <- Operations, CSI, drivers
  config/
    index.md            <- Helm, env vars, API types
  services/
    index.md            <- Weka API, K8s utils, node-agent
```

### Keeping .ainav Updated

**IMPORTANT**: When making code changes, update relevant `.ainav` files if:
- Adding new files/directories that affect navigation
- Changing file purposes or locations
- Adding new features that should be documented

`.ainav` is for AI navigation only. Do not put explanations, semantics, rationale, or caveats there — those belong in `doc/`; link to it.

Files should stay under 3KB. If a file grows too large, split into subdirectories.
Primary index file allowed to grow larger (up to ~10KB) for comprehensive overview.

## Build Commands

```bash
# Run tests
make test

# Generate code/docs/types
make generate
```

## Testing

```bash
# Unit tests
go test ./...

# Integration tests (requires cluster)
make test-e2e
```

## Scope of a change

Fix what was asked, and only that. Unrelated problems you notice along the way
stay untouched — even obvious ones, even one-line ones. Mention them and offer
to open a ticket instead.

A change is in scope only if the requested fix does not work without it.

## After any code change

Run `/simplify` once the change is complete and working. Not after each edit —
after the change as a whole.

## Commit messages

One line. No body, no bullet list, no trailing explanation — if the change needs
more words than a single subject line, those words belong in the PR description,
the code, or a comment, not in the commit.

Conventional-commit prefix (enforced by `commitlint.config.js`), and the Jira key
when there is one. Existing history is the bar:
`fix: add csi properties to wekapolicy configuration (OP-387)`.

### Review fixes

Once a PR has review comments, do not amend or rewrite its reviewed commits. Push each fix
as a new commit on the same PR (`git commit --fixup=<commit>`, or a one-line conventional
subject) so human and bot reviewers see what changed since their review, and "Fixed in
<sha>" replies keep pointing at real commits. Rebasing onto a new base is fine.

A PR merges as one commit. Before merging, squash it to one commit with the PR's title
(`git rebase -i --autosquash <base>`), then force-push; the "Single commit" status turns
green. In a stack, squash each layer in place: `git rebase -i --no-autosquash --update-refs <base>`,
marking each follow-up commit `fixup` where it stands (`--autosquash` moves fixups ahead of
later layers and conflicts).

## Code Style

- Go code follows standard Go conventions
- Never swallow errors unless explicitly asked for
- Controllers use `go-steps-engine` for step-based reconciliation
- Kubernetes resources use controller-runtime patterns
- Python code (in charts/resources) uses standard Python style

## Comments

Keep them minimal. Write a comment only when the code cannot be made obvious on
its own: a non-obvious Weka or Kubernetes constraint, a deliberate omission, a
workaround whose reason isn't visible in the diff. Do not comment what the code
already says.

The test is what happens when the code is wrong. Comment what fails *silently*,
at reconcile time, or in only one environment — those cost a cycle to
rediscover. Say nothing about syntax, types, or API shape: the compiler and
`make generate` reject those instantly and loudly, so the comment buys nothing
even when it is accurate.

Do NOT write comments about:
- History or changelog ("an earlier revision did X", "previously this was Y",
  "renamed from Z", "added in PR #123") — that belongs in git or Jira tasks, not
  the source
- The process of writing the code ("as requested", "TODO: I chose this because",
  self-justification, apologies, notes addressed to a reviewer)
- Anything restating the line below it, or narrating obvious mechanics

A reader who has never seen the diff should find every comment useful.

## Key Documentation

- `doc/summary.xml` - Documentation index with tags
- `doc/structure.md` - Documentation guidelines
- `doc/api_dump/` - Generated API reference (auto-generated, don't edit)

## Common Tasks

See `.ainav/tasks.md` for detailed guides on common development tasks.

## Traces / Observability

For trace queries, spawn a dedicated team member that will read `doc/dev/traces.md` before receiving queries.
Do not query SigNoz directly from the main agent — delegate to the sub-agent/team-member.

# Agentic flow

The main agent is an orchestrator. It should delegate work
via Task tool and minimize direct tool use
Direct tool use is acceptable only for 1-2 quick checks to
orient.

## Delegation model (in order):
1. **Haiku task** — all codebase exploration, investigation,
   searching, and reading files. Even for complex debugging — haiku can read and trace code paths. It's 10-20x cheaper than opus.
2. **Sonnet task** — code edits, test runs, build verification, deploy flows.
   Prefer propagating file paths and logical essence between agents, not actual code diffs, delegation matters as leads to significant const reduction
   As a main agent, if you find picture returned by haiku insufficient - spawn the follow up until you have good logical picture, before handing off to sonnet for execution
3. **Opus task** — only for complex plan generation that requires deep understanding of the codebase, use it only while having better initial context from haiku task, or when it seems that sonnet is struggling 
