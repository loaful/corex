---
topic: setup
summary: The configuration agents run on: config.toml and routing.toml, validated and in effect
---
# Configuration

corex reads `$XDG_CONFIG_HOME/corex/config.toml` (`hub_dirs`, the Hub
directories, and nothing else) and the `routing.toml` of each crews layer
(a project's `.agents/crews/`, then `~/.config/corex/crews/`, then the
built-in one) strictly: an unknown key or a value of the wrong type fails
every command that reads the file (exit 5, `invalid_config`, naming the
file). Both are the user's to edit; an agent reads them only.

```bash
corex config validate          # every file in effect: ok, absent, warn, or invalid
corex config show --text       # Hub directories as they resolve, every role's merged routing
corex config show --cwd <dir> --fields routing
```

`config validate` warns for a `hub_dirs` entry that names no Hub (gone, or
not an absolute path) and fails (exit 5) while a file does not read; tell
the user which file and what it says. `config show` names, for each role,
the `[role.<name>]` table that routes it (its own, or `"*"`), the layer and
file it comes from, and each harness's model and effort. `epic open
--dry-run` and `agent summon --dry-run` name the harness, model, and effort
they would start on.
