A terminal tool for watching my AI coding agents work in real time. I often lose track of which session is waiting on a permission or an approval, and which ones have finished versus still running. Orca ADE does something similar as a desktop app, but I wanted a lightweight CLI/TUI version since I'm in a terminal most of the time. I plan to support more terminals and coding agents in the future, time permitting.

Feel free to try it!

## Install

Requires Go 1.26 or newer and macOS.

```sh
go install github.com/tituscarl/watch-me-work/cmd/wmw@latest
wmw install
```

`wmw install` adds hook entries for every detected coding agent (`~/.claude/settings.json` for Claude Code and `~/.gemini/config/hooks.json` for Antigravity / `agy`). Pass `wmw install claude` or `wmw install agy` to configure a single agent. Existing hooks are left untouched and a `.bak` backup is written next to each file. It is safe to run again after updating.

Then run `wmw` to open the dashboard. `wmw ls`, `wmw status`, and `wmw wait <project>` give the same information in script-friendly form.

## Supported coding agents

- Claude Code
- Antigravity (`agy`)

## Supported terminals

Sessions are tracked in any terminal. Jumping to a session from the TUI works in:

- iTerm2
- Ghostty (a version with AppleScript support, enabled by default on macOS)
- VS Code integrated terminal
