# Fixture provenance

`claude-*`, `codex-*`, `pi-*` and `negative-opencode-empty.ansi` (its
`opencode-empty.ansi`, kept only as a layout no supported harness draws)
screens without a `working` suffix are copied from herdr-projects
(`tests/fixtures/prompt_box/`), and the box recognizers and trust and
countdown rules of `../evaluate.go` and `../profiles/` are ported from its
`src/prompt_box.rs` and `src/trust_screen.rs`:

    MIT License

    Copyright (c) 2026 Elias Stravik

    Permission is hereby granted, free of charge, to any person obtaining a copy
    of this software and associated documentation files (the "Software"), to deal
    in the Software without restriction, including without limitation the rights
    to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
    copies of the Software, and to permit persons to whom the Software is
    furnished to do so, subject to the following conditions:

    The above copyright notice and this permission notice shall be included in all
    copies or substantial portions of the Software.

    THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
    IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
    FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
    AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
    LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
    OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
    SOFTWARE.

`claude-working*.ansi` were captured from Claude Code 2.1.283 in Herdr 0.9.1
(`herdr agent read --source visible --format ansi`) while the agent was
working, with a queued prompt, and with an unsent draft.

`rex-*.ansi` were captured from Rex 0.0.1792158932 (`rex capture --format=vt`)
with Claude Code 2.1.303 and Codex 0.163.0: an empty box showing the
placeholder hint, an unsent draft, and Claude's AskUserQuestion dialog.
`rex-*-trust-folder*.ansi` were captured the same way from Claude Code 2.1.358,
codex-cli 0.180.0, and agy 1.6.7, each started in a new folder; the folder's
path is replaced, and the user's own status line is taken out of agy's.

`synthetic-*.ansi` are written by hand or edited from the captures above
(`fixtures.toml` names each one's provenance and what was changed): dialogs
copied as Claude Code, Codex and agy draw them, a transcript quoting a trust
dialog above an empty box, OSC 8 hyperlinks inside agy's empty box as real agy
captures carry them, and shell prompts.
