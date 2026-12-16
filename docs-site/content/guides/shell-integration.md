---
title: "Shell integration"
weight: 11
description: "Alias and shell-completion setup for using term-llm comfortably from the command line."
kicker: "Ergonomics"
source_readme_heading: "Shell Integration (Recommended)"
next:
  label: Version and updates
  url: /reference/version-and-updates/
---
Commands run by term-llm don't appear in your shell history. To fix this, add a shell function that uses `--print-only` mode.

### Zsh

Add to `~/.zshrc`:

```zsh
tl() {
  local cmd reply
  cmd=$(command term-llm exec --print-only "$@") || return
  [[ -n "$cmd" ]] || return 0
  {
    printf '%s\nRun this command? [y/N] ' "$cmd" && IFS= read -r reply
  } </dev/tty >/dev/tty || return 1
  [[ "$reply" == [yY] ]] || return 0
  print -sr -- "$cmd"  # add to history
  eval "$cmd"
}
```

### Bash

Add to `~/.bashrc`:

```bash
tl() {
  local cmd reply
  cmd=$(command term-llm exec --print-only "$@") || return
  [[ -n "$cmd" ]] || return 0
  {
    printf '%s\nRun this command? [y/N] ' "$cmd" && IFS= read -r reply
  } </dev/tty >/dev/tty || return 1
  [[ "$reply" == [yY] ]] || return 0
  history -s "$cmd"  # add to history
  eval "$cmd"
}
```

This `tl` function is an **exec-only helper**, not a general alias for `term-llm`. Use `tl "list files"` to get a command suggestion; continue to use `term-llm ask`, `term-llm chat`, and other full commands normally:

```bash
tl "find large files"
tl "install latest docker" -s      # with web search
tl "compress this folder"
```

`--print-only` can return the top suggestion without showing a picker when the terminal UI is unavailable (for example, with `CI=1`). Adding `--auto-pick`/`-a` skips the picker even when it is available.

Either way, `tl` shows the command on the controlling terminal and asks for confirmation. Type `y` and press Enter to add the command to history and run it in your current shell, where changes such as `cd` can persist. If you decline or the helper can't read confirmation from the terminal, it does neither. This check is in the helper; `term-llm`'s direct-execution autorun gate does not protect the shell's `eval`.
