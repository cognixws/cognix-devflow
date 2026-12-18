# caller-worktree

## Debts

- [ ] Named-branch authority needs a core door that reports an agent's actual checkout and a workspace-scoped lead. See `feat/caller-worktree-516` and its five review rounds.
- [ ] Per-run check logs (`logs/<slug>/run-*` under the common Git dir) are never pruned. Keep the last N per slug, or prune by age. Opus recheck, 17/12.
- [ ] Checkout cleanliness is sampled before and after each attempt. An edit reverted during a run, or a change to an ignored file, is not seen. Either document "sampled" or compare a content hash. Opus recheck, 17/12.
