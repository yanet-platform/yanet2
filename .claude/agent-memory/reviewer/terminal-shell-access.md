# Review shell access via TUI terminal

This reviewer has no bash/exec tool; `tools.tui.open_terminal` + `tools.tui.write_terminal` give a pty.
There is no terminal-read tool, so every command must redirect its output to a file (`cmd > /tmp/x.txt 2>&1`)
and the file is then read with the `read` tool. A foreground `grep -r` over a large tree blocks the shell for minutes:
run it with `timeout` or scope it to a subdirectory, and send `\u0003` to recover.
