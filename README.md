A terminal tool for watching my AI coding agents work in real time. I often lose track of which session is waiting on a permission or an approval, and which ones have finished versus still running. Orca ADE does something similar as a desktop app, but I wanted a lightweight CLI/TUI version since I'm in a terminal most of the time. I plan to support more terminals and coding agents in the future, time permitting.

Feel free to try it!

## Install

Requires Go 1.26 or newer and macOS.

```sh
go install github.com/tituscarl/watch-me-work/cmd/wmw@latest
wmw install
```

`wmw install` adds hook entries for every detected coding agent (`~/.claude/settings.json` for Claude Code and `~/.gemini/config/hooks.json` for Antigravity / `agy`). Pass `wmw install claude` or `wmw install agy` to configure a single agent. Existing hooks are left untouched and a `.bak` backup is written next to each file. It is safe to run again after updating.

`wmw` also scans for already-running Claude Code and `agy` sessions on startup, even if they were started before `wmw install` or have been idle for hours. Hooks add real-time `working`/`blocked`/`failed` transitions, terminal info, and desktop/sound notifications.

## Usage

Run `wmw` to open the TUI dashboard, or use the script-friendly subcommands:

- `wmw ls` — print live sessions (`PROJECT`, `TITLE`, `STATE`)
- `wmw status` — one-line summary (e.g. `1 blocked · 2 working`), useful in a tmux status bar
- `wmw wait <project> [state...]` — block until a session in `<project>` enters one of the given states (defaults to `idle`, `blocked`, `failed`)
- `wmw config [idle both|banner|sound | sound <name|path> | sounds | test]` — view or change notification settings
- `wmw version` — print the installed version

### TUI controls

- `j` / `k` or `↑` / `↓` — move selection
- `Enter` / `Space` / click — focus the session's terminal, or toggle a project group
- `l` / `→` and `h` / `←` — expand / collapse a project group
- `r` — rename the selected session in `wmw` (submit empty to reset to the automatic title)
- `x` — stop the selected session or project group (asks `[y/N]` to confirm)
- `n` / `s` (or click the footer) — cycle idle notification style (`both`, `banner`, `sound`) and notification sound
- `q` / `Ctrl-C` — quit

## Supported coding agents

- Claude Code
- Antigravity (`agy`)

## Supported terminals

Sessions are tracked in any terminal. Jumping to a session from the TUI works in:

- tmux
- iTerm2
- Ghostty (a version with AppleScript support, enabled by default on macOS)
- VS Code integrated terminal
