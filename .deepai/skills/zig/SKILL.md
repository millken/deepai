---
name: zig
description: "Use when writing, reviewing, refactoring, debugging, or porting Zig code, build.zig, or C interop. Corrects stale pre-0.15/0.16/0.17 training-data patterns (std.process.Init, std.Io, buffered Writer.flush, unmanaged ArrayList, SafeAllocator, @splat, @backingInt, SoA @typeInfo, pure build.zig) for Zig 0.17.x and enforces targeted fmt/build/test verification."
---

# Zig 0.17.x Best Practices

Targets **Zig 0.17.x** (stable 0.17.1; [0.17.0 Release Notes](https://ziglang.org/download/0.17.0/release-notes.html)). Core Zig fundamentals (slices, optionals, error unions, `defer`/`errdefer`, comptime basics) are assumed knowledge. This skill corrects stale pre-0.15, 0.16, and 0.17 habits from training data that fail to compile or silently misbehave today.

## Inspect Repo Target & Local Toolchain First

Check `build.zig.zon` (`minimum_zig_version`) and local `zig version` before assuming version-specific APIs—if a repo pins `0.16.x`, match that version's stdlib rather than forcing 0.17 breaking syntax. Because `std` evolves faster than training data, locate the compiler and inspect `.std_dir` directly before guessing stdlib signatures (handling non-login shells where `/opt/homebrew/bin` may not be in `PATH`):

```bash
ZIG="$(command -v zig || ls /opt/homebrew/bin/zig /usr/local/bin/zig "$HOME/.zvm/bin/zig" 2>/dev/null | head -n1)"
"$ZIG" version && "$ZIG" env
```

Read files under `.std_dir` for exact signatures and option structs, or `<lib_dir>/../doc/langref.html` for language rules.

## 1. Entrypoint, `std.Io`, and Buffered I/O (0.15–0.17)

- **`main` signature**: Standard applications use `pub fn main(init: std.process.Init) !void`, accessing `init.io` (`std.Io`), `init.gpa` (`Allocator`), `init.arena`, and `init.minimal.args`.
- **Explicit `std.Io` for all blocking calls**: Ambient blocking APIs (`std.fs.cwd()`, `std.time.timestamp()`, `std.Thread.Mutex`) are gone. Filesystem (`std.Io.Dir`, `std.Io.File`; options `std.Io.Dir.OpenFileOptions` / `CreateFileOptions`), networking (`std.Io.net`, `std.Io.net.HostName.fromUri`), clocks (`std.Io.Clock`), and waiting sync primitives (`std.Io.Mutex`, `RwLock`, `Condition`, `Semaphore`) all take `io: std.Io` (`try mutex.lock(io); defer mutex.unlock(io);`). Prefer structured concurrency via `io.async`, `io.concurrent`, and `std.Io.Group` over `std.Thread.spawn`.
- **Buffered `std.Io.Writer` / `Reader`**: `std.io.getStdOut().writer()` and `anytype` writers are gone. Supply a caller-owned buffer, obtain `&file_writer.interface` (`*std.Io.Writer`), and **always call `try out.flush()`** before returning or buffered output is lost.
- **Custom formatting**: Define `pub fn format(self: T, writer: *std.Io.Writer) std.Io.Writer.Error!void` and invoke it with `{f}` (`{}` no longer calls custom `format`). Format enum tags and error names with `{t}`.

```zig
const std = @import("std");

pub fn main(init: std.process.Init) !void {
    const io = init.io;
    const gpa = init.gpa;

    var buf: [2048]u8 = undefined;
    var stdout = std.Io.File.stdout().writerStreaming(io, &buf);
    const out = &stdout.interface;

    const msg = try gpa.print("mode={t}\n", .{@import("builtin").optimize});
    defer gpa.free(msg);

    try out.writeAll(msg);
    try out.flush(); // mandatory: buffered writer does not auto-flush
}
```

## 2. Memory, Containers, and Formatting

- **Allocators in tests vs binaries**: Use `std.testing.allocator` inside `test` blocks (fails tests automatically on leaks). In binaries or custom harnesses, use thread-safe `std.heap.SafeAllocator` instead of deprecated `DebugAllocator`: `var safe: std.heap.SafeAllocator = .init(std.heap.page_allocator, .{});` (`safe.deinit()` returns a `usize` leak count, not `.ok`/`.leak`).
- **Stack-first allocation**: `StackFallbackAllocator(N)` / `stackFallback` is gone. Pass an explicit buffer slice to `std.heap.BufferFirstAllocator.init(&stack_buf, fallback_gpa)`.
- **Formatting & duplication**:
  - `std.fmt.allocPrint(gpa, ...)` -> `gpa.print(...)` (null-terminated: `gpa.printSentinel(..., 0)`).
  - `std.fmt.bufPrint(&buf, ...)` -> `std.mem.print(&buf, ...)` (null-terminated: `std.mem.printSentinel(&buf, ..., 0)`).
  - `gpa.dupeZ(u8, s)` -> `gpa.dupeSentinel(u8, s, 0)`.
- **Unmanaged containers by default**: `std.ArrayList(T).init(gpa)` is gone. Initialize with `.empty` (or `.initCapacity(gpa, n)` / `.initBuffer(&buf)`) and pass `gpa` per call (`try list.append(gpa, x);`, `defer list.deinit(gpa);`). Same pattern applies to `AutoHashMapUnmanaged` and `StringHashMapUnmanaged`.
- **Container, bit set, ZON, and slice updates**:
  - `list.getLast()` / `list.getLastOrNull()` -> `list.last().?` / `list.last()` (plus `list.lastPtr()` returning `?*T`).
  - `DoublyLinkedList.pop()` -> `popLast()`; `ArrayHashMap.setKey` no longer takes an allocator.
  - Bit sets (`std.bit_set.Integer`, `Array`, `Static`, `Dynamic`) and `std.EnumSet`: `.initEmpty()` / `.initFull()` are gone; assign `.empty` or `.full` with an explicit type (`var seen: std.bit_set.Static(64) = .empty;`).
  - `std.zon.parse.fromSlice(T, .{ .gpa = gpa, .arena = arena, .source = src, .diagnostics = &diag })` (and `updateFromSlice` for partial overrides).
  - `std.mem.indexOf*` -> `std.mem.find*`; `std.ascii.indexOfIgnoreCase*` -> `std.ascii.findIgnoreCase*`; `std.mem.writePackedInt(..., .native)` replaces `writePackedIntNative`.
  - **Silent semantic footgun**: `std.mem.containsAtLeastScalar(T, slice, needle, count)` swapped its last two arguments in 0.17 (was `count, needle` in 0.16). Old integer calls still compile without warning and return wrong booleans; audit manually.

## 3. Language and SoA Type Reflection (0.17)

- **Array repetition `**` removed**: `[1]u8{0} ** N` and `"-" ** 12` fail to parse (`**` lexes as two `*` tokens). Use `const buf: [N]u8 = @splat(0);` (`++` concatenation still works).
- **Enum / bitpack conversions**: `@intFromEnum` and `@enumFromInt` are deprecated (`zig fmt` rewrites them). Use `@backingInt(val)` and `@fromBackingInt(raw)` (destination type inferred; safety-checked). Works on enums, explicit-backed `packed struct`/`union`, and active tagged unions. Empty enums require `enum(noreturn) {}`. Query backing int via `std.meta.BackingInt(T)`.
- **`@bitCast` is logical-bits only (silent array/vector trap)**: Forbidden on `extern struct` and `extern union` (reinterpret `extern` memory via `@as(*align(1) const Dest, @ptrCast(&val)).*` or an `extern union`). **Audit hazard**: on arrays and `@Vector`, `@bitCast` now operates on logical bit representations rather than raw memory bytes and compiles without error—use `std.mem.asBytes` / `std.mem.bytesAsValue` / `bytesAsSlice` when wire/byte layout matters.
- **New builtins & coercions**: `@divCeil(a, b)` rounds toward positive infinity (use `std.math.divCeil` when zero/overflow errors are needed). Comptime-length slices dereference directly (`const arr: [3]u16 = slice.*;` or `const ptr: *const [3]u16 = slice;`).
- **Visibility & syntax removals**:
  - `@hasDecl(T, "name")` returns `true` **only** for `pub` declarations, even within the same file.
  - `void{}` -> `{}`; `i0` -> `u0`.
  - `errdefer |err|` is removed -> handle via `catch |err| { ... return err; }` at the call site or wrap in a helper function.
- **`std.lang` & `@import("builtin")`**:
  - `std.builtin` is renamed to `std.lang`; `OptimizeMode` is now `std.lang.Optimize` with lowercase tags (`.debug`, `.safe`, `.fast`, `.small`), read via `@import("builtin").optimize` and `std.lang.Optimize.runtimeSafety(mode)`.
  - `@import("builtin").os` / `.cpu` / `.abi` / `.object_format` moved under `@import("builtin").target` (`.os`, `.cpu`, `.abi`, `.ofmt`).
- **SoA `@typeInfo` & reification** (`std.meta.fields`, `std.meta.Int`, `std.meta.Tuple` are gone; use `@typeInfo`, `@Int`, `@Tuple`):

| Kind | 0.16.x | 0.17.x Parallel Slices |
|---|---|---|
| `struct` / `union` | `.fields[i].name`, `.type` | `.field_names[i]`, `.field_types[i]`, `.field_attrs[i]` (`attrs.defaultValue(F)`) |
| `enum` | `.fields[i].name`, `.value`, `.is_exhaustive` | `.field_names[i]`, `.field_values[i]`, `.mode == .exhaustive` |
| Declarations / `fn` | `.decls[i].name` / `.params[i].type` | `.decl_names[i]` / `.param_types[i]` |
| `pointer` / `error_set` | `.is_const`, `.alignment` / `.error_set.?[i].name` | `.attrs.@"const"`, `.attrs.@"align"` / `.error_set.error_names.?[i]` |

Reification builtins match SoA: `@Struct(layout, BackingInt, names, types, attrs)` (5 args, use `&@splat(.{})` for default `attrs`), `@Union(layout, tag_type, names, types, attrs)` (5 args), `@Enum(tag_type, mode, names, values)` (4 args).

## 4. Build System (`build.zig`) and C Interop

- **Module-centric build graph**: Pass `.root_module = b.createModule(.{ .root_source_file = b.path("src/main.zig"), .target = target, .optimize = optimize })` to `b.addExecutable` / `b.addTest`. Set `.link_libc = true`, `addIncludePath`, `addCSourceFile`, and `linkSystemLibrary` on `std.Build.Module` (`exe.linkLibC()` is gone). Pass `.{ .use_pkg_config = .no }` for platform libs without `.pc` files (e.g. Windows `bcrypt`, `ws2_32`).
- **Configurer/Maker cache purity**:
  - Forward `zig build run -- ...` args via `run_cmd.addPassthruArgs()` (`b.args` is gone).
  - Use `b.findProgramLazy(...)` instead of `b.findProgram(...)` so `PATH` lookups do not poison the configure cache; track configure-time file reads with `b.dependOnFileContents` / `b.dependOnDirectoryContents`.
  - Use `b.root` (`b.build_root` / `b.install_prefix` are gone), `b.pathList(&.{ "src", "build.zig" })` for `b.addFmt`, `*2` run-arg helpers (`addOutputFileArg2`, `addDirectoryArg2`), and `try b.dependencyLazy("dep", .{})` in `!void` `build`. `--zig-lib=<path>` replaces `--zig-lib-dir`.
  - Custom `Step` `makeFn` in `build.zig` is removed: build a small Zig executable (`b.addExecutable` + `b.addRunArtifact`).
- **C interop without `@cImport`**: `@cImport`, `@cInclude`, and `@cDefine` are removed. Prefer the official external package (`zig fetch --save git+https://codeberg.org/ziglang/translate-c#zig-0.17.x`) or `b.addTranslateC` for zero-dependency builds, and convert `[*c]T` to typed pointers/slices (`std.mem.span`) at the FFI boundary:

```zig
const Translator = @import("translate_c").Translator;

const tc: Translator = .init(b.dependency("translate_c", .{}), .{
    .c_source_file = b.path("src/c.h"),
    .target = target,
    .optimize = optimize,
});
// Expose via `.imports = &.{.{ .name = "c", .module = tc.mod }}` on root_module,
// and also call `root_module.linkSystemLibrary(...)` or `addCSourceFile(...)` to link symbols.
```

## 5. Non-Obvious 0.17 Compiler Errors

| Compiler Error | Root Cause & Fix |
|---|---|
| `binary operator '*' has whitespace on one side, but not the other` | Removed `**` operator -> use `const x: [N]T = @splat(val);` |
| `expected block or expression, found '\|'` after `errdefer` | Removed `errdefer \|err\|` -> `catch \|err\| { ... return err; }` |
| `no field named 'Debug' in enum 'lang.Optimize'` | Lowercase tags -> compare with `.debug`, `.safe`, `.fast`, `.small` |
| `struct 'bit_set.Integer(64)' has no member named 'initEmpty'` | BitSet init removed -> assign `.empty` or `.full` with explicit type |
| `no field named 'id' in struct 'Build.Step.StepOptions'` | Custom `makeFn` removed -> build helper tool via `addRunArtifact` |

## 6. Verification Loop (Skip in Read-Only Review)

After editing Zig or `build.zig` files (when porting, run `zig fmt <changed_files>` first to auto-upgrade `@intFromEnum`/`@enumFromInt`), run targeted checks in order and stop at the first failure:

```bash
zig fmt --check <changed_files>
zig build                              # or module-specific step in large repos
zig build test --summary all           # prefer module-scoped test step when available
```

For standalone files without `build.zig`, run `zig test path/to/file.zig`. Fix memory leaks, data races, and alignment faults at the root rather than weakening tests or disabling runtime safety.
