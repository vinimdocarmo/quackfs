#!/usr/bin/env python3
"""Drive interactive `op log -file <file>` in a real PTY and record evidence.

The raw PTY stream is replayed into a tiny terminal screen model so the saved
transcript shows the rendered screen (not ANSI escape fragments) after the
initial draw and after each key sent.
"""

import argparse
import codecs
import errno
import fcntl
import os
import pty
import re
import select
import shlex
import signal
import struct
import sys
import termios
import time
import unicodedata

ROWS = 40
WIDE_COLS = 120
NARROW_COLS = 60
VERSION_ROW = re.compile(r"^\s*([0-9a-f]{8}(?:-[0-9a-f]+){4})\s+")
TERMINAL_QUERY = re.compile(rb"\x1b(?:\](1[01]);\?(?:\x07|\x1b\\)|\[6n)")

KEYMAP = {
    "up": b"\x1b[A",
    "down": b"\x1b[B",
    "enter": b"\r",
    "d": b"d",
    "q": b"q",
}


class Screen:
    """Minimal VT100 screen for the escape sequences bubbletea emits."""

    def __init__(self, rows, cols):
        self.rows = rows
        self.cols = cols
        self.grid = [[" "] * cols for _ in range(rows)]
        self.selected_rows = [False] * rows
        self.selected_style = False
        self.row = 0
        self.col = 0
        self.state = "normal"
        self.csi = ""
        self.osc_escaped = False

    def clear(self):
        self.grid = [[" "] * self.cols for _ in range(self.rows)]
        self.selected_rows = [False] * self.rows
        self.row = 0
        self.col = 0

    def scroll(self):
        self.grid.pop(0)
        self.grid.append([" "] * self.cols)
        self.selected_rows.pop(0)
        self.selected_rows.append(False)
        self.row = self.rows - 1

    def newline(self):
        self.row += 1
        if self.row >= self.rows:
            self.scroll()

    def put(self, ch):
        if ch == "\r":
            self.col = 0
            return
        if ch == "\n":
            self.newline()
            return
        if ch == "\b":
            self.col = max(0, self.col - 1)
            return
        if ch == "\t":
            self.col = min(self.cols - 1, ((self.col // 8) + 1) * 8)
            return
        code = ord(ch)
        if code < 32 or code == 127:
            return
        width = 0 if unicodedata.combining(ch) else (
            2 if unicodedata.east_asian_width(ch) in ("W", "F") else 1
        )
        if width == 0:
            return
        if self.col + width > self.cols:
            self.col = 0
            self.newline()
        if 0 <= self.row < self.rows and 0 <= self.col < self.cols:
            self.grid[self.row][self.col] = ch
            # The first character of a Version Tag is in column 1. Its
            # background distinguishes the selected row even if the text is unchanged.
            if self.col == 1:
                self.selected_rows[self.row] = self.selected_style
            if width == 2 and self.col + 1 < self.cols:
                self.grid[self.row][self.col + 1] = ""
        self.col = min(self.cols, self.col + width)

    def erase_line(self, mode):
        if not (0 <= self.row < self.rows):
            return
        if mode == 2:
            self.grid[self.row] = [" "] * self.cols
            self.selected_rows[self.row] = False
        elif mode == 0:
            if self.col <= 1:
                self.selected_rows[self.row] = False
            for c in range(self.col, self.cols):
                self.grid[self.row][c] = " "
        elif mode == 1:
            if self.col >= 1:
                self.selected_rows[self.row] = False
            for c in range(0, min(self.col + 1, self.cols)):
                self.grid[self.row][c] = " "

    def erase_display(self, mode):
        if mode in (2, 3):
            self.grid = [[" "] * self.cols for _ in range(self.rows)]
            self.selected_rows = [False] * self.rows
        elif mode == 0:
            self.erase_line(0)
            for r in range(self.row + 1, self.rows):
                self.grid[r] = [" "] * self.cols
                self.selected_rows[r] = False
        elif mode == 1:
            self.erase_line(1)
            for r in range(0, self.row):
                self.grid[r] = [" "] * self.cols

    def handle_csi(self, params, final):
        private = params[:1] in ("?", ">", "=", "!")
        raw = params
        if private:
            raw = raw[1:]
        nums = []
        for part in raw.split(";"):
            part = part.strip()
            try:
                nums.append(int(part)) if part else nums.append(0)
            except ValueError:
                nums.append(0)

        def arg(index, default):
            if index < len(nums) and nums[index] > 0:
                return nums[index]
            return default

        if final in ("H", "f") and not private:
            self.row = min(self.rows - 1, max(0, arg(0, 1) - 1))
            self.col = min(self.cols - 1, max(0, arg(1, 1) - 1))
        elif final == "A":
            self.row = max(0, self.row - arg(0, 1))
        elif final == "B":
            self.row = min(self.rows - 1, self.row + arg(0, 1))
        elif final == "C":
            self.col = min(self.cols - 1, self.col + arg(0, 1))
        elif final == "D":
            self.col = max(0, self.col - arg(0, 1))
        elif final == "E":
            self.row = min(self.rows - 1, self.row + arg(0, 1))
            self.col = 0
        elif final == "F":
            self.row = max(0, self.row - arg(0, 1))
            self.col = 0
        elif final == "G":
            self.col = min(self.cols - 1, max(0, arg(0, 1) - 1))
        elif final == "d":
            self.row = min(self.rows - 1, max(0, arg(0, 1) - 1))
        elif final == "J":
            self.erase_display(arg(0, 0))
        elif final == "K":
            self.erase_line(arg(0, 0))
        elif final == "h" and params == "?1049":
            self.clear()
        elif final == "m":
            # op log sets the selected row's background to ANSI color 57.
            if any(nums[index:index + 3] == [48, 5, 57] for index in range(len(nums))):
                self.selected_style = True
            elif any(code in (0, 49) for code in nums):
                self.selected_style = False

    def feed(self, text):
        for ch in text:
            if self.state == "normal":
                if ch == "\x1b":
                    self.state = "esc"
                else:
                    self.put(ch)
            elif self.state == "esc":
                if ch == "[":
                    self.state = "csi"
                    self.csi = ""
                elif ch == "]":
                    self.state = "osc"
                    self.osc_escaped = False
                elif ch in "()*+":  # charset selection: consume one more char
                    self.state = "charset"
                else:
                    self.state = "normal"
            elif self.state == "charset":
                self.state = "normal"
            elif self.state == "csi":
                if 0x40 <= ord(ch) <= 0x7E:
                    self.handle_csi(self.csi, ch)
                    self.state = "normal"
                    self.csi = ""
                else:
                    self.csi += ch
            elif self.state == "osc":
                if ch == "\x07":
                    self.state = "normal"
                elif ch == "\x1b":
                    self.state = "osc_escaped"
            elif self.state == "osc_escaped":
                if ch == "\\":
                    self.state = "normal"
                else:
                    self.state = "osc"

    def contains(self, needle):
        return any(needle in "".join(row) for row in self.grid)

    def render(self):
        lines = ["".join(row).rstrip() for row in self.grid]
        for index, line in enumerate(lines):
            if self.selected_rows[index] and VERSION_ROW.match(line):
                lines[index] += "  [selected]"
        while lines and not lines[-1].strip():
            lines.pop()
        return "\n".join(lines)

    def selected_version(self):
        return self.version_where(lambda index, line: self.selected_rows[index])

    def head_version(self):
        return self.version_where(lambda index, line: line.rstrip().endswith("✓"))

    def version_where(self, matches):
        for index, row in enumerate(self.grid):
            line = "".join(row)
            version = VERSION_ROW.match(line)
            if version and matches(index, line):
                return version[1]
        return None


def exit_code_from_status(status):
    if os.WIFEXITED(status):
        return os.WEXITSTATUS(status)
    if os.WIFSIGNALED(status):
        return 128 + os.WTERMSIG(status)
    return 1


class Terminal:
    def __init__(self, pid, master, cols):
        self.pid = pid
        self.master = master
        self.screen = Screen(ROWS, cols)
        self.raw = bytearray()
        self.decoder = codecs.getincrementaldecoder("utf-8")("replace")
        self.status = None
        self.query_tail = b""

    def answer_queries(self, chunk):
        data = self.query_tail + chunk
        end = 0
        for query in TERMINAL_QUERY.finditer(data):
            number = query[1]
            if number is None:
                reply = b"\x1b[1;1R"
            else:
                color = b"ffff" if number == b"10" else b"0000"
                reply = b"\x1b]" + number + b";rgb:" + b"/".join([color] * 3) + b"\x1b\\"
            os.write(self.master, reply)
            end = query.end()
        # OSC and CSI requests may straddle two reads.
        self.query_tail = data[end:][-7:]

    def drain(self):
        for _ in range(64):
            ready, _, _ = select.select([self.master], [], [], 0.02)
            if not ready:
                return
            try:
                chunk = os.read(self.master, 4096)
            except OSError as exc:
                if exc.errno != errno.EIO:  # Linux PTY hangup when the child exits
                    raise
                return
            if not chunk:
                return
            self.raw.extend(chunk)
            self.screen.feed(self.decoder.decode(chunk, final=False))
            if self.status is None:
                self.answer_queries(chunk)

    def wait_for(self, condition, description):
        deadline = time.monotonic() + 10
        while time.monotonic() < deadline:
            self.drain()
            pid, status = os.waitpid(self.pid, os.WNOHANG)
            if pid:
                self.status = status
                self.drain()
            if condition():
                return
            if self.status is not None:
                raise RuntimeError(f"op log exited before {description}")
        raise TimeoutError(f"timed out waiting for {description}")

    def close(self):
        if self.status is None:
            try:
                os.kill(self.pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
            _, self.status = os.waitpid(self.pid, 0)
        self.drain()
        os.close(self.master)


def drive(terminal, keys, sent, snapshots):
    screen = terminal.screen
    terminal.wait_for(
        lambda: b"q: Quit" in terminal.raw and screen.selected_version(),
        "the initial history screen with a selected version",
    )
    snapshots.append(("initial", screen.render()))
    for raw_key in keys:
        if terminal.status is not None:
            raise RuntimeError(f"op log exited before key {raw_key}")
        expects_failure = raw_key.endswith("!")
        key = raw_key[:-1] if expects_failure else raw_key
        if key == "narrow":
            if terminal.status is not None:
                raise RuntimeError("narrow resize attempted after exit")
            fcntl.ioctl(terminal.master, termios.TIOCSWINSZ, struct.pack("HHHH", ROWS, NARROW_COLS, 0, 0))
            sent.append(raw_key)
            terminal.wait_for(lambda: terminal.status is not None, "narrow-terminal plain fallback")
            if exit_code_from_status(terminal.status) != 0:
                raise RuntimeError(f"op log exited {exit_code_from_status(terminal.status)} after narrow resize")
            if b"Snapshot history for Database File:" not in terminal.raw:
                raise RuntimeError("narrow resize did not print plain history")
            snapshots.append((f"after {raw_key}", terminal.raw.decode("utf-8", errors="replace")))
            continue
        selected = screen.selected_version()
        head = screen.head_version()
        if not expects_failure and ((key == "enter" and head == selected) or (key == "d" and head is None)):
            raise RuntimeError(f"key {key} has no observable head change in this state")

        payload = KEYMAP[key]
        if os.write(terminal.master, payload) != len(payload):
            raise RuntimeError(f"could not send the full {key} key sequence")
        sent.append(raw_key)

        if key == "q":
            terminal.wait_for(lambda: terminal.status is not None, "op log to quit")
            continue
        if expects_failure:
            terminal.wait_for(
                lambda: terminal.status is None and screen.contains("Error:"),
                "a Head mutation error to be shown while staying open",
            )
            if screen.head_version() != head:
                raise RuntimeError("a failed Head mutation changed the Head marker")
            snapshots.append((f"after {key} (failed)", screen.render()))
            continue
        if key == "enter":
            terminal.wait_for(lambda: screen.head_version() == selected, "the selected version to be marked head")
        elif key == "d":
            terminal.wait_for(lambda: screen.head_version() is None, "the head marker to disappear")
        else:
            terminal.wait_for(
                lambda: screen.selected_version() not in (None, selected),
                "the selected row to move",
            )
        snapshots.append((f"after {key}", screen.render()))
    if terminal.status is None:
        raise RuntimeError("key sequence must finish by quitting op log (q)")


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--output", required=True)
    parser.add_argument("--raw", required=True)
    modes = parser.add_mutually_exclusive_group(required=True)
    modes.add_argument("--keys")
    modes.add_argument("--plain", action="store_true")
    parser.add_argument("--file", required=True)
    parser.add_argument("--op", required=True)
    parser.add_argument("--feature", required=True)
    parser.add_argument("--entry", required=True)
    parser.add_argument("--name", required=True)
    parser.add_argument("--run-id", required=True)
    args = parser.parse_args()

    keys = args.keys.split(",") if args.keys is not None else []
    cols = NARROW_COLS if args.plain else WIDE_COLS
    argv = [args.op, "log", f"-file={args.file}"]
    env = os.environ.copy()
    env.pop("NO_COLOR", None)
    env.update(TERM="xterm-256color", CLICOLOR_FORCE="1")

    pid, master = pty.fork()
    if pid == 0:
        try:
            fcntl.ioctl(0, termios.TIOCSWINSZ, struct.pack("HHHH", ROWS, cols, 0, 0))
            os.execvpe(argv[0], argv, env)
        except Exception as exc:
            sys.stderr.write("op_tui.py: exec failed: %s\n" % exc)
            os._exit(127)

    terminal = Terminal(pid, master, cols)
    sent = []
    snapshots = []
    error = ""
    failure_code = 0
    try:
        if args.plain:
            terminal.wait_for(lambda: terminal.status is not None, "the narrow-terminal output")
            if b"Snapshot history for Database File:" not in terminal.raw or b"\x1b[?1049h" in terminal.raw:
                raise RuntimeError("expected plain history without an alternate screen")
        else:
            drive(terminal, keys, sent, snapshots)
    except TimeoutError as exc:
        error, failure_code = str(exc), 124
    except (RuntimeError, OSError, KeyError) as exc:
        error, failure_code = str(exc), 1
    finally:
        terminal.close()

    code = failure_code or exit_code_from_status(terminal.status)
    with open(args.raw, "xb") as fh:
        fh.write(terminal.raw)

    header = [
        "run_id: %s" % args.run_id,
        "feature: %s" % args.feature,
        "entry_point: %s" % args.entry,
        "artifact: %s" % args.name,
        "captured_at: %s" % time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
        "command: " + shlex.join(["op", *argv[1:]]),
        "pty_size: %dx%d" % (cols, ROWS),
        "requested_keys: %s" % ",".join(keys),
        "sent_keys: %s" % ",".join(sent),
        "exit_code: %d" % code,
    ]
    with open(args.output, "w", encoding="utf-8") as fh:
        fh.write("\n".join(header) + "\n")
        for label, rendered in snapshots:
            fh.write("--- screen: %s ---\n" % label)
            fh.write(rendered + "\n")
        if args.plain or error:
            fh.write("--- combined terminal output ---\n")
            fh.write(terminal.raw.decode("utf-8", errors="replace"))
        if error:
            fh.write("\nerror: " + error + "\n")

    if error:
        sys.stderr.write("op_tui.py: " + error + "\n")
    return code


if __name__ == "__main__":
    sys.exit(main())
