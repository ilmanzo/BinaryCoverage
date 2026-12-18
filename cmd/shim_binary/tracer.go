package main

import (
	"debug/elf"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"funkoverage/internal/funkutil"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/link"
	"github.com/cilium/ebpf/ringbuf"

	"github.com/ianlancetaylor/demangle"
	"golang.org/x/sys/unix"
)

//go:generate go run github.com/cilium/ebpf/cmd/bpf2go -type event -cc clang -cflags "-I/usr/include" -target amd64 tracer ./bpf/tracer.bpf.c
//go:generate go run github.com/cilium/ebpf/cmd/bpf2go -type event -cc clang -cflags "-I/usr/include" -target arm64 tracer ./bpf/tracer.bpf.c

// dynFuncHeadroom is extra capacity reserved in the "seen" dedup map at load
// time for functions discovered later via dlopen JIT instrumentation, on top
// of the statically enumerated function count.
//
// It is deliberately flat and deliberately large. Scaling it off the static
// count (tried: max(len(refs)/2, 4096)) looks tidier and costs ~800 KB of
// kernel memory less per shim invocation, but the dlopen path instruments
// *every* newly mapped non-noisy library, not just the plugin — nginx's 3940
// static functions bought 1970 dynamic slots, which its own mapped libraries
// exhausted before the echo module was reached, and
// test_nginx_dlopen.sh failed on a missing ngx_http_echo_handler. The reserve
// has to be sized for the libraries the target might map, which is unrelated
// to how many functions the target itself has.
//
// ponytail: 800 KB per invocation, wasted on any target that never dlopens.
// The real fix is a BPF_MAP_TYPE_HASH "seen" map, which allocates on demand —
// it costs a hash lookup in the uprobe hot path and a tracer.bpf.c change, so
// it waits for evidence that the memory actually matters.
const dynFuncHeadroom = 100000

// childPollInterval is how often the watched set is checked for forked
// children that still need their own probes. Calls a child makes before its
// probes are attached are not recorded.
const childPollInterval = 25 * time.Millisecond
const maxLinuxPID = uint32(1<<31 - 1)

// loadFailure keeps cilium/ebpf's error but overrides its MEMLOCK hint: on
// kernels >= 5.11 EPERM means missing privilege, and its fix (the rlimit
// package) calls bpf(2) from init() in every shim process (#173).
func loadFailure(err error) error {
	if errors.Is(err, unix.EPERM) {
		return fmt.Errorf("tracer: load BPF objects: %w (not MEMLOCK: missing CAP_BPF/CAP_PERFMON; check setcap, NoNewPrivileges, PrivateUsers)", err)
	}
	return fmt.Errorf("tracer: load BPF objects: %w", err)
}

// FuncRef identifies a single traced function by image path and (mangled) name.
type FuncRef struct {
	Image string
	Name  string
}

// Tracer owns one shim invocation's eBPF state: loaded program/maps, attached
// uprobe+tracepoint links, ringbuf reader goroutine, and the _called.log file.
// All resources are released by Stop, which is safe to call once.
type Tracer struct {
	funcs   []FuncRef              // global cookie/index → ref (parallel to attach order)
	plans   map[string]*attachPlan // image path → what to attach and under which cookies
	scanned map[string]struct{}    // image paths already considered, so dlopen rescans skip them

	objs     tracerObjects
	linksMu  sync.Mutex // guards links and pidLinks: Stop vs the readLoop and child poll goroutines
	links    []link.Link
	pidLinks map[uint32][]link.Link // uprobe links per traced process, closed when it exits

	// Library uprobes are attached per process (UprobeMultiOptions.PID), so
	// the kernel only plants breakpoints in traced processes. A system-wide
	// attach also traps every other process that maps the same library,
	// e.g. PID 1 inside libsystemd-shared (issue #163). The main image is the
	// exception, see registerProbes.
	attachMu       sync.Mutex      // serialises Start, handleDynamicLoad and syncChildren
	probeSets      []probeSet      // every per-process batch attached so far, replayed for each new child
	known          map[uint32]bool // watched pids already handled: true = has probes, false = skipped
	rootPID        uint32
	mainImage      string           // relocated real binary, probed system-wide
	dlopenEx       *link.Executable // libc/libdl with dlopen, nil if not found
	pollStop       chan struct{}
	pollWG         sync.WaitGroup
	reader         *ringbuf.Reader
	logFile        *os.File
	funcsLogPath   string
	funcsLogFile   *os.File // lazily opened by ensureFuncsLog on first dlopen event
	seenCapacity   uint32   // "seen" map MaxEntries; dynamic cookies beyond this are dropped by the kernel
	capacityWarned bool
	filter         *funkutil.FuncFilter // dlopen JIT filter, mirrors the install-time --include/--exclude filter

	wg       sync.WaitGroup
	stopOnce sync.Once
}

// NewTracer loads BPF objects sized for the given function set and opens the
// _called.log output file. It does NOT attach probes — call Start for that.
//
// `funcs` maps each ELF image path (main binary or shared library) to the
// list of symbol names to trace. The flattened order — images sorted, symbols
// in input order — defines the global cookie space used to identify events.
// A nil/empty funcs map is valid: it supports pure runtime dynamic-library
// tracing, a binary with no static functions of its own that relies
// entirely on dlopen'd plugins for coverage — flattenFuncs below ranges it
// (a no-op on nil) and simply produces no initial cookies.
//
// `patterns` is the install-time --include/--exclude filter (empty string = no
// filter). It is re-applied to functions discovered later via dlopen JIT
// instrumentation, matching the filtering already applied at enumeration
// time to statically discovered functions.
func NewTracer(funcs map[string]funkutil.ImageFuncs, logs logPaths, patterns funkutil.FilterSidecar) (*Tracer, error) {
	filter := funkutil.FilterFromSidecar(patterns)
	if patterns.Include != "" && filter.Include == nil {
		debugLog("funkoverage-shim: bad --include pattern %q", patterns.Include)
	}
	if patterns.Exclude != "" && filter.Exclude == nil {
		debugLog("funkoverage-shim: bad --exclude pattern %q", patterns.Exclude)
	}

	refs, plans := flattenFuncs(funcs)

	spec, err := loadTracer()
	if err != nil {
		return nil, fmt.Errorf("tracer: load BPF spec: %w", err)
	}
	// Resize the dedup map to one entry per global func index plus headroom
	// for dynamically loaded library functions.
	seenCapacity := uint32(len(refs) + dynFuncHeadroom)
	spec.Maps["seen"].MaxEntries = seenCapacity

	var objs tracerObjects
	if err := spec.LoadAndAssign(&objs, nil); err != nil {
		return nil, loadFailure(err)
	}

	logFile, err := os.Create(logs.Called)
	if err != nil {
		objs.Close()
		return nil, fmt.Errorf("tracer: create log %s: %w", logs.Called, err)
	}

	// funcsLogFile is opened lazily on first dlopen-discovered function
	// (see ensureFuncsLog) — dlopen firing is rare, and creating this file
	// eagerly on every run leaves a near-always-empty file behind forever.
	return &Tracer{
		funcs:        refs,
		plans:        plans,
		scanned:      make(map[string]struct{}, len(plans)),
		objs:         objs,
		logFile:      logFile,
		funcsLogPath: logs.Functions,
		seenCapacity: seenCapacity,
		filter:       filter,
		pidLinks:     make(map[uint32][]link.Link),
		known:        make(map[uint32]bool),
		pollStop:     make(chan struct{}),
	}, nil
}

// ensureFuncsLog opens the per-run dynamic functions log on first use.
// Called only from handleDynamicLoad (readLoop goroutine), so no locking
// is needed — Stop only touches funcsLogFile after readLoop has exited.
func (t *Tracer) ensureFuncsLog() (*os.File, error) {
	if t.funcsLogFile != nil {
		return t.funcsLogFile, nil
	}
	f, err := os.Create(t.funcsLogPath)
	if err != nil {
		return nil, err
	}
	t.funcsLogFile = f
	return f, nil
}

// attachPlan is one image's uprobe batches. UprobeMulti takes either names or
// addresses, never both, so an image whose external debug file contributed
// functions needs two links; nameCookies and addrCookies keep each batch
// aligned with the global cookie space.
type attachPlan struct {
	buildID     string
	names       []string
	nameCookies []uint64
	addrs       []uint64
	addrCookies []uint64
}

// flattenFuncs builds the global cookie space. Images are sorted so that
// repeated invocations against the same input produce identical cookies —
// useful for debugging and for cross-run analysis.
func flattenFuncs(funcs map[string]funkutil.ImageFuncs) ([]FuncRef, map[string]*attachPlan) {
	images := slices.Sorted(maps.Keys(funcs))

	var refs []FuncRef
	plans := make(map[string]*attachPlan, len(images))

	for _, img := range images {
		imgFuncs := funcs[img]
		plan := &attachPlan{
			buildID:     imgFuncs.BuildID,
			names:       make([]string, 0, len(imgFuncs.Names)),
			nameCookies: make([]uint64, 0, len(imgFuncs.Names)),
		}
		for _, name := range imgFuncs.Names {
			plan.names = append(plan.names, name)
			plan.nameCookies = append(plan.nameCookies, uint64(len(refs)))
			refs = append(refs, FuncRef{Image: img, Name: name})
		}
		for _, fa := range imgFuncs.Offsets {
			plan.addrs = append(plan.addrs, fa.Offset)
			plan.addrCookies = append(plan.addrCookies, uint64(len(refs)))
			refs = append(refs, FuncRef{Image: img, Name: fa.Name})
		}
		plans[img] = plan
	}
	return refs, plans
}

// verify adapts the plan to the file actually on disk at attach time.
//
// It drops names the mapped file cannot resolve. UprobeMulti resolves the
// whole batch up front and fails on the first miss, so one stale name would
// otherwise cost the entire image's coverage — and names do go stale: they are
// chosen at install time against a file that can be replaced by a package
// upgrade before the binary is ever run.
//
// It drops the address batch outright unless the build-id still matches.
// Offsets are only meaningful for the exact build they were computed from, and
// a wrong one puts a uprobe mid-instruction, killing the target with SIGILL —
// strictly worse than missing coverage, so the check is mandatory, not
// best-effort. A file that cannot be read leaves the plan untouched, so
// UprobeMulti reports the real reason.
func (p *attachPlan) verify(img string) *attachPlan {
	f, err := elf.Open(img)
	if err != nil {
		return p
	}
	defer f.Close()

	out := &attachPlan{buildID: p.buildID}

	if len(p.addrs) > 0 {
		switch id, err := funkutil.BuildID(f); {
		case err != nil || id != p.buildID:
			debugLog("funkoverage-shim: %s: build-id changed since install (%s -> %s); dropping %d address probes",
				img, p.buildID, id, len(p.addrs))
		default:
			out.addrs, out.addrCookies = p.addrs, p.addrCookies
		}
	}

	resolvable := funkutil.ResolvableFuncNames(f)
	if len(resolvable) == 0 {
		out.names, out.nameCookies = p.names, p.nameCookies
		return out
	}
	out.names = make([]string, 0, len(p.names))
	out.nameCookies = make([]uint64, 0, len(p.nameCookies))
	for i, name := range p.names {
		if _, ok := resolvable[name]; ok {
			out.names = append(out.names, name)
			out.nameCookies = append(out.nameCookies, p.nameCookies[i])
		}
	}
	if dropped := len(p.names) - len(out.names); dropped > 0 {
		debugLog("funkoverage-shim: %s: %d of %d symbols not in the mapped file, attaching the rest",
			img, dropped, len(p.names))
	}
	return out
}

// probeSet is one uprobe batch: by name if names is set, by file offset if
// addrs is. cookies is parallel to whichever of the two is used.
type probeSet struct {
	ex      *link.Executable
	img     string
	names   []string
	addrs   []uint64
	cookies []uint64
}

// keep returns the entries of ps whose index is true in ok, preserving
// which of names/addrs is nil.
func (ps probeSet) keep(ok []bool) probeSet {
	out := ps
	out.cookies = nil
	if ps.names != nil {
		out.names = []string{}
	}
	if ps.addrs != nil {
		out.addrs = []uint64{}
	}
	for i, k := range ok {
		if !k {
			continue
		}
		out.cookies = append(out.cookies, ps.cookies[i])
		if ps.names != nil {
			out.names = append(out.names, ps.names[i])
		} else {
			out.addrs = append(out.addrs, ps.addrs[i])
		}
	}
	return out
}

// errNoProcess reports that the target process is gone (or is a thread, not a
// thread group leader), so no probe in the batch can attach.
var errNoProcess = errors.New("process gone")

// attachProbes attaches ps for pid (0: every process) and returns the subset
// that went live.
//
// UprobeMulti is all-or-nothing: the kernel rejects the whole request over a
// single bad entry, so a batch that fails is halved and retried until the
// failures are isolated to individual probes, which are logged and dropped.
// The alternative is losing an entire library over a couple of functions, and
// those functions exist: libcrypto's hand-written AES-NI assembly
// (_aesni_ctr32_ghash_6x, _aesni_ctr32_6x) starts with an instruction the x86
// uprobe decoder refuses (EOPNOTSUPP), and those two alone cost the other 7165
// offsets in that image — measured, not hypothetical.
//
// ESRCH means pid is not a live thread group leader; bisecting would only
// repeat it for every probe, so it aborts the whole batch with errNoProcess.
//
// ponytail: bisection is ~2k·log2(n) attach syscalls for k bad probes, so an
// image that is mostly unprobeable degrades to ~2n. Pre-filtering would need an
// x86 instruction decoder in the shim; revisit only if such an image shows up.
// The surviving subset is replayed for children, so they never bisect.
func (t *Tracer) attachProbes(pid uint32, ps probeSet) (probeSet, error) {
	n := len(ps.cookies)
	if n == 0 {
		return ps, nil
	}

	ok := make([]bool, n)
	gone := false
	attachBisect(n, func(lo, hi int) error {
		if gone {
			return errNoProcess
		}
		opts := &link.UprobeMultiOptions{Cookies: ps.cookies[lo:hi], PID: pid}
		if ps.names == nil {
			opts.Addresses = ps.addrs[lo:hi]
		}
		l, err := ps.ex.UprobeMulti(subslice(ps.names, lo, hi), t.objs.TraceUprobe, opts)
		if errors.Is(err, unix.ESRCH) {
			gone = true
			return errNoProcess
		}
		if err != nil {
			return err
		}
		if pid == 0 {
			t.addLink(l)
		} else {
			t.addPIDLink(pid, l)
		}
		for i := lo; i < hi; i++ {
			ok[i] = true
		}
		return nil
	}, func(i int, err error) {
		if !gone {
			debugLog("funkoverage-shim: %s: dropping probe %s: %v", ps.img, probeLabel(ps.names, ps.addrs, i), err)
		}
	})
	if gone {
		return ps, errNoProcess
	}
	return ps.keep(ok), nil
}

// registerProbes attaches ps to the root process, then replays the surviving
// subset for every child that already has probes, and remembers it for
// children that appear later. Returns how many probes attached for the root.
// Caller holds attachMu.
//
// The main image is attached once for every process instead. Only instances
// of the shimmed binary map that file (install moved it into SAFE_BIN_DIR),
// so this costs no foreign traps, and a forked child is traced from its first
// instruction rather than once the poller gets to it: a daemon's init code
// runs right after fork(), and squid lost 83 of 568 functions without this.
//
// ponytail: N concurrent instances each attach their own link, so every call
// in any of them runs N BPF programs (one trap); the watched map drops the
// foreign ones. Same cost as before #163, now limited to the main image.
func (t *Tracer) registerProbes(ps probeSet) int {
	if ps.img == t.mainImage {
		kept, _ := t.attachProbes(0, ps)
		return len(kept.cookies)
	}
	kept, err := t.attachProbes(t.rootPID, ps)
	if err != nil {
		// Root is gone: nothing left to trace, so nothing to replay.
		return 0
	}
	if len(kept.cookies) == 0 {
		return 0
	}
	t.probeSets = append(t.probeSets, kept)
	for pid, hasProbes := range t.known {
		if hasProbes && pid != t.rootPID {
			if _, err := t.attachProbes(pid, kept); err != nil {
				t.forgetChild(pid)
			}
		}
	}
	return len(kept.cookies)
}

// attachDlopen attaches the dlopen return probe for pid, if libc was found.
func (t *Tracer) attachDlopen(pid uint32) {
	if t.dlopenEx == nil {
		return
	}
	if pid > maxLinuxPID {
		debugLog("funkoverage-shim: invalid pid %d for dlopen probe", pid)
		return
	}
	l, err := t.dlopenEx.Uretprobe("dlopen", t.objs.TraceDlopenReturn, &link.UprobeOptions{PID: int(pid)})
	if err != nil {
		debugLog("funkoverage-shim: error attaching uretprobe to dlopen for pid %d: %v", pid, err)
		return
	}
	t.addPIDLink(pid, l)
}

// attachBisect attaches [0,n) via attach, halving and retrying any range that
// fails until every failure is pinned to a single index, which is reported to
// drop. Returns how many probes attached.
func attachBisect(n int, attach func(lo, hi int) error, drop func(i int, err error)) int {
	var walk func(lo, hi int) int
	walk = func(lo, hi int) int {
		err := attach(lo, hi)
		if err == nil {
			return hi - lo
		}
		if hi-lo == 1 {
			drop(lo, err)
			return 0
		}
		mid := lo + (hi-lo)/2
		return walk(lo, mid) + walk(mid, hi)
	}
	return walk(0, n)
}

// subslice slices s, preserving nil — attachProbes distinguishes name mode from
// address mode by which of its two slices is nil, and an empty non-nil slice
// would send it down the wrong path.
func subslice[T any](s []T, lo, hi int) []T {
	if s == nil {
		return nil
	}
	return s[lo:hi]
}

func probeLabel(names []string, addrs []uint64, i int) string {
	if names != nil {
		return names[i]
	}
	return fmt.Sprintf("offset %#x", addrs[i])
}

// Start seeds the watched-pid set with rootPID, attaches all uprobes plus
// the fork tracepoint, and spins up the ringbuf reader goroutine. It MUST
// be called before unblocking the traced child — otherwise early function
// calls are lost.
//
// Attach is synchronous: when Start returns nil, all probes are live in the
// kernel.
func (t *Tracer) Start(rootPID uint32, mainImage string) error {
	one := uint8(1)
	if err := t.objs.Watched.Update(&rootPID, &one, ebpf.UpdateAny); err != nil {
		return fmt.Errorf("tracer: seed watched pid %d: %w", rootPID, err)
	}

	t.attachMu.Lock()
	defer t.attachMu.Unlock()
	t.rootPID = rootPID
	t.mainImage = mainImage
	t.known[rootPID] = true

	for img, plan := range t.plans {
		// Marked scanned regardless of what follows: a dlopen rescan
		// re-enumerating an image install already accounted for would allocate
		// a second set of cookies for the same functions and double-count them.
		t.scanned[img] = struct{}{}

		ex, err := link.OpenExecutable(img)
		if err != nil {
			// Some libraries lack the execute bit (packaging bug); skip rather than abort.
			debugLog("funkoverage-shim: skipping %s: %v", img, err)
			continue
		}
		plan = plan.verify(img)
		t.registerProbes(probeSet{ex: ex, img: img, names: plan.names, cookies: plan.nameCookies})
		t.registerProbes(probeSet{ex: ex, img: img, addrs: plan.addrs, cookies: plan.addrCookies})
	}

	// Non-fatal. The fork tracepoint only widens the watched set to children,
	// so losing it costs coverage of forked subprocesses — never of the
	// process we were asked to trace. It is also the one attach that goes
	// through perf_event_open(2) rather than bpf(2), which is exactly the
	// syscall a seccomp-sandboxed unit is most likely to withhold:
	// systemd-udevd's SystemCallFilter lists "bpf" but not "perf_event_open".
	// Aborting here failed the whole helper, and runWithTracing turned that
	// into an exit before the exec — so a shimmed udev callout never ran at
	// all (issue #158: nfsrahead, and with it NFS readahead tuning).
	forkTracing := false
	if fl, err := link.Tracepoint("sched", "sched_process_fork", t.objs.TraceFork, nil); err != nil {
		debugLog("funkoverage-shim: fork tracepoint unavailable (%v); not tracing child processes", err)
	} else {
		t.addLink(fl)
		forkTracing = true
	}

	t.attachDlopenProbe(rootPID)

	rd, err := ringbuf.NewReader(t.objs.Events)
	if err != nil {
		return fmt.Errorf("tracer: open ringbuf: %w", err)
	}
	t.reader = rd

	t.wg.Add(1)
	go t.readLoop()

	if forkTracing {
		t.pollWG.Add(1)
		go t.watchChildren()
	}

	return nil
}

// attachDlopenProbe hooks dlopen's return in the libc that exports it, so
// handleDynamicLoad hears about libraries mapped at runtime. Non-fatal: without
// it only the coverage of dlopen'd plugins is lost.
func (t *Tracer) attachDlopenProbe(pid uint32) {
	libcPath, err := findLibcPath()
	if err != nil {
		debugLog("funkoverage-shim: error finding libc path: %v", err)
		return
	}
	ex, err := link.OpenExecutable(libcPath)
	if err != nil {
		debugLog("funkoverage-shim: error opening %s: %v", libcPath, err)
		return
	}
	t.dlopenEx = ex
	t.attachDlopen(pid)
}

// watchChildren gives every forked child its own probes. A per-process link
// does not cover a child: fork gives it a new mm, which the kernel filter
// rejects. The fork tracepoint already adds children to the watched map.
func (t *Tracer) watchChildren() {
	defer t.pollWG.Done()
	tick := time.NewTicker(childPollInterval)
	defer tick.Stop()
	for {
		select {
		case <-t.pollStop:
			return
		case <-tick.C:
			t.syncChildren()
		}
	}
}

// syncChildren attaches probes for watched pids seen for the first time and
// releases the probes of children that have exited.
func (t *Tracer) syncChildren() {
	pids, err := t.watchedPIDs()
	if err != nil {
		debugLog("funkoverage-shim: error listing watched pids: %v", err)
		return
	}

	t.attachMu.Lock()
	defer t.attachMu.Unlock()

	for _, pid := range newPIDs(pids, t.known) {
		t.known[pid] = isThreadGroupLeader(pid) && t.attachChild(pid)
	}
	for pid := range t.known {
		if pid == t.rootPID {
			continue
		}
		if pid > maxLinuxPID {
			t.forgetChild(pid)
			continue
		}
		if unix.Kill(int(pid), 0) == unix.ESRCH {
			t.forgetChild(pid)
		}
	}
}

// isThreadGroupLeader reports whether pid is a process rather than a thread.
// sched_process_fork fires per thread too, so threads land in the watched map;
// they need no probes of their own, their thread group leader's link covers
// them, and the kernel would refuse a thread id with ESRCH.
func isThreadGroupLeader(pid uint32) bool {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return false
	}
	return parseTgid(string(data)) == pid
}

// parseTgid returns the Tgid field of a /proc/<pid>/status text, 0 if absent.
func parseTgid(status string) uint32 {
	for line := range strings.Lines(status) {
		if v, ok := strings.CutPrefix(line, "Tgid:"); ok {
			var tgid uint32
			if _, err := fmt.Sscan(strings.TrimSpace(v), &tgid); err == nil {
				return tgid
			}
		}
	}
	return 0
}

// attachChild replays all probe sets for pid. A failure means the child
// exited in the meantime.
func (t *Tracer) attachChild(pid uint32) bool {
	for _, ps := range t.probeSets {
		if _, err := t.attachProbes(pid, ps); err != nil {
			t.closePIDLinks(pid)
			return false
		}
	}
	t.attachDlopen(pid)
	return true
}

// forgetChild releases an exited child's probes and watched entry, so a
// reused pid starts fresh. Caller holds attachMu.
func (t *Tracer) forgetChild(pid uint32) {
	t.closePIDLinks(pid)
	delete(t.known, pid)
	_ = t.objs.Watched.Delete(&pid)
}

// newPIDs returns the entries of pids not yet in known, in input order.
func newPIDs(pids []uint32, known map[uint32]bool) []uint32 {
	var out []uint32
	for _, pid := range pids {
		if _, ok := known[pid]; !ok {
			out = append(out, pid)
		}
	}
	return out
}

// readLoop drains the ringbuf and writes one CALLED line per unique event.
// Exits when Read returns an error — either ringbuf.ErrClosed (Stop closed
// the reader) or os.ErrDeadlineExceeded (Stop set a drain deadline and the
// queue emptied).
func (t *Tracer) readLoop() {
	defer t.wg.Done()
	for {
		record, err := t.reader.Read()
		if err != nil {
			debugLog("Go readLoop: reader error: %v", err)
			return
		}
		if len(record.RawSample) < 4 {
			debugLog("Go readLoop: raw sample too short: %d", len(record.RawSample))
			continue
		}
		idx := binary.LittleEndian.Uint32(record.RawSample[:4])
		debugLog("Go readLoop: read event idx: %x", idx)
		if idx == 0xFFFFFFFF {
			t.handleDynamicLoad()
			continue
		}
		if idx >= uint32(len(t.funcs)) {
			debugLog("Go readLoop: idx %x out of bounds (len: %d)", idx, len(t.funcs))
			continue
		}
		ref := t.funcs[idx]
		name := demangle.Filter(funkutil.StripVersion(ref.Name))
		fmt.Fprintf(t.logFile, "CALLED %s %s\n", ref.Image, name)
	}
}

// drainDelay is how long Stop leaves the ringbuf reader open after detaching
// the probes, so events already queued still reach readLoop.
const drainDelay = 100 * time.Millisecond

// addLink appends l to t.links under linksMu — safe to call from the
// readLoop goroutine (handleDynamicLoad) concurrently with Stop.
func (t *Tracer) addLink(l link.Link) {
	t.linksMu.Lock()
	t.links = append(t.links, l)
	t.linksMu.Unlock()
}

// addPIDLink records a per-process link so it can be closed when that
// process exits.
func (t *Tracer) addPIDLink(pid uint32, l link.Link) {
	t.linksMu.Lock()
	t.pidLinks[pid] = append(t.pidLinks[pid], l)
	t.linksMu.Unlock()
}

func (t *Tracer) closePIDLinks(pid uint32) {
	t.linksMu.Lock()
	links := t.pidLinks[pid]
	delete(t.pidLinks, pid)
	t.linksMu.Unlock()
	for _, l := range links {
		_ = l.Close()
	}
}

// Stop tears down the tracer in this order:
//
//  1. Detach all links — stops new events from queuing.
//  2. Close reader after drainDelay — allows in-flight ringbuf events to drain
//     into the reader goroutine while probes are still attached (brief window).
//  3. Wait for the reader goroutine to exit.
//  4. Close log + release BPF objects.
func (t *Tracer) Stop() {
	t.stopOnce.Do(func() {
		close(t.pollStop)
		t.pollWG.Wait()

		t.linksMu.Lock()
		links := t.links
		t.links = nil
		for _, pl := range t.pidLinks {
			links = append(links, pl...)
		}
		t.pidLinks = make(map[uint32][]link.Link)
		t.linksMu.Unlock()
		for _, l := range links {
			_ = l.Close()
		}

		if t.reader != nil {
			go func() {
				time.Sleep(drainDelay)
				_ = t.reader.Close()
			}()
		}
		t.wg.Wait()

		if t.logFile != nil {
			_ = t.logFile.Close()
		}
		if t.funcsLogFile != nil {
			_ = t.funcsLogFile.Close()
		}
		t.objs.Close()
	})
}

// hasSymbol reports whether the ELF file at path exports the given symbol
// name, checking dynamic symbols first (the common case for shared libs)
// then the full symbol table.
func hasSymbol(path, name string) bool {
	f, err := elf.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()

	hasName := func(s elf.Symbol) bool { return s.Name == name }
	if syms, err := f.DynamicSymbols(); err == nil && slices.ContainsFunc(syms, hasName) {
		return true
	}
	if syms, err := f.Symbols(); err == nil && slices.ContainsFunc(syms, hasName) {
		return true
	}
	return false
}

// findLibcPath locates the shared library exporting dlopen among the standard
// multiarch paths. On glibc >= 2.34 that's libc.so.6; on older glibc it's
// libdl.so.2 — so we verify the symbol is actually present rather than
// trusting that a path merely exists. No /proc/<pid>/maps fallback: the only
// caller runs before the target execs the real binary, when it is still the
// static Go shim and therefore maps no libc at all.
func findLibcPath() (string, error) {
	standardPaths := []string{
		"/usr/lib/x86_64-linux-gnu/libc.so.6",
		"/lib/x86_64-linux-gnu/libc.so.6",
		"/lib64/libc.so.6",
		"/usr/lib/aarch64-linux-gnu/libc.so.6",
		"/lib/aarch64-linux-gnu/libc.so.6",
		"/usr/lib/x86_64-linux-gnu/libdl.so.2",
		"/lib/x86_64-linux-gnu/libdl.so.2",
		"/lib64/libdl.so.2",
		"/usr/lib/aarch64-linux-gnu/libdl.so.2",
		"/lib/aarch64-linux-gnu/libdl.so.2",
	}
	for _, p := range standardPaths {
		if hasSymbol(p, "dlopen") {
			return p, nil
		}
	}
	return "", fmt.Errorf("no dlopen symbol in any of %s", strings.Join(standardPaths, ", "))
}

// watchedPIDs returns the live contents of the "watched" BPF map: rootPID
// plus every descendant seen by the sched_process_fork tracepoint so far.
func (t *Tracer) watchedPIDs() ([]uint32, error) {
	var pids []uint32
	var key uint32
	var val uint8
	it := t.objs.Watched.Iterate()
	for it.Next(&key, &val) {
		pids = append(pids, key)
	}
	return pids, it.Err()
}

func getMappedSharedLibraries(pid uint32) ([]string, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/maps", pid))
	if err != nil {
		return nil, err
	}
	seen := make(map[string]struct{})
	var libs []string
	for line := range strings.Lines(string(data)) {
		if strings.Contains(line, ".so") && strings.Contains(line, "r-xp") {
			parts := strings.Fields(line)
			if len(parts) >= 6 {
				path := parts[5]
				if _, dup := seen[path]; !dup {
					seen[path] = struct{}{}
					libs = append(libs, path)
				}
			}
		}
	}
	return libs, nil
}

// getSharedLibrarySymbols delegates the actual symbol walk (union of
// .symtab and .dynsym, STT_FUNC + size/address filtering, address+name
// dedup — shared with install-time enumeration) to
// funkutil.SymtabFunctions, keeping only relevance filtering here; the
// --include/--exclude filter is applied separately by the caller
// (handleDynamicLoad), after capacity clipping.
func getSharedLibrarySymbols(path string) ([]funkutil.Func, error) {
	f, err := elf.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	funcs := funkutil.SymtabFunctions(f, funkutil.FuncIsRelevant)
	if len(funcs) == 0 {
		return nil, fmt.Errorf("no symbol table (dynamic or static) in %s", path)
	}
	return funcs, nil
}

// handleDynamicLoad reacts to a dlopen() event by rescanning every currently
// watched process's memory map, not just the root process. The ringbuf event
// that triggers this carries no pid — dlopen() may have been called from a
// forked child (watched via sched_process_fork), whose newly-mapped library
// would be invisible if we only inspected the root pid's /proc/maps.
//
// ponytail: this runs on the readLoop goroutine, so nothing drains the ringbuf
// while it works. The t.scanned memo keeps the per-event cost at one
// /proc/<pid>/maps read per watched pid once the libraries settle, and the
// kernel dedups events (one per unique function) into a 256 KB ringbuf, so
// overflow needs a pathological plugin load. If one ever shows up, move this
// to its own goroutine behind a coalescing channel.
func (t *Tracer) handleDynamicLoad() {
	pids, err := t.watchedPIDs()
	if err != nil {
		debugLog("funkoverage-shim: error listing watched pids: %v", err)
		return
	}

	seen := make(map[string]struct{})
	var libs []string
	for _, pid := range pids {
		mapped, err := getMappedSharedLibraries(pid)
		if err != nil {
			debugLog("funkoverage-shim: error getting mapped libraries for pid %d: %v", pid, err)
			continue
		}
		for _, lib := range mapped {
			if _, dup := seen[lib]; dup {
				continue
			}
			seen[lib] = struct{}{}
			libs = append(libs, lib)
		}
	}

	for _, lib := range libs {
		if _, seen := t.scanned[lib]; seen {
			continue
		}
		// Marked before any of the checks below, not after a successful
		// attach: a library rejected as noisy, filtered out, or lacking a
		// symbol table stays rejected, and re-deciding that on every
		// subsequent dlopen means re-parsing its symbol tables every time.
		t.scanned[lib] = struct{}{}

		// Skip system/noisy dlopen libraries to keep trace size reasonable
		if funkutil.IsNoisyDlopenLib(lib) {
			continue
		}

		debugLog("funkoverage-shim: dynamic dlopen detected for %s. Instrumenting...", lib)

		syms, err := getSharedLibrarySymbols(lib)
		if err != nil {
			debugLog("funkoverage-shim: error reading symbols from %s: %v", lib, err)
			continue
		}

		if len(syms) == 0 {
			continue
		}

		syms = t.selectDynamic(syms)
		if len(syms) == 0 {
			continue
		}

		ex, err := link.OpenExecutable(lib)
		if err != nil {
			debugLog("funkoverage-shim: error opening %s: %v", lib, err)
			continue
		}

		funcsLog, err := t.ensureFuncsLog()
		if err != nil {
			debugLog("funkoverage-shim: error opening funcs log: %v", err)
			continue
		}

		// Cookies are allocated only now, after OpenExecutable and
		// ensureFuncsLog succeeded: either failing must not consume them.
		names, cookies := t.assignCookies(lib, syms, funcsLog)

		t.attachMu.Lock()
		attached := t.registerProbes(probeSet{ex: ex, img: lib, names: names, cookies: cookies})
		t.attachMu.Unlock()
		debugLog("funkoverage-shim: successfully instrumented %d of %d functions in %s", attached, len(syms), lib)
	}
}

// selectDynamic applies the dlopen JIT filter (only when --include/--exclude
// was given, matching the demangled name) and clips what survives to the
// remaining "seen" map capacity. An empty result means nothing is to be
// instrumented in this library.
func (t *Tracer) selectDynamic(syms []funkutil.Func) []funkutil.Func {
	if t.filter.Include != nil || t.filter.Exclude != nil {
		filtered := syms[:0]
		for _, fn := range syms {
			if t.filter.Match(fn.Demangled) {
				filtered = append(filtered, fn)
			}
		}
		syms = filtered
		if len(syms) == 0 {
			return nil
		}
	}

	// The "seen" dedup map was sized once at BPF load time; cookies beyond
	// its capacity silently fail lookup in the kernel and the call is
	// dropped rather than recorded. Clip rather than overrun.
	clipped, warn := clipToCapacity(syms, len(t.funcs), t.seenCapacity)
	if warn {
		t.warnCapacityExhausted()
	}
	return clipped
}

// assignCookies gives each function the next global cookie, appends its
// FuncRef so events resolve back to it, and records it in the functions log
// so report counts it as a total function.
func (t *Tracer) assignCookies(lib string, syms []funkutil.Func, w io.Writer) (names []string, cookies []uint64) {
	for _, fn := range syms {
		cookie := uint64(len(t.funcs))
		cookies = append(cookies, cookie)
		names = append(names, fn.Raw)

		t.funcs = append(t.funcs, FuncRef{Image: lib, Name: fn.Raw})

		fmt.Fprintf(w, "FUNC %s %s\n", lib, fn.Demangled)
	}
	return names, cookies
}

// clipToCapacity trims syms to fit the remaining "seen" map capacity
// (seenCapacity - alreadyUsed), reporting whether any symbols were dropped
// as a result (either all of them, if capacity is already exhausted, or
// the tail beyond what fits).
func clipToCapacity[T any](syms []T, alreadyUsed int, seenCapacity uint32) (clipped []T, warn bool) {
	remaining := int(seenCapacity) - alreadyUsed
	if remaining <= 0 {
		return nil, true
	}
	if len(syms) > remaining {
		return syms[:remaining], true
	}
	return syms, false
}

// warnCapacityExhausted reports (once, unconditionally — this is a real
// coverage-correctness gap, not a debug detail) that dynamic function
// capacity ran out and further dlopen'd functions will not be traced.
func (t *Tracer) warnCapacityExhausted() {
	if t.capacityWarned {
		return
	}
	t.capacityWarned = true
	fmt.Fprintf(os.Stderr, "funkoverage-shim: dynamic function capacity (%d) exhausted; some dlopen'd functions will not be traced\n", t.seenCapacity)
}

func debugLog(format string, args ...any) {
	if os.Getenv("FUNKOVERAGE_DEBUG") != "" {
		fmt.Fprintf(os.Stderr, format+"\n", args...)
	}
}
