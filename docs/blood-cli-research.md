# Blood CLI research for QuackFS `op`

**Status:** Research for the design discussion. No CLI contract, package layout, or build change is approved here.

## Which version?

The local `blood` worktree at `2ff7669bf6708a3193e83ff4a5f0e006c1a79b2b` sets `toolchain: "0.0.27"` in `blood/workspace.blood:4`; its Blood workflow and devcontainer also pin `0.0.27`. [PR #90] has a different head, `9479da3122705161b4dc4648707c0c9246685c23`: its [workspace manifest] confirms `0.0.30`. The primary references below use the exact Blood [`v0.0.30` tag][Blood 0.0.30] (`c28f09053cb2fdabfd3bd6ee6aa8222ad3614309`), cross-checked against the installed `blood 0.0.30` guides. The parser findings also apply to [Blood 0.0.27]: the only implementation change under `std/cli` between the two tags is how [`cli.report`][Report in 0.0.27] handles stdout write failures, described below. Isolated builds and tests ran with both releases.

## Building two executables

The mount member already has `entry: "quackfs.main"`, and `make build-blood` explicitly builds that symbol to `quackfs.blood.exe`. Blood builds one executable per `blood build [ENTRY] [-o OUT]` invocation. From a member directory, omitting `ENTRY` uses that member's `Package.entry`. From the `blood/` workspace root, which has no `package.blood`, omitting it is an error for both `build` and `run`; `Workspace.default` does not select an executable. A standalone executable entry can be `pub fn main() -> u8` with no arguments; the return value is the process status. [Mount manifest] · [Makefile] · [Build/run flags] · [Entry resolution] · [Packages guide] · [Effects guide]

Two layouts work with these rules:

- **Sibling workspace app:** `apps/op/package.blood` with `name: "op"`, `src: "."`, `entry: "op.main"`, plus `namespace op` and a public `main`. The existing `members: ["apps/*", "packages/*"]` covers it. From `blood/`: `blood build op.main -o ../op.blood.exe` and `blood run op.main -- head set --file db.duckdb`. Each app has its own manifest, direct dependencies and capability grants. `caps: [.Env, .Stdio]` suffices for the parser and console wrapper below; actual storage and terminal code would need its own capabilities. A member's manifest `entry` does not by itself grant root authority if another member declares it as an ordinary dependency. [Workspace manifest] · [Packages guide] · [Program-root rules]
- **Second main in the mount package:** a separate namespace such as `quackfs.tools` can expose `quackfs.tools.main`, built with `blood build quackfs.tools.main -o ../op.blood.exe`. The package still has one manifest default, `quackfs.main`, and both entry points share its manifest. Blood explicitly tests building and executing secondary public mains. [Packages guide] · [Secondary-main test]

## What `cli` can express

The library lives under `std/cli`, but the Blood namespace is **`cli`**. `@derive(cli.Command)` maps an enum to kebab-case subcommands and a struct or variant fields to options or positionals. A variant can contain another derived enum, giving `head set` and `head clear` their own flags and help. A struct containing an enum can also declare parent options; child commands see ancestor options unless shadowed. Use `cli.describe<T>(name)` to get the shared spec, or construct one with `cli.root`, `cli.sub(mut spec, parent, name, help)` and `cli.arg(mut spec, cmd, field, kind, attrs)`. [Command derive] · [Nested derive test] · [Spec builders] · [Option scopes]

| Area | Available behavior and compatibility gaps |
|---|---|
| Argument input | `std.os.args() -> Vec<str>` reads `argv[1..]` through `std.sys.Env`, replacing invalid UTF-8 with `U+FFFD`. `std.os.args_bytes() -> Vec<std.bytes.Bytes>` skips the same `argv[0]` and preserves bytes on POSIX; `std.os.argv0_bytes()` is separate. `cli.parse<T>(Vec<str>)` and `cli.parse_bytes<T>([std.bytes.Bytes])` take explicit argv and fail with `cli.Usage`. With the byte parser, `std.path.OsPath` keeps raw option values on POSIX; positional `cli.RawOperand` also records whether `--` preceded it. A `str` option rejects malformed UTF-8 with an argument index and byte offset. On Windows the host command line is decoded from UTF-16. [OS argv] · [Parser entry points] · [Raw argv test] |
| Flags and values | Usual spellings are `--file value`, `--file=value`, and declared single-character short flags (which can cluster). Derived scalar `str` without a default is required, but an explicitly supplied empty string still counts as a value. `Option<T>` allows absence; `Vec<T>` can collect repeated values; attributes cover defaults, environment fallback, negation, `last_wins`, arity, dependencies and conflicts. Repeated scalar options are refused by default; `last_wins: true` opts in. `bool` is a presence flag, and `cli.Toggle` accepts `--plain=true` / `--plain=false`, with the last occurrence winning. `--` ends option recognition when read as a separator. [Derive attributes] · [Value types] · [Flag tests] · [Repeat test] · [Scanner] |
| Go flag compatibility | `alias: "-file"` accepts `-file db.duckdb` as an exact token, **but not** `-file=db.duckdb`; likewise `alias: "-plain"` accepts the bare switch, not `-plain=false`. Standard `--file=-name` works. A value-taking option also consumes the next token even when it looks like a flag: `--file -plain` parses with filename `-plain`. The Go CLI explicitly rejects separate hyphen-leading values and tests that `-file=-h` still works. Matching those behaviors would require handling legacy spelling and missing-value checks at the argv boundary, or a parser that owns those rules. [Exact alias scanner] · [Scanner step] · [Go flag validation] · [Go flag-like filenames test] |
| Help and diagnostics | Built-ins `-h`, `--help`, `--help-all` render short, long, and hidden-inclusive help for the active command. A nonempty version enables `-V`/`--version`. The parser produces `cli.Usage { message, usage, code, kind }` with `.Help`, `.Version`, `.Completion` or `.Error { err }`. `cli.help(spec, cmd, level)` and `cli.usage(spec, cmd)` render separately; error modes are clap-style, compact and JSON (`cli.with_error_style` and `cli.parse_spec<T>(move spec, args: [str])` are configurable text entry points). Bare `help` is not a built-in verb. With no default action, missing/unknown subcommands are usage errors (stderr, `2` with `cli.report`); Go `op` recognizes `help` at root and under `head`, and empty/unknown root commands print usage to stdout and return `1`. [Help renderer] · [Spec builders] · [Structured outcomes] · [Error rendering] · [Go dispatch] · [Go head dispatch] |
| Completions | `--completions bash`, `--completions=zsh`, and `--completions fish` emit static, whole-program scripts from the command tree. `cli.complete(spec, cli.Shell.Bash)` (also `.Zsh` / `.Fish`) returns the script as text. Hints come from `complete:` (`files`, `dirs`, `none`, a word list) or the value type's `choices()`; unhinted values fall back to shell file completion. The generator provides no live lookup of Database Files or Version Tags, and emitting the script does not install it. [Completion API] · [Completion parsing] · [Nested shell tests] |

The Go surface to compare is `log -file ... [-plain]`, `clone -source ... -target ... -version-tag ...`, `head set -file ... -version-tag ...`, and `head clear -file ...`. It checks required nonempty arguments and rejects extra operands before opening storage. The typed parser can express the tree; spelling, validation order, rendered usage and exit codes need their own compatibility decision. [Go dispatch] · [Go clone validation] · [Go head dispatch] · [Go log validation]

## Output and test seams

- **Process boundary.** `cli.run_as<T>(name, version, body)` needs only `std.sys.Env` and `std.sys.Stdio`, reads raw argv and samples configured environment fallbacks, and invokes the body only on a successful parse. `cli.try_parse_env_as<T>(name, version)` exposes the same parse as `fails { cli.Usage }` for custom routing. `cli.run<T>(body)` additionally needs `.Process` to derive the program name from the executable basename. The probe explicitly passed `"op"` so usage did not depend on the artifact name. [Process entry points]
- **Output.** `cli.report(move usage)` sends code-0 help/version/completions to stdout and usage errors to stderr. On `0.0.30`, informational output still returns `0` on a broken pipe and returns `1` silently on other stdout I/O errors; `0.0.27` used ordinary `write_out` and ignored the returned failure. Command results can use `std.sys.Stdio.write_out(bytes: [u8])` and `write_err_bytes(bytes: [u8])` (`fails { std.sys.IoError }`), or `eprintln(str)` (adds a newline and drops write errors). Application output is separate from the parser's diagnostic renderer. [Report implementation] · [Report in 0.0.27] · [Stdio service]
- **Terminal boundary.** The Go `log` selects plain output for `-plain`, redirected stdout, or a narrow terminal. Blood's `std.sys.Stdio.is_tty(1)` gives the stdout check. `std.sys.Tty.winsize(fd: std.os.Fd) -> std.sys.Winsize fails { std.sys.IoError }` supplies `.cols`; Blood's `bbat` uses `std.os.from_raw(1)` and returns the borrowed descriptor to its raw form with `std.os.into_raw(move fd)` without closing it. That example needs `std.sys.Tty` and `std.os.Libc`; the parser does not. A plain-output/width decision can take explicit values in a test. [Go log output] · [Stdio service] · [Tty service] · [bbat width example]
- **Interactive history.** Blood's `tui` package provides a terminal event loop, table widgets, key handling, and `tui.TestApp` for headless tests. Its example also shows delivering worker results to the UI through a channel and wake handle. QuackFS can reuse its existing `op_tui.py` harness against the new executable to verify selection, Head changes, and narrow-terminal fallback in a real PTY. These APIs were inspected at the pinned version; the isolated probe did not build a TUI. [Blood TUI guide] · [QuackFS PTY harness]
- **In-process tests.** Exercise `cli.parse` or `cli.parse_bytes` directly for the grammar. Wrap the actual entry or dispatch in `provide { std.sys.Env.Test, std.sys.Stdio.Capture }` to assert status and separate streams. Exact helpers: `Env.Test.push_arg(str)`, `push_arg_bytes([u8])`, `Stdio.Capture.stdout_text()?`, `stderr_text()?`, and `set_tty(bool)`. An injected storage callback or service layer can assert that help/invalid input doesn't open storage and that valid commands forward the requested values; Go already uses this seam. [Testing guide] · [Env test layer] · [Stdio capture layer] · [Upstream entry tests] · [Go validation tests]
- **Executable tests.** Launch the actual binary to cover argv handoff, stdout/stderr routing and exit status; `std.sys.command(program)` starts with separate capture, `std.sys.arg(mut cmd, arg)` adds one arg, and `std.sys.run_bytes(cmd, limit)` returns `.status`, `.stdout` and `.stderr` under `std.sys.Process`. Test redirected output separately from a terminal session. [Command builder] · [Process capture API]

For example, the isolated probe used this shape (the handlers were stubs):

```blood
namespace op

@derive(cli.Command)
@cli.Command(name: "op")
pub enum Command { Head(HeadAction) }

@derive(cli.Command)
pub enum HeadAction {
    Set {
        @cli.Command(alias: "-file", last_wins: true)
        file: str,
    },
    Clear {
        @cli.Command(alias: "-file")
        file: std.path.OsPath,
    },
}

pub fn main() -> u8 needs { std.sys.Env, std.sys.Stdio } {
    cli.run_as<Command>("op", "", |_cmd: Command| -> u8 { 0 })
}

test "nested help is written to stdout" {
    provide { std.sys.Env.Test, std.sys.Stdio.Capture } {
        std.sys.Env.Test.push_arg("head")
        std.sys.Env.Test.push_arg("set")
        std.sys.Env.Test.push_arg("--help")
        assert main() == 0
        assert std.sys.Stdio.Capture.stdout_text()?.contains("Usage: op head set")
        assert std.sys.Stdio.Capture.stderr_text()? == ""
    }
}
```

## Isolated verification

On macOS arm64, a scratch workspace outside QuackFS built and ran `quackfs.main`, `quackfs.tools.main` and `op.main` on 0.0.30. Omitted-entry builds and runs selected each member's own default from inside that member and failed at the workspace-only root, even with `Workspace.default` set. `blood run op.main -- …` passed the args to the executable. Two Blood tests passed (nested parse plus help capture, and raw `0xff` passed through to `OsPath` via `Env.Test`). Direct execution confirmed the alias/equals, hyphen-looking value, help status and raw argv differences above; Bash, Zsh and Fish scripts were emitted, and Bash/Zsh passed their shells' syntax checks. On 0.0.27, the same scratch CLI and mount stub built, both tests passed, and direct runs reproduced the single-dash equals and next-token behavior. No QuackFS build or test was run.

[PR #90]: https://github.com/vinimdocarmo/quackfs/pull/90
[workspace manifest]: https://github.com/vinimdocarmo/quackfs/blob/9479da3122705161b4dc4648707c0c9246685c23/blood/workspace.blood#L1-L9
[Mount manifest]: https://github.com/vinimdocarmo/quackfs/blob/9479da3122705161b4dc4648707c0c9246685c23/blood/apps/quackfs/package.blood#L1-L13
[Makefile]: https://github.com/vinimdocarmo/quackfs/blob/9479da3122705161b4dc4648707c0c9246685c23/Makefile#L136-L145
[Go dispatch]: https://github.com/vinimdocarmo/quackfs/blob/9479da3122705161b4dc4648707c0c9246685c23/cmd/op/main.go#L53-L120
[Go flag validation]: https://github.com/vinimdocarmo/quackfs/blob/9479da3122705161b4dc4648707c0c9246685c23/cmd/op/main.go#L134-L205
[Go clone validation]: https://github.com/vinimdocarmo/quackfs/blob/9479da3122705161b4dc4648707c0c9246685c23/cmd/op/main.go#L207-L255
[Go head dispatch]: https://github.com/vinimdocarmo/quackfs/blob/9479da3122705161b4dc4648707c0c9246685c23/cmd/op/main.go#L269-L378
[Go log validation]: https://github.com/vinimdocarmo/quackfs/blob/9479da3122705161b4dc4648707c0c9246685c23/cmd/op/main.go#L401-L435
[Go log output]: https://github.com/vinimdocarmo/quackfs/blob/9479da3122705161b4dc4648707c0c9246685c23/cmd/op/main.go#L397-L398
[Go validation tests]: https://github.com/vinimdocarmo/quackfs/blob/9479da3122705161b4dc4648707c0c9246685c23/cmd/op/main_test.go#L90-L155
[Go flag-like filenames test]: https://github.com/vinimdocarmo/quackfs/blob/9479da3122705161b4dc4648707c0c9246685c23/cmd/op/main_test.go#L558-L593
[Blood 0.0.30]: https://github.com/anomalyco/blood/tree/c28f09053cb2fdabfd3bd6ee6aa8222ad3614309
[Blood 0.0.27]: https://github.com/anomalyco/blood/tree/635fdfc3b31d20361847ba01d5da6d3fd8193937
[Report in 0.0.27]: https://github.com/anomalyco/blood/blob/635fdfc3b31d20361847ba01d5da6d3fd8193937/std/cli/parse.blood#L172-L190
[Build/run flags]: https://github.com/anomalyco/blood/blob/c28f09053cb2fdabfd3bd6ee6aa8222ad3614309/compiler/drive/cli_parse.blood#L90-L100
[Entry resolution]: https://github.com/anomalyco/blood/blob/c28f09053cb2fdabfd3bd6ee6aa8222ad3614309/compiler/drive/cli/resolve.blood#L1434-L1508
[Packages guide]: https://github.com/anomalyco/blood/blob/c28f09053cb2fdabfd3bd6ee6aa8222ad3614309/docs/guide/packages.md#L5-L44
[Effects guide]: https://github.com/anomalyco/blood/blob/c28f09053cb2fdabfd3bd6ee6aa8222ad3614309/docs/guide/effects.md#L74-L92
[Program-root rules]: https://github.com/anomalyco/blood/blob/c28f09053cb2fdabfd3bd6ee6aa8222ad3614309/compiler/drive_core/workspace/authority.blood#L464-L499
[Secondary-main test]: https://github.com/anomalyco/blood/blob/c28f09053cb2fdabfd3bd6ee6aa8222ad3614309/compiler/drive/build_tests.blood#L193-L241
[Command derive]: https://github.com/anomalyco/blood/blob/c28f09053cb2fdabfd3bd6ee6aa8222ad3614309/std/cli/lib.blood#L1-L25
[Derive attributes]: https://github.com/anomalyco/blood/blob/c28f09053cb2fdabfd3bd6ee6aa8222ad3614309/std/cli/lib.blood#L252-L285
[Value types]: https://github.com/anomalyco/blood/blob/c28f09053cb2fdabfd3bd6ee6aa8222ad3614309/std/cli/lib.blood#L518-L588
[Nested derive test]: https://github.com/anomalyco/blood/blob/c28f09053cb2fdabfd3bd6ee6aa8222ad3614309/std/cli/derive_tests.blood#L2179-L2237
[Spec builders]: https://github.com/anomalyco/blood/blob/c28f09053cb2fdabfd3bd6ee6aa8222ad3614309/std/cli/spec.blood#L173-L295
[Option scopes]: https://github.com/anomalyco/blood/blob/c28f09053cb2fdabfd3bd6ee6aa8222ad3614309/std/cli/spec.blood#L351-L394
[OS argv]: https://github.com/anomalyco/blood/blob/c28f09053cb2fdabfd3bd6ee6aa8222ad3614309/std/os.blood#L536-L591
[Parser entry points]: https://github.com/anomalyco/blood/blob/c28f09053cb2fdabfd3bd6ee6aa8222ad3614309/std/cli/parse.blood#L16-L55
[Raw argv test]: https://github.com/anomalyco/blood/blob/c28f09053cb2fdabfd3bd6ee6aa8222ad3614309/std/cli/cli_tests.blood#L3490-L3543
[Flag tests]: https://github.com/anomalyco/blood/blob/c28f09053cb2fdabfd3bd6ee6aa8222ad3614309/std/cli/cli_tests.blood#L741-L777
[Repeat test]: https://github.com/anomalyco/blood/blob/c28f09053cb2fdabfd3bd6ee6aa8222ad3614309/std/cli/cli_tests.blood#L860-L885
[Scanner]: https://github.com/anomalyco/blood/blob/c28f09053cb2fdabfd3bd6ee6aa8222ad3614309/std/cli/scan.blood#L470-L552
[Exact alias scanner]: https://github.com/anomalyco/blood/blob/c28f09053cb2fdabfd3bd6ee6aa8222ad3614309/std/cli/scan.blood#L270-L316
[Scanner step]: https://github.com/anomalyco/blood/blob/c28f09053cb2fdabfd3bd6ee6aa8222ad3614309/std/cli/scan.blood#L1236-L1267
[Help renderer]: https://github.com/anomalyco/blood/blob/c28f09053cb2fdabfd3bd6ee6aa8222ad3614309/std/cli/help.blood#L511-L555
[Structured outcomes]: https://github.com/anomalyco/blood/blob/c28f09053cb2fdabfd3bd6ee6aa8222ad3614309/std/cli/lib.blood#L199-L268
[Error rendering]: https://github.com/anomalyco/blood/blob/c28f09053cb2fdabfd3bd6ee6aa8222ad3614309/std/cli/error.blood#L565-L590
[Completion API]: https://github.com/anomalyco/blood/blob/c28f09053cb2fdabfd3bd6ee6aa8222ad3614309/std/cli/complete.blood#L483-L492
[Completion parsing]: https://github.com/anomalyco/blood/blob/c28f09053cb2fdabfd3bd6ee6aa8222ad3614309/std/cli/hits.blood#L636-L651
[Nested shell tests]: https://github.com/anomalyco/blood/blob/c28f09053cb2fdabfd3bd6ee6aa8222ad3614309/std/cli/complete_tests.blood#L716-L767
[Process entry points]: https://github.com/anomalyco/blood/blob/c28f09053cb2fdabfd3bd6ee6aa8222ad3614309/std/cli/parse.blood#L72-L128
[Report implementation]: https://github.com/anomalyco/blood/blob/c28f09053cb2fdabfd3bd6ee6aa8222ad3614309/std/cli/parse.blood#L172-L202
[Stdio service]: https://github.com/anomalyco/blood/blob/c28f09053cb2fdabfd3bd6ee6aa8222ad3614309/std/sys/host.blood#L167-L191
[Tty service]: https://github.com/anomalyco/blood/blob/c28f09053cb2fdabfd3bd6ee6aa8222ad3614309/std/sys/host.blood#L701-L728
[bbat width example]: https://github.com/anomalyco/blood/blob/c28f09053cb2fdabfd3bd6ee6aa8222ad3614309/apps/bbat/io_pager.blood#L750-L765
[Blood TUI guide]: https://github.com/anomalyco/blood/blob/c28f09053cb2fdabfd3bd6ee6aa8222ad3614309/pkg/tui/README.md
[QuackFS PTY harness]: https://github.com/vinimdocarmo/quackfs/blob/9479da3122705161b4dc4648707c0c9246685c23/.agents/skills/verify-quackfs/scripts/op_tui.py
[Testing guide]: https://github.com/anomalyco/blood/blob/c28f09053cb2fdabfd3bd6ee6aa8222ad3614309/docs/guide/testing.md#L21-L41
[Env test layer]: https://github.com/anomalyco/blood/blob/c28f09053cb2fdabfd3bd6ee6aa8222ad3614309/std/test/layers.blood#L625-L656
[Stdio capture layer]: https://github.com/anomalyco/blood/blob/c28f09053cb2fdabfd3bd6ee6aa8222ad3614309/std/test/layers.blood#L339-L367
[Upstream entry tests]: https://github.com/anomalyco/blood/blob/c28f09053cb2fdabfd3bd6ee6aa8222ad3614309/std/cli/cli_tests.blood#L2033-L2089
[Command builder]: https://github.com/anomalyco/blood/blob/c28f09053cb2fdabfd3bd6ee6aa8222ad3614309/std/sys.blood#L288-L332
[Process capture API]: https://github.com/anomalyco/blood/blob/c28f09053cb2fdabfd3bd6ee6aa8222ad3614309/std/sys/process/spawn.blood#L48-L84
