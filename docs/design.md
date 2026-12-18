# funkoverage — Design

Function-level binary code coverage via native eBPF (`uprobe_multi`). This document explains the architecture, data flow, and key invariants.

## What problem it solves

Given an ELF binary, **which of its functions actually got called** during a test run? Useful for:

- Measuring coverage of functional/integration tests against pre-built binaries
- Identifying dead code in shipped releases
- Understanding which library code paths a black-box program exercises

Constraints we accept:
- No source code required
- No recompilation, no debugger, no `LD_PRELOAD`
- Works on stripped binaries (with separate debug info installed)
- Acceptable overhead for first-call-only coverage (atomic CAS dedup in kernel)

## Two binaries

```
┌─────────────────┐         ┌──────────────────┐
│   funkoverage   │  CLI    │ funkoverage-shim │  installed in place
│   (cmd/)        │         │ (cmd/shim_binary)│  of the target binary
└────────┬────────┘         └────────┬─────────┘
         │ install/uninstall          │ runs when target is invoked
         │ enumerate / report         │ attaches uprobes,
         │ trace                      │ writes _called.log
         │                            │
         ▼                            ▼
   /var/coverage/bin/<name>     /var/coverage/data/
   <name>.funcs.json            *_called.log
   <name>.filter.json           *_functions.log
   <name>.shimbin.json
```

Both are `package main`; shared helpers live in `internal/funkutil/`.

## Lifecycle

### Install (`funkoverage install /usr/bin/foo`)

```
                         ┌─────────────────┐
   /usr/bin/foo  ────────┤ funkoverage CLI │
                         └────────┬────────┘
                                  │
        ┌─────────────────────────┼─────────────────────────────┐
        ▼                         ▼                             ▼
   1. Move foo to          2. Enumerate functions        3. Copy shim binary
      /var/coverage/bin/      via DWARF/symtab              to /usr/bin/foo
      foo                     write sidecars                setcap CAP_BPF...
                              foo.funcs.json
                              foo.filter.json
```

Steps:

1. **Stat & validate** — must be ELF, must have debug info (embedded or external `.build-id`/`.dwz`)
2. **Move** real binary to `$SAFE_BIN_DIR/foo` (default `/var/coverage/bin/`) untouched
3. **Enumerate functions**:
   - Try external `.debug` symtab first (for stripped binaries/libraries)
   - Fall back to the runtime binary's `.symtab`/`.dynsym`
   - Last resort: DWARF traversal
   - Partition into symbols resolvable in the mapped file (`Names`) and debug-only symbols resolved to file offsets (`Offsets`, guarded by build-id)
4. **Write sidecars** beside the safe binary:
   - `foo.funcs.json` — `{image_path: {build_id, names, offsets}}` for the shim to attach
   - `foo.filter.json` — `--include`/`--exclude` patterns, re-applied to dlopen'd libraries (only when a filter is set)
   - `foo.shimbin.json` — stable shim path (written after the shim copy)
5. **Write functions log** — `$LOG_DIR/foo_<ts>_functions.log` with demangled names (for the report)
6. **Copy shim** to `/usr/bin/foo` with original permissions
7. **`setcap cap_bpf,cap_perfmon,cap_dac_read_search+ep`** on the new shim copy

### Run (transparent — user invokes `foo`)

```
  user/systemd runs `foo arg1`
         │
         ▼
  /usr/bin/foo  ◄── this is now the shim, pid P
         │
         ├── locate real binary at /var/coverage/bin/foo
         │
         ├── fork the *stable* funkoverage-shim binary (per foo.shimbin.json,
         │   NOT os.Executable() — that would resolve to /usr/bin/foo itself,
         │   and the helper holding it open as its own running text would
         │   make a later `funkoverage uninstall foo` fail with ETXTBSY)
         │   as a short-lived intermediate (paused on a pipe, fd 3),
         │   passing a pidfd the shim opened on itself as fd 4
         │   ├── set FUNKOVERAGE_INTERMEDIATE=1, FUNKOVERAGE_TARGET_PID=P,
         │   │   FUNKOVERAGE_REAL_BIN=/var/coverage/bin/foo
         │   └── the intermediate forks the real helper (FUNKOVERAGE_HELPER=1)
         │       and exits at once; we Wait() the intermediate before exec.
         │       The helper is therefore a grandchild: on the intermediate's
         │       exit it is reparented to init/systemd, not to P, so it is
         │       not a child of P unless P is itself a subreaper, e.g. PID 1
         │       in a container (issue #167 — a daemon that waitpid()s
         │       unknown children would otherwise reap it and mis-handle an
         │       unknown PID)
         │
         │   [in the helper, a separate, reparented process:]
         │   ├── wait on the pidfd the shim opened on itself before the
         │   │   exec (passed down fd 4). A pidfd refers to the process,
         │   │   survives P's exec(), cannot be fooled by PID reuse, and is
         │   │   readable only when P really dies (PR_SET_PDEATHSIG is
         │   │   unusable here: it is tied to the parent thread, which
         │   │   exec() destroys)
         │   ├── read foo.funcs.json (mangled names per image) — via
         │   │   FUNKOVERAGE_REAL_BIN, since the helper isn't running from
         │   │   /usr/bin/foo and can't derive this from os.Executable()
         │   ├── load embedded BPF program (arch-specific, build-tag
         │   │   selected), for each image: link.UprobeMulti(symbols,
         │   │   cookies, PID=P) (one syscall per image, all symbols at
         │   │   once; scoped to P so no other process traps, issue #163;
         │   │   the main image, mapped only by shimmed instances, is
         │   │   attached system-wide so forked children are covered
         │   │   from their first instruction)
         │   ├── attach sched_process_fork tracepoint
         │   ├── seed `watched` map with P's TGID
         │   ├── start ringbuf reader goroutine
         │   ├── start child poller: every 25ms, give each new forked
         │   │   process in `watched` its own PID-scoped library links
         │   └── write "OK" to the pipe
         │
         ├── read "OK" from the pipe (blocks until the helper is attached)
         │
         └── syscall.Exec(real binary) — IN THIS PROCESS, replacing it;
             pid stays P throughout. Supervisors that check process
             identity (systemd's LISTEN_PID/NotifyAccess=main, pg_ctl's
             postmaster.pid pid field, ...) see the real daemon running
             exactly where they expect (issue #152) — no signal-forwarding
             or sd_notify-relay layer is needed, because there's no longer
             a separate tracked-vs-actual pid to bridge.
                            │
                            ▼
             kernel fires uprobes → ringbuf → helper's reader →
             demangle → write to $LOG_DIR/foo_<ts>_called.log
                            │
                            ▼
             P (the real daemon) exits → helper's pidfd becomes readable →
             tracer.Stop() (detach links, drain, close log)
```

### Report (`funkoverage report /var/coverage/data /tmp/report --formats html,xml,txt`)

```
  $LOG_DIR/*_functions.log  ┐
                            ├──► analyzeLogs ──► CoverageData per image
  $LOG_DIR/*_called.log     ┘                    {Total, Called}
                                                       │
                                            ┌──────────┼──────────┐
                                            ▼          ▼          ▼
                                          HTML        XML        TXT
                                       (one file    (xunit)   (stdout)
                                        per image
                                        + aggregate)
```

### Uninstall (`funkoverage uninstall /usr/bin/foo`)

Reverses install: move `/var/coverage/bin/foo` back to `/usr/bin/foo`, delete sidecars.

## eBPF program

`cmd/shim_binary/bpf/tracer.bpf.c` (GPL-2.0-only) — three pieces:

```
┌────────────────────────────────────────────────────────────────┐
│  uprobe.multi/probe                                            │
│  ─────────────────                                             │
│  on every traced function entry:                               │
│    tgid = pid_tgid >> 32                                       │
│    if !watched[tgid]: return  ← scope to our process tree      │
│    idx = (u32) bpf_get_attach_cookie(ctx)  ← global func index │
│    if CAS(seen[idx], 0, 1) != 0: return  ← already reported    │
│    ringbuf_submit({idx})                                       │
└────────────────────────────────────────────────────────────────┘

┌────────────────────────────────────────────────────────────────┐
│  tp/sched/sched_process_fork                                   │
│  ───────────────────────────                                   │
│  if watched[parent]: watched[child] = 1                        │
│  → tracing follows fork() across process tree; the child poller│
│    then attaches the child's own PID-scoped library uprobes    │
└────────────────────────────────────────────────────────────────┘

┌────────────────────────────────────────────────────────────────┐
│  uretprobe/dlopen                                              │
│  ─────────────────                                             │
│  on dlopen return:                                             │
│    tgid = pid_tgid >> 32                                       │
│    if !watched[tgid]: return                                   │
│    if return_register == NULL: return  ← skip failed loads     │
│    ringbuf_submit({0xFFFFFFFF})  ← reserved JIT token          │
└────────────────────────────────────────────────────────────────┘

Maps:
  watched     HASH (4096 entries)        u32 tgid → u8
  seen        ARRAY (resized to N funcs) u32 idx  → u64 atomic flag
  events      RINGBUF (256 KB)           {u32 func_idx}
```

### Key design decisions

| Decision | Why |
|---|---|
| Cookie = sequential global index | O(1) array dedup vs O(log N) hash; reproducible across runs |
| u64 for `seen` (not bitmap) | BPF default `-mcpu=v1` only has 64-bit atomic CAS; 8x cost is trivial |
| First-call-only events | Bandwidth bounded by total func count, not call frequency |
| CO-RE (`vmlinux.h` + BTF reloc) | BPF `.o` portable across kernels ≥6.6 — no rebuild on kernel update |
| No `sched_process_exit` cleanup | execve's `de_thread()` fires exit with TGID, would prematurely evict |
| Drain delay on Stop | Ringbuf reader.Read() blocks; close before drain loses events |

## Data formats

### Sidecar files (next to the real binary in `$SAFE_BIN_DIR/`)

- `<name>.funcs.json` — `{"image_path": {"build_id": "…", "names": ["mangled_name", ...], "offsets": [{"n": "mangled_name", "o": file_offset}, ...]}, ...}`; the pre-0.8.4 form, a bare array of names per image, is still read.
- `<name>.filter.json` — `{"Include": "re", "Exclude": "re"}`, absent when no filter was given.
- `<name>.shimbin.json` — the stable `funkoverage-shim` binary path resolved at install time. The background helper (which no longer runs from `<name>`'s own path — see the process-identity section above) reads this instead of `os.Executable()` to know which binary to re-exec itself from.

Mangled names are mandatory: BPF uprobe attach resolves names against the ELF symbol table directly. Demangling happens **only at output time** (writes to `_called.log`, `_functions.log`, and stdout).

### Drain lock (`$LOG_DIR/.drain.lock`)

An advisory flock, not a sidecar of any one binary. The background helper holds a shared lock on it only while flushing its log after the traced process exits (not for the tracer's whole lifetime — a still-running daemon must never block this). `funkoverage report` waits (bounded, best-effort) to acquire it exclusively before reading any logs, so a `report` run immediately after a short-lived traced tool exits doesn't race the helper's now-asynchronous shutdown and undercount coverage.

### Log files (in `$LOG_DIR/`)

Format: space-separated, one record per line. Filenames carry a timestamp + nanosecond suffix to avoid collisions across runs.

```
foo_20260513-143022_1715610622123456789_functions.log
  FUNC /usr/bin/foo str_length(std::string const&)
  FUNC /usr/bin/foo math_add(int, int)
  ...

foo_20260513-143022_1715610622987654321_called.log
  CALLED /usr/bin/foo str_length(std::string const&)
  CALLED /usr/lib64/libssl.so.3 SSL_connect
  ...
```

The functions log is written at **install time** (one record per discovered function). The called log is written at **runtime** by the shim's ringbuf reader (one record per first-observed call).

## Function enumeration

`cmd/enumerate.go` discovers traceable functions per image:

```
┌────────────────┐
│ enumerateOne() │
└───────┬────────┘
        │
        ▼
   1. .symtab? ──── yes ──► return functions
        │
        no (or empty)
        │
        ▼
   2. external .debug found?
       │       │
       │       ▼
       │   .symtab in .debug? ──── yes ──► return functions
       │       │
       no      no
       │       │
       └───────┴──► 3. DWARF (last resort)
```

Filters applied to every candidate:
1. **Blacklist**: `main`, `_init`, `_start`, `.plt*`
2. **Suffix**: `@plt`, `@plt.got`
3. **Prefix**: `__` (compiler/runtime internals)
4. **`--include`/`--exclude`** regex (against demangled name)

Library discovery: `ldd` output, minus glibc/runtime libs (libc, libm, libpthread, ...) and vDSO. The `--no-libs` flag skips library tracing entirely. An image with neither an external debug file nor any embedded debuginfo of its own (no non-empty `.debug_*`/`.zdebug_*` section, no `.symtab`) is enumerated from its `.dynsym` only, with a warning on stderr and `DEBUGINFO_MISSING` in the functions log → report note; a `.gnu_debuglink` file whose build-id differs from the image's is ignored the same way, as `DEBUGINFO_MISMATCH`. `install --strict` fails instead of either, for the main image only; `--strict=all` extends that to every traced library. Bare `--strict` is `--strict=main`, and it expects callers to pass only binaries that must have debuginfo — thin wrappers without a debuginfo package will fail it, by design. Libraries count only with `--strict=all`: under `--strict`, a stripped dependency without its `-debuginfo` still warns on stderr and still gets its `DEBUGINFO_MISSING`/`DEBUGINFO_MISMATCH` line in the functions log (and so its report note), it just does not abort the install. `--no-libs` is no way around a failing main image: it stops tracing libraries altogether, and on its own it already refuses a main binary without debuginfo.

## Concurrency model in the shim

```
┌─────────────────────────────────────────────────────┐
│  background helper process (reparented to init)     │
│                                                     │
│  main goroutine:                                    │
│    attach probes, start reader, signal ready,       │
│    waitForTargetExit (poll the inherited pidfd;     │
│    returns when the target dies)                    │
│                                                     │
│  reader goroutine (started by Tracer.Start):        │
│    loop:                                            │
│      record = reader.Read()  ← blocks on ringbuf    │
│      lookup func by index, demangle, write to log   │
│    exit on reader.Close() → ErrClosed               │
└─────────────────────────────────────────────────────┘
        │
        ├──► original shim process execs the real binary
        │    (same pid throughout) →
        │    kernel fires uprobes → ringbuf → helper's reader
        │
        └──► real daemon exits → the pidfd becomes readable →
             tracer.Stop():
             1. detach links (no new events)
             2. sleep 100ms (drain in-flight)
             3. close reader (reader goroutine exits)
             4. wg.Wait, close log, release objs
             (idempotent via sync.Once)
```

### Process identity, signal handling, and sd_notify (issues #143, #152)

Earlier versions forked a child to run the real daemon and kept the
original (supervisor-tracked) process alive as a relay: forwarding signals
to the child, and proxying `sd_notify` datagrams since systemd's default
`NotifyAccess=main` only trusts datagrams from the MainPID it's tracking —
which was the parent, not the child actually running the daemon. That fixed
sshd/tcpdump/apache/snapper (issue #143) but still broke rpcbind (systemd
socket activation checks `LISTEN_PID`, and on systemd ≥257 a pidfd-based
`LISTEN_PIDFDID` that can't be satisfied by a different process at all) and
postgres (`pg_ctl start -w` checks that the pid it forked matches the pid
postgres wrote to its own `postmaster.pid`) — both are supervisors checking
process identity in ways a forked child can never satisfy (issue #152).

The current design sidesteps the whole class of bug: the *original* shim
process — the one the supervisor exec'd and whose pid it's tracking —
`syscall.Exec`s into the real binary itself, in place. A background helper
(forked *before* that exec) owns the tracer and eBPF attachment instead, so
attaching to a pid still doesn't require running that pid's actual target
code inside the same process that hosts the Go runtime's ring-buffer
reader — exec would destroy that runtime, which is why a second process is
still unavoidable. What changed is *which* of the two processes keeps its
identity: now it's the one the supervisor already knows about.

Consequences:
- **No signal forwarding.** The supervisor's signals land on the real
  daemon directly (same pid) — there's nothing left to forward *to*.
- **No sd_notify relay.** The real daemon's `sd_notify()` calls go straight
  to the real `NOTIFY_SOCKET`, from the exact pid `NotifyAccess=main`
  expects.
- **No LISTEN_FDS/LISTEN_PID handling.** `syscall.Exec` in the same process
  preserves the fd table and pid exactly as systemd set them up — nothing
  to preserve or rewrite.
- **The helper is not a child of the real daemon.** It is forked by a
  short-lived intermediate (itself reaped by the shim before the exec), so
  it is reparented to init/systemd when that intermediate exits. This
  matters for daemons that reap *any* child with `waitpid(-1)` and assume
  it is theirs: a direct child helper that exits early made `vsftpd` reap
  an unknown PID and crash (issue #167). Caveat: a daemon that is itself a
  `PR_SET_CHILD_SUBREAPER` (PID 1 in a container, container inits, some
  service managers) will adopt the orphaned helper, so the guarantee holds
  only for ordinary daemons like vsftpd.
- **Target liveness is tracked with a pidfd, not `PR_SET_PDEATHSIG`.** A
  pidfd refers to the process itself: it survives the target's `exec()`,
  cannot be confused by PID reuse, and becomes readable exactly when the
  process dies. `PR_SET_PDEATHSIG` is tied to the parent *thread*, which
  `exec()` tears down even though the process keeps running, so it may fire
  when the forking thread is destroyed. Issue #167 treats that as the likely
  cause of the early helper exits, but does not prove it; the pidfd fixes
  the behaviour either way. With the helper reparented away from the target,
  `PR_SET_PDEATHSIG` could not be used regardless.

### JIT Dynamic Library Tracing (dlopen)

To support coverage for dynamic libraries loaded on-the-fly at runtime via `dlopen()` or `dlmopen()`, the shim implements an event-driven Just-In-Time (JIT) instrumentation mechanism:

1. **eBPF Hooking:** During tracer startup, the shim locates `libc.so.6` or `libdl.so.2` among the standard multiarch paths (`findLibcPath`), checking that the candidate actually exports `dlopen`. There is no `/proc/<pid>/maps` fallback: the lookup runs before the target execs the real binary, while it is still the static Go shim and maps no libc at all. The shim then attaches a `uretprobe` to the `dlopen` symbol, mapping it to the `trace_dlopen_return` eBPF handler.
2. **Detection:** When `dlopen` returns successfully (non-NULL handle), the eBPF program writes a special reserved token (`0xFFFFFFFF`) to the `events` ring buffer.
3. **Rescan & Enumerate:** The shim's userspace ringbuffer reader intercepts the `0xFFFFFFFF` event, triggers `handleDynamicLoad()`, and rescans `/proc/<child_pid>/maps` to identify newly mapped executable files (`PROT_EXEC` segments) that are not yet instrumented.
4. **JIT Attach:** For each new library, the shim:
   - Discovers functions via `enumerateOne()` using the saved sidecar filters (`--include` / `--exclude`).
   - Assigns global function indices/cookies sequentially, dynamically expanding its internal function list.
   - Attaches BPF multi-uprobes to the new symbols via a single `link.UprobeMulti()` call for the entire library.
   - Appends the newly discovered functions to the functions log (`_functions.log`) so they appear in reports.

This event-driven JIT approach scales efficiently to thousands of concurrent tracing processes without active polling, keeping idle CPU and I/O overhead at **0%**.

**Scope Boundary:** Because it relies on the public `dlopen` ELF symbol, it does not trace internal glibc library loads like NSS modules (e.g. `libnss_*.so` invoked by `getpwnam()`), which use glibc's private, non-exported `__libc_dlopen_mode` helper instead.

## Permissions model

- **Install**: must run as root (moves files in `/usr/bin`, runs `setcap`)
- **Runtime**: shim must have `cap_bpf`, `cap_perfmon`, `cap_dac_read_search` — granted via file capabilities at install time
- **`LOG_DIR` mode is `1777`** (world-writable + sticky, like `/tmp`): a shim installed with file capabilities can be run by any non-owning user, who must still be able to create their own `_called.log`; the sticky bit stops one user deleting another's. Not `0755` — that would let only the dir owner write.
- **Recursion guard**: `FUNKOVERAGE_ACTIVE=1` in env tells nested shim invocations to `exec` the real binary directly (no second tracer)

## Repo layout

```
.
├── cmd/
│   ├── funkoverage.go        # CLI dispatch (setup, install, ..., report)
│   ├── enumerate.go          # symtab + DWARF + filters + ldd
│   ├── shim.go               # install/uninstall logic
│   ├── trace.go              # one-shot trace without permanent install
│   ├── report.go             # HTML/XML/text generation, log analysis
│   ├── elfutil.go            # ELF helpers, external debug file resolution
│   ├── templates.go          # embedded help text + HTML templates
│   ├── templates/            # *.html for report rendering
│   └── shim_binary/
│       ├── main.go           # shim main, background helper, exec-in-place
│       ├── tracer.go         # cilium/ebpf wiring, ringbuf reader
│       ├── tracer_{x86,arm64}_bpfel.{go,o}  # bpf2go-generated bindings
│       └── bpf/
│           └── tracer.bpf.c  # GPL-2.0 eBPF program
├── internal/funkutil/        # shared helpers (env, sidecar I/O, version strip)
├── tests/
│   ├── e2e/                  # standalone bash scripts (bzip2, squid, openssl)
│   └── sample/               # 100-function C++ test binary
├── rpm/coverage-tools.spec   # openSUSE/Fedora packaging
└── docs/design.md            # this file
```

## Licensing

- Go userspace code: **MIT**
- eBPF kernel code (`cmd/shim_binary/bpf/`): **GPL-2.0-only**

The eBPF programs must be GPL to use GPL-only kernel helpers like `bpf_get_attach_cookie` and `bpf_ringbuf_reserve`. The Go runtime userspace stays MIT.
