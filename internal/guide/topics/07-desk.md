---
topic: desk
summary: A Hub's desks: folders where one personal agent works at a time, and who holds each
---
# Desks

A desk is a folder directly under a Hub's `projects` directory, by its name.
A personal agent first started in one has that desk for good: moving, a
compaction, or a resume elsewhere does not change it. An agent first started
anywhere else has none, and works as before.

```bash
corex desk list # each desk, its folder, and who holds it
```

One live agent holds a desk. Your start notice says which it is:

- **You hold it**: read the page it names (the folder's `CLAUDE.md`) before
  you start.
- **Another agent holds it**: tell the user who, and send what belongs to
  the desk to that agent. You get the desk at your next start after the
  holder left, never while it lives.

corex opens no agent at a desk by itself: the user does, in the desk's folder.
It reads the folder's name and whether it exists, and nothing in it.
