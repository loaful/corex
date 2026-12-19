---
topic: setup
summary: The configuration agents run on: config.toml and routing.toml, validated and in effect
---
# Configuration

## Folder trust

`corex trust list` shows every folder-trust grant corex holds, read only:
each item's `root`, `source` (`explicit`, or `root:<R>` when a declared
root granted it), `at`, `exists` (the root is still on disk), `claude`
(`trusted` or `absent`), `codex` (`trusted`, `untrusted` for the user's
own "no", `absent`, or `not_git`: Codex never asks outside git), and
`root_declared` (for a `root:<R>` grant, whether R is still declared).
A store corex cannot read fails the command; nothing is written.

```bash
corex trust list --fields root,claude,codex
```

Taking a grant back is the user's: `corex trust revoke <dir>...` (and
`trust root remove --revoke`, which also revokes what the removed roots
granted) is human-only, exit 6 `guard_denied` for an agent. It clears
Claude's and Codex's trust for that root even when the user gave it before
corex did. A project a declared root still covers is granted again by the
next Epic or summon there until the root is removed. Tell the user the
command; never work around it.
