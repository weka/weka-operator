# ci-gate: the required check for stacked PRs

`ci-gate` is the only required status check on `main`. It is produced by
`.github/workflows/ci_gate.yaml`, which runs the upgrade-extended and clients-only tests on
the lab cluster. Stacked PRs (GitHub native stacks, `gh stack`) are tested once per stack, on
the top layer, and lower layers cannot be merged untested. There is no merge queue.

## How it works

- `ci-gate` is a **commit status** on the PR's head commit, posted by the workflow's
  `report_status` job. No job is named `ci-gate`. A PR with no status shows "Expected" and
  cannot be merged.
- The `gate` job runs for every same-repo, non-draft PR and reaches one of three verdicts:
  - **skip** - counts as a pass, no tests. The `skip_ci_gate` label, or a commit range that is
    all chore/docs/ci.
  - **test** - runs the lab tests. The top of a stack, a non-stacked PR, or any layer carrying
    `run_ci_gate`.
  - **blocked** - no status at all, so the PR shows "Expected". A lower layer whose own commits
    need a test: the top's run covers it.
- Which commit range is inspected depends on position. A stack top (or non-stacked PR) inspects
  everything since the **stack base**, because its verdict covers every layer below it. A lower
  layer inspects only **its own** commits (`base..head`; in a stack a PR's base ref is the layer
  below it), so a chore/docs/ci-only layer passes itself and never waits for the layer above. The
  top's run greens such layers too (it computes the same per-layer range), so the outcome does
  not depend on which run finishes first.
- Before testing, the layers below are set to `pending`; when the tests pass they are set
  to `success`, so "Merge stack" on the tested layer can merge everything below it.
- A skip counts as a pass for that PR. A lower layer inherits the pass only if it is
  skippable on its own (same label, or its own commits are all chore/docs/ci).
- One execution at a time on the lab cluster: runs of different PRs wait for each other
  (turnstyle, oldest run first, held for the whole run). Each test job also waits until the lab
  kube contexts are not `in_use` on the testing service, which covers a clients-only re-run
  (it skips turnstyle) and executions started outside CI.
  A new push to a PR cancels that PR's running job and stops its remote execution.

## Continue vs from scratch

upgrade-extended looks at its own earlier attempts on the same commit, across all ci-gate runs and
re-run attempts, before starting. clients-only is short and always starts from scratch, on the
backend currently on the lab.

| Situation | Result |
|---|---|
| New commit | from scratch |
| `run_ci_gate` just added (first attempt of that run) | from scratch, but still fails if the previous execution is `running` / `pending` |
| Newest earlier job on this commit with an execution succeeded, or none started one | from scratch |
| Its execution is `failed` / `interrupted` (a cancelled job stops it: `interrupted`) | `POST /api/executions/{id}/continue`, same id polled |
| ... but another execution used the lab (`operator-mq-ci` / `ocp_clients`) since it stopped | from scratch |
| Its execution has any other status (`running`, `pending`, unknown) | job fails, nothing started |
| Continue call returns an error | job fails, no fallback to from scratch |

The execution id is read from the job's `Execution: ...` notice annotation. The operator image
published for the commit is read the same way (`Operator versions: ...`), and Publish Operator
is skipped when one exists - also on a `run_ci_gate` run, which restarts the lab executions only.

To test: `POST /api/executions/{id}/stop` on the running execution, then re-run the failed jobs.

## Expected behaviour

Stack notation: `main <- A <- B <- C`, C is the top. "Expected" means no status, blocked.

| Case | A | B | C | Notes |
|---|---|---|---|---|
| Non-stacked PR, ready | tests run, result on the PR | | | as before |
| Stack submitted as drafts, `gh pr ready C` | pending, then success | pending, then success | tests run | one run for the stack |
| Stack submitted ready (`gs submit --open`) | own run starts, cancelled by C's run (or success right away if chore/docs/ci-only) | same | tests run | drafts avoid the extra runs |
| C is a draft | Expected, or success if A is chore/docs/ci-only | Expected, or success if B is chore/docs/ci-only | no run | a draft top never runs; each layer below it is judged on its own commits, so A green does not make B green |
| B is docs-only, A and C have code | pending, then success | success (no tests) | tests run | B does not wait for C |
| C's tests fail | pending | pending | failure | nothing merges; push a fix to C or below |
| Push to A while C is green | Expected (new SHA) | stale | stale, needs rebase | `gs sync`, then C re-tests and re-greens A and B |
| Amend C while its tests run | pending | pending | old run cancelled, new run tests | remote execution of the old run stopped |
| `run_ci_gate` on B | pending, then success | tests run from scratch, own result | untouched | "Merge stack" on B lands A+B; label removed when the run ends |
| `skip_ci_gate` on C, A and B have code commits | Expected | Expected | success | skip does not reach non-skippable layers |
| `skip_ci_gate` on C, A is chore-only, B has code | success ("chore/docs/ci only") | Expected | success | only the skippable layer inherits |
| All commits in the stack are chore/docs/ci | success | success | success (no tests) | same as skip on C |
| `skip_ci_gate` on A alone | success | Expected | Expected | A mergeable alone; B and C still need C's run |
| Merge A+B via "Merge stack" on B | merged | merged | retargeted and rebased by GitHub, re-tests | new top re-tests, no manual sync needed |
| Close C without merging | stale | stale, still "2 of 3" | closed | recreate the stack with A and B (closed PRs stay in it) |
| Fork PR | Expected | | | never runs, never skips; push the branch into this repo to test |
| Someone posts a `ci-gate` status by hand | ignored | | | the ruleset accepts the context only from GitHub Actions |

## Labels

| Label | Effect |
|---|---|
| `run_ci_gate` | One-shot: run the tests from scratch on this PR, even if it is a lower layer; layers below it are held and greened like for a top. Removed automatically when the run ends. |
| `skip_ci_gate` | Count the tests as passed for this PR without running them. Reaches lower layers only if they are skippable themselves. |

## Slack

Each PR gets one thread on the channel. The `gate` job posts the parent when the verdict is
"test", and every test reports into it:

```
:rocket: CI started - PR #123, owner @someone
  :hourglass: upgrade-extended started      <- execution + run links
  :white_check_mark: upgrade-extended passed
  :hourglass: clients-only started
  :x: clients-only failed                   <- + the testing service's investigation
```

On a failure the reply carries the testing service's AI root-cause analysis
(`GET /api/executions/{id}/investigation`), which that service starts by itself when an
execution fails. A long analysis is split across several blocks, since Slack caps one at 3000
characters.

A re-run, or a new push to the same PR, reuses the existing thread. The parent's fallback text
carries `[ci-gate <repo>#<pr>]`, which `conversations.history` returns and Slack does not render;
later runs scan the channel for it. The brackets terminate the number, so `#12` does not match
`#123`. Losing the marker only costs a second thread.

Setup - both are needed, and Slack stays silent without them:

| Setting | Kind | Notes |
|---|---|---|
| `SLACK_BOT_TOKEN` | secret | scopes `chat:write` and `channels:history` (`groups:history` if the channel is private) |
| `SLACK_CHANNEL_ID` | variable | the bot must be a member of that channel |

The parent names the PR's owner. Resolving them to a real `@` mention takes the author's email -
their public GitHub one, else the head commit's - and looks it up with `users.lookupByEmail`, which
needs the optional scope `users:read.email`. Without that scope, with a private
`users.noreply.github.com` address, or with no Slack account on that address, the line falls back to
the plain GitHub login.

Slack is best-effort throughout: every failure is a `::warning::`, never a job verdict.

## Drive-sharing regression (optional)

`.github/workflows/drive_sharing.yaml` runs the `drive-sharing-regression` flow on a k3s cluster of
Scalar backend VMs that it requests for the run. It is not a required check: a failure shows on the PR
but does not block the merge, and ci-gate ignores it. It does not use the ci-gate lab, so the two never
wait for each other, and runs of different PRs run in parallel.

- Runs on a ready, same-repo PR (drafts and forks are skipped, even with the label) that changes
  `internal/capacityplanner/`, `internal/controllers/allocator/`, `internal/services/ssdproxy/`,
  `wekacontainer/funcs_proxy.go`, `wekacontainer/funcs_virtual_drives*.go`,
  `wekacluster/funcs_fd_planning*.go` or `wekacluster/steps_planner_apply*.go`. Changes to `*_test.go`
  files alone don't trigger it. Each PR is judged on its own diff (in a stack, against the layer below).
- In a stack, only the **topmost** ready layer that changes these paths runs it: a lower layer that also
  changes them is skipped with a notice naming that layer, since its code is part of what the upper one
  tests. Without such an upper layer, when it is still a draft, or when it is not restacked on the lower
  layer's new commit yet (the lower layer was pushed alone), the lower one runs as usual.
- Label `run_drive_sharing` runs it for any PR, including a skipped lower layer; while the label stays,
  every push runs it. Every run, re-runs included, starts a fresh execution: earlier executions of the
  commit are ignored whatever their status, only the operator image is reused.
- The operator is built from the PR's head commit (not GitHub's merge commit), and an image already
  published for that commit is reused.
- After building the operator, `.github/scripts/vm_cluster.sh acquire` files a Port Machine Request for
  `DRIVE_SHARING_VM_COUNT` (default 6) VMs under claim `ds-<run id>-<attempt>` with a 3 h TTL, run as
  the author of the PR's head commit (Port's `run_as`), so the claim and kubeporter's Slack messages are
  theirs; if Port has no user with that email, the CI service user owns it. A
  rejected request (VM pool busy) is retried every 2 min for up to 1 h, then the run fails. Once Port
  links the cluster's kubeconfig in Vault, the job registers it with the testing service as a kube
  context of the same name and waits (up to 15 min) for all VMs to be Ready nodes.
- The execution runs on that context with weka image `DRIVE_SHARING_WEKA_IMAGE`. Afterwards, whatever
  the outcome, the job stops a still-running execution (when the reply to its create request was lost,
  whatever runs on the run's kube context), releases the claim and unregisters the context;
  the TTL frees the VMs if that fails. A Machine Request fulfilled after the job already released
  (acquire timed out or was cancelled) keeps its VMs until that 3 h TTL. The job's limit is 5 h.
- A new push cancels the PR's previous run, which stops its remote execution and releases its VMs.
- Slack: like ci-gate (see [Slack](#slack), same settings), but in a thread of its own per PR, marked
  `[drive-sharing <repo>#<pr>]`: a started reply, then the result, with the investigation on failure.
- The claim owner is taken from the head commit's author email, a git field anyone with push access can
  set: the claim can be filed under someone else. It only misattributes the claim; it grants nothing.
- Settings: secrets `PORT_CLIENT_ID`, `PORT_CLIENT_SECRET` (a Port service user); variables
  `PORT_API_URL` (Port API base, ending in `/v1`), `DRIVE_SHARING_WEKA_IMAGE`, optional
  `DRIVE_SHARING_VM_COUNT`, and `WEKA_TESTING_SERVICE_URL`.

## Known limits

- A lower layer with code commits has no status of its own until the top's run greens it. That
  is deliberate: only the top runs the stack's test. Label it `run_ci_gate` to give it its own
  run, or `skip_ci_gate` to pass it without one.
- Once the layer above is green, a layer can be merged alone until the stack merge happens.
  GitHub requires the layer's own state to be mergeable for the stack merge, so this window
  cannot be closed while humans keep the Merge button.
- Removing `skip_ci_gate` or `run_ci_gate` from a **lower** layer re-evaluates it: a skip-based
  green (its own, or mirrored by a top) is reset to `pending` if its own commits need a test, and
  the layer waits for the top again. A green from a passed test is left in place.
- If the layer below was force-pushed and this layer has not been restacked yet, its own range
  still contains the dropped commits, so a docs-only layer can read as "has code" and be blocked
  until `gs sync`. Safe direction, just a stale verdict.
- Cancelling a job takes GitHub 20 to 50 seconds to take effect.
- The thread lookup scans the channel's last 1000 top-level messages. A PR whose thread has
  fallen past that, or a token without `channels:history`, starts a new thread instead of
  reusing the old one; nothing else breaks.
- A cancelled run stops its execution, which the testing service records as `interrupted`
  rather than `failed`, so no investigation is produced and the reply carries the status alone.
- On a failure the report step waits up to ~5.5m for the investigation, and it runs on the lab
  runner, so the cluster stays reserved for that long after the test itself has finished.
- `run_ci_gate` is removed when its run ends, pass or fail. On a **lower** layer, both re-running
  that run and pushing a fix afterwards give a blocked run (gate green, tests skipped, a red
  status stays). Add the label again: that run starts from scratch.
- Old PRs whose branch predates `ci_gate.yaml` cannot report the status; rebase them.
