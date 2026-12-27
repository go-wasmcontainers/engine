//go:build js

package browser

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sync"
	"syscall/js"
	"time"

	"github.com/go-wasmcontainers/engine/audio"
	"github.com/go-wasmcontainers/engine/image"
	"github.com/go-wasmcontainers/engine/runtime"
	"github.com/go-wasmcontainers/engine/wasi"
	"github.com/go-wasmcontainers/engine/wasmbin"
)

// Options configures the executor.
type Options struct {
	// WorkerURL is where worker.js (WorkerJS) is served, same origin.
	WorkerURL string
	// DefaultMemoryLimitBytes applies when a Spec sets none (256 MiB).
	DefaultMemoryLimitBytes int64
	// MaxCompiled bounds the compiled-module cache (default 32).
	MaxCompiled int
	// CodeCache names a Cache Storage cache that keeps modules across
	// page loads, under CodeCacheURL + <sha256>.wasm (same origin), so the
	// browser can reuse its compiled code; "" disables it.
	CodeCache, CodeCacheURL string
	// OnCompile, when set, is told about each module the executor got.
	OnCompile func(CompileStat)
	// HostModules are served beside wasi_snapshot_preview1 by the engine's
	// WASI host in this worker; worker.js gives the guest one import
	// object per module.
	HostModules []wasi.HostModule
	// RemoteModules names host modules (Module() of an entry of HostModules)
	// that the GPU host worker serves instead of this worker, once SetHostPort
	// gave the executor its port (see HostWorker). Before that, or when it never
	// does, every module is served here.
	RemoteModules []string
}

// Executor runs each container process in a Web Worker.
type Executor struct {
	opt Options

	// host is the control port to the GPU host worker (SetHostPort), nextID the
	// last id given to a process the host worker serves.
	hostMu sync.Mutex
	host   js.Value
	nextID int
	remote map[int]*process // by id, the processes the host worker serves
	hostFn js.Func

	mu       sync.Mutex
	compiled map[cacheKey]*cacheEntry
	tick     uint64
}

type cacheKey struct {
	pages  uint32
	digest image.Digest
}

type cacheEntry struct {
	mod  js.Value
	used uint64
}

var _ runtime.Executor = (*Executor)(nil)

// New returns an executor.
func New(opt Options) *Executor {
	if opt.WorkerURL == "" {
		opt.WorkerURL = "container-worker.js"
	}
	if opt.DefaultMemoryLimitBytes <= 0 {
		opt.DefaultMemoryLimitBytes = 256 << 20
	}
	if opt.MaxCompiled <= 0 {
		opt.MaxCompiled = 32
	}
	installBusy()
	return &Executor{opt: opt, compiled: map[cacheKey]*cacheEntry{}}
}

// SetHostPort gives the executor the control port to the GPU host worker (the
// page made a MessageChannel, sent one end to the host worker as {t:"engine"}
// and the other here). A container started after it has the modules named in
// Options.RemoteModules served there; one started before keeps them here.
func (e *Executor) SetHostPort(port js.Value) {
	e.hostMu.Lock()
	e.host = port
	if !e.hostFn.Value.IsUndefined() {
		e.hostFn.Release()
	}
	e.hostFn = js.FuncOf(func(_ js.Value, a []js.Value) any {
		e.hostEvents(a[0].Get("data"))
		return nil
	})
	fn := e.hostFn
	e.hostMu.Unlock()
	port.Set("onmessage", fn)
}

// Close implements runtime.Executor.
func (e *Executor) Close(context.Context) error { return nil }

// CacheLen reports how many compiled modules are cached.
func (e *Executor) CacheLen() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.compiled)
}

// await blocks the calling goroutine (never a js.Func callback) until p
// settles.
func await(p js.Value) (js.Value, error) {
	done := make(chan struct{})
	var res js.Value
	var err error
	then := js.FuncOf(func(_ js.Value, args []js.Value) any {
		res = args[0]
		close(done)
		return nil
	})
	catch := js.FuncOf(func(_ js.Value, args []js.Value) any {
		err = errors.New(args[0].Call("toString").String())
		close(done)
		return nil
	})
	p.Call("then", then, catch)
	<-done
	then.Release()
	catch.Release()
	return res, err
}

func uint8Array(b []byte) js.Value {
	u := js.Global().Get("Uint8Array").New(len(b))
	js.CopyBytesToJS(u, b)
	return u
}

func pagesFor(bytes int64) uint32 {
	p := bytes / 65536
	switch {
	case p < 1:
		return 1
	case p > wasmbin.MaxPages:
		return wasmbin.MaxPages
	}
	return uint32(p)
}

func (e *Executor) compile(pages uint32, wasm []byte) (js.Value, error) {
	key := cacheKey{pages, image.FromBytes(wasm)}
	t0 := time.Now()
	e.mu.Lock()
	e.tick++
	if c, ok := e.compiled[key]; ok {
		c.used = e.tick
		e.mu.Unlock()
		if e.opt.OnCompile != nil {
			e.opt.OnCompile(CompileStat{Source: "memory", Bytes: len(wasm), Took: time.Since(t0)})
		}
		return c.mod, nil
	}
	e.mu.Unlock()
	// The cap must be in the binary: a browser cannot bound a memory the
	// module defines. Shared, so this worker can serve WASI on it.
	patched, err := wasmbin.LimitMemory(wasm, pages, true)
	if err != nil {
		return js.Value{}, fmt.Errorf("%w: %v", runtime.ErrInvalid, err)
	}
	mod, st, err := e.compileCached(key, patched)
	if err != nil {
		return js.Value{}, fmt.Errorf("%w: %v", runtime.ErrInvalid, err)
	}
	st.Took = time.Since(t0)
	if e.opt.OnCompile != nil {
		e.opt.OnCompile(st)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.compiled) >= e.opt.MaxCompiled {
		var oldK cacheKey
		var old *cacheEntry
		for k, c := range e.compiled {
			if old == nil || c.used < old.used {
				oldK, old = k, c
			}
		}
		delete(e.compiled, oldK)
	}
	e.compiled[key] = &cacheEntry{mod: mod, used: e.tick}
	return mod, nil
}

// jsMemory is the guest's shared memory, seen from the engine worker. Its
// buffer is fetched on every access: a grow replaces it.
type jsMemory struct {
	mem js.Value
}

// What the busy log calls the engine's time reading and writing the guest's
// memory: the js.Value calls that build the view, and the copy itself. Each one
// gives the slice back to the label it interrupted (a call:* label, usually).
var memLabels struct {
	once             sync.Once
	view, read, wrte int
}

func memLabel() {
	memLabels.once.Do(func() {
		memLabels.view = Label("jsmem:view")
		memLabels.read = Label("jsmem:read")
		memLabels.wrte = Label("jsmem:write")
	})
}

func (m jsMemory) view(off, n uint32) (js.Value, bool) {
	if m.mem.IsUndefined() || m.mem.IsNull() {
		return js.Value{}, false
	}
	memLabel()
	prev := Marked()
	Mark(memLabels.view)
	defer Mark(prev)
	buf := m.mem.Get("buffer")
	size := uint64(buf.Get("byteLength").Float())
	if uint64(off)+uint64(n) > size {
		return js.Value{}, false
	}
	return js.Global().Get("Uint8Array").New(buf, off, n), true
}

// size is the memory's current length in bytes.
func (m jsMemory) size() uint64 {
	if m.mem.IsUndefined() || m.mem.IsNull() {
		return 0
	}
	return uint64(m.mem.Get("buffer").Get("byteLength").Float())
}

// JSMemory returns the guest's shared WebAssembly.Memory, so a host module
// can hand a view of it to a browser API (WebGPU's writeBuffer takes a
// shared buffer) instead of copying through Go.
func (m jsMemory) JSMemory() js.Value { return m.mem }

func (m jsMemory) Read(off, n uint32) ([]byte, bool) {
	v, ok := m.view(off, n)
	if !ok {
		return nil, false
	}
	prev := Marked()
	Mark(memLabels.read)
	b := make([]byte, n)
	js.CopyBytesToGo(b, v)
	Mark(prev)
	return b, true
}

// ReadOwned is Read, and says that the array it returns is the copy out of the
// guest's memory, held by nobody else: a host module lifting a list<u8> keeps it
// as is instead of copying it again (go-wasmcontainers/gpu wit.OwnedReader).
func (m jsMemory) ReadOwned(off, n uint32) ([]byte, bool) { return m.Read(off, n) }

func (m jsMemory) Write(off uint32, b []byte) bool {
	v, ok := m.view(off, uint32(len(b)))
	if !ok {
		return false
	}
	prev := Marked()
	Mark(memLabels.wrte)
	js.CopyBytesToJS(v, b)
	Mark(prev)
	return true
}

type process struct {
	worker js.Value
	funcs  []js.Func
	once   sync.Once
	done   chan struct{}
	res    runtime.Result
	killed bool
	timer  *time.Timer

	mu    sync.Mutex
	mem   js.Value // the guest's shared memory, once its worker sent it
	limit int64
	proc  *wasi.Proc
	onEnd func(runtime.Result)
	// exec starts further processes in this container (exec_js.go).
	exec *spawner
	// detach tells the GPU host worker the process is over (nil: it serves none
	// of its imports).
	detach func()
	// attachHost relays the guest's memory (and the remote control block) to the
	// GPU host worker over the engine's control channel; nil without a host.
	attachHost func(memory js.Value)
}

func (p *process) Wait() runtime.Result { <-p.done; return p.res }

// Stats implements runtime.StatsReporter: the shared memory's current
// length (a grow replaces its buffer, so it is fetched each time).
func (p *process) Stats() runtime.Stats {
	p.mu.Lock()
	m := p.mem
	p.mu.Unlock()
	s := runtime.Stats{MemoryLimitBytes: p.limit}
	if !m.IsUndefined() && !m.IsNull() {
		s.MemoryBytes = int64(m.Get("buffer").Get("byteLength").Float())
	}
	return s
}

func (p *process) finish(r runtime.Result) {
	p.once.Do(func() {
		if p.timer != nil {
			p.timer.Stop()
		}
		p.worker.Call("terminate")
		if p.detach != nil {
			p.detach()
		}
		p.res = r
		close(p.done)
		if r.Killed || r.TimedOut {
			p.proc.Abort() // made to end: no peer is waited for
		}
		go func() {
			p.proc.Close() // its descriptors, sockets, host modules
			if p.onEnd != nil {
				p.onEnd(r)
			}
		}()
		// Release the callbacks after the current one returns.
		go func() {
			for _, f := range p.funcs {
				f.Release()
			}
		}()
	})
}

// Kill implements runtime.Process: the worker is terminated, which ends the
// guest wherever it is, even inside a loop with no WASI call.
func (p *process) Kill() {
	p.finish(runtime.Result{ExitCode: runtime.ExitKilled, Killed: true, Error: "killed"})
}

// Start implements runtime.Executor.
func (e *Executor) Start(ctx context.Context, spec runtime.Spec) (runtime.Process, error) {
	wasm, err := runtime.LoadModule(spec)
	if err != nil {
		return nil, err
	}
	limit := spec.MemoryLimitBytes
	if limit <= 0 {
		limit = e.opt.DefaultMemoryLimitBytes
	}
	mod, err := e.compile(pagesFor(limit), wasm)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", spec.Path, err)
	}
	args := spec.Args
	if len(args) == 0 {
		args = []string{spec.Path}
	}
	mounts := make([]wasi.Mount, len(spec.Mounts))
	for i, mt := range spec.Mounts {
		mounts[i] = wasi.Mount{Path: mt.Path, FS: mt.FS, ReadOnly: mt.ReadOnly}
	}
	imports, err := wasi.Imports(e.opt.HostModules)
	if err != nil {
		return nil, err
	}
	group := wasi.NewGroup(spec.Processes)
	mem := int64(pagesFor(limit)) * 65536
	// Stdin is read off the engine's event loop (a guest's fd_read waits
	// instead), and shared with the children.
	if spec.Stdin != nil {
		spec.Stdin = wasi.NewStdin(spec.Stdin)
	}
	sp := &spawner{e: e, pages: pagesFor(limit), spec: spec, imports: imports, group: group, mem: mem}
	proc := wasi.New(wasi.Config{Args: args, Env: spec.Env, FS: spec.FS, Mounts: mounts, Stdin: spec.Stdin, Stdout: spec.Stdout, Stderr: spec.Stderr, Net: spec.Net,
		Modules: e.opt.HostModules, Caps: spec.Caps, Group: group, Spawner: sp, Terminal: spec.Terminal, MemoryLimitBytes: mem, Label: spec.ID, OnEvent: spec.OnEvent})
	p := e.run(mod, proc, imports, limit, func(runtime.Result) {
		group.Kill() // a container ends with its first process
	})
	p.exec = sp
	if spec.Timeout > 0 {
		p.timer = time.AfterFunc(spec.Timeout, func() {
			p.finish(runtime.Result{ExitCode: runtime.ExitKilled, TimedOut: true, Error: "wall-clock timeout"})
		})
	}
	context.AfterFunc(ctx, p.Kill)
	return p, nil
}

// run starts proc's module in a new worker; onEnd runs once it has ended
// and its descriptors are released.
func (e *Executor) run(mod js.Value, proc *wasi.Proc, imports []wasi.Import, limit int64, onEnd func(runtime.Result)) *process {
	ctl := js.Global().Get("SharedArrayBuffer").New(ctlSize)
	i32 := js.Global().Get("Int32Array").New(ctl)
	ctlU8 := js.Global().Get("Uint8Array").New(ctl, 0, ctlSize)
	atomics := js.Global().Get("Atomics")
	// The engine's side of the call timestamps (see ctlSent): the same epoch
	// clock as worker.js reads, so the parts of a call add up across workers.
	f64 := js.Global().Get("Float64Array").New(ctl)
	perf := js.Global().Get("performance")
	origin := perf.Get("timeOrigin").Float()
	stamp := func(off int) { f64.SetIndex(off/8, origin+perf.Call("now").Float()) }
	worker := js.Global().Get("Worker").New(e.opt.WorkerURL)
	p := &process{worker: worker, done: make(chan struct{}), mem: js.Undefined(), limit: int64(pagesFor(limit)) * 65536, proc: proc, onEnd: onEnd}
	mem := jsMemory{mem: js.Undefined()}
	ctlBuf := make([]byte, ctlSize)
	// pending is the continuation of a host call waiting for the guest's
	// cabi_realloc (the worker answers with a "realloc" message).
	var pending *wasi.Realloc
	// What the busy log (busy.js) calls the engine's time in each import: the
	// call itself, and its continuation when it waited for a socket or a promise.
	callLabel := make([]int, len(imports))
	resumeLabel := make([]int, len(imports))
	for i, f := range imports {
		callLabel[i] = Label("call:" + f.Module + "." + f.Name)
		resumeLabel[i] = Label("resume:" + f.Module + "." + f.Name)
	}
	// The phases of serving a call around the import itself, so that a slice
	// under a msg:call shows where its time went: reading the call, answering
	// it (the ctl block, Atomics.notify), and what Go ran after the handler
	// (other goroutines, the collector).
	decodeLabel := Label("serve:decode")
	replyLabel := Label("serve:reply")
	reallocLabel := Label("serve:realloc")
	schedLabel := Label("go:scheduler")
	var reply func(fn int, res wasi.Result)
	// serve finishes a call: an answer, a realloc request, or a wait for a
	// socket or a promise (never in this callback: those need the event
	// loop; the guest stays blocked in Atomics.wait meanwhile).
	var serve func(fn int, res wasi.Result)
	serve = func(fn int, res wasi.Result) {
		switch {
		case res.Trap != "":
			p.finish(runtime.Result{ExitCode: runtime.ExitTrap, Error: res.Trap})
		case res.Realloc != nil:
			pending = res.Realloc
			i32.SetIndex(ctlFlags, flagRealloc)
			i32.SetIndex(ctlAlign, int(int32(res.Realloc.Align)))
			i32.SetIndex(ctlSizeArg, int(int32(res.Realloc.Size)))
			stamp(ctlAnswer)
			atomics.Call("store", i32, ctlState, stateDone)
			atomics.Call("notify", i32, ctlState)
		case res.Wait == nil:
			reply(fn, res)
		default:
			go func(res wasi.Result, mem jsMemory) {
				for res.Wait != nil {
					var timeout <-chan time.Time
					if res.Sleep > 0 {
						t := time.NewTimer(res.Sleep)
						timeout = t.C
						defer t.Stop()
					}
					select {
					case <-res.Wait:
					case <-timeout:
					case <-p.done:
						return // killed: the worker is gone
					}
					Mark(resumeLabel[fn])
					res = res.Resume(mem)
					Mark(0)
				}
				Mark(replyLabel)
				serve(fn, res)
				Mark(schedLabel)
				updateGC()
			}(res, mem)
		}
	}
	current := -1 // the import being served
	reply = func(fn int, res wasi.Result) {
		flags := 0
		if res.Exit {
			flags = flagExit
		}
		sleep := res.Sleep.Microseconds()
		if sleep > math.MaxInt32 {
			sleep = math.MaxInt32
		}
		i32.SetIndex(ctlErrno, int(res.Errno))
		i32.SetIndex(ctlFlags, flags)
		i32.SetIndex(ctlSleep, int(sleep))
		i32.SetIndex(ctlCode, int(int32(res.Code)))
		if fn >= len(wasi.Funcs) {
			var b [8]byte
			binary.LittleEndian.PutUint64(b[:], res.Ret)
			js.CopyBytesToJS(js.Global().Get("Uint8Array").New(ctl, ctlRet, 8), b[:])
		}
		stamp(ctlAnswer)
		atomics.Call("store", i32, ctlState, stateDone)
		atomics.Call("notify", i32, ctlState)
	}

	onMessage := js.FuncOf(func(_ js.Value, a []js.Value) any {
		data := a[0].Get("data")
		switch data.Get("t").String() {
		case "memory":
			mem = jsMemory{mem: data.Get("memory")}
			p.mu.Lock()
			p.mem = mem.mem
			p.mu.Unlock()
			if p.attachHost != nil {
				p.attachHost(mem.mem)
			}
		case "audioring":
			// The ring the guest's worker allocated for its next stream_open
			// (worker.js posts it just before the call, so it is parked here when
			// the call is served): wctr_audio_out's browser provider takes it.
			rings := js.Global().Get(audio.RingsGlobal)
			if !rings.Truthy() {
				rings = js.Global().Get("Object").New()
				js.Global().Set(audio.RingsGlobal, rings)
			}
			rings.Set(proc.Label(), data.Get("sab"))
		case "audiovoices":
			// The mixer's control and bank buffers, parked the same way for
			// voice_open: the browser provider's OpenVoices takes the pair.
			voices := js.Global().Get(audio.VoicesGlobal)
			if !voices.Truthy() {
				voices = js.Global().Get("Object").New()
				js.Global().Set(audio.VoicesGlobal, voices)
			}
			pair := js.Global().Get("Object").New()
			pair.Set("ctl", data.Get("ctl"))
			pair.Set("bank", data.Get("bank"))
			voices.Set(proc.Label(), pair)
		case "call":
			stamp(ctlServed)
			Mark(decodeLabel)
			js.CopyBytesToGo(ctlBuf, ctlU8)
			fn := int(int32(binary.LittleEndian.Uint32(ctlBuf[4*ctlFunc:])))
			if fn < 0 || fn >= len(imports) {
				p.finish(runtime.Result{ExitCode: runtime.ExitTrap, Error: fmt.Sprintf("call to unknown import %d", fn)})
				break
			}
			current = fn
			n := len(imports[fn].Params)
			callArgs := make([]uint64, n)
			for i := 0; i < n; i++ {
				callArgs[i] = binary.LittleEndian.Uint64(ctlBuf[ctlArgs+8*i:])
			}
			Mark(callLabel[fn])
			res := proc.CallImport(fn, callArgs, mem)
			Mark(replyLabel)
			serve(fn, res)
			Mark(schedLabel)
			updateGC()
		case "realloc":
			Mark(reallocLabel)
			defer func() { Mark(schedLabel); updateGC() }()
			// The worker ran the guest's cabi_realloc for the pending call.
			r := pending
			pending = nil
			if r == nil || current < 0 {
				p.finish(runtime.Result{ExitCode: runtime.ExitTrap, Error: "unexpected realloc answer"})
				break
			}
			if data.Get("error").Truthy() {
				p.finish(runtime.Result{ExitCode: runtime.ExitTrap, Error: data.Get("error").String()})
				break
			}
			js.CopyBytesToGo(ctlBuf, ctlU8)
			ptr := binary.LittleEndian.Uint32(ctlBuf[4*ctlPtr:])
			if err := wasi.CheckBlock(ptr, r.Align, r.Size, mem.size()); err != nil {
				p.finish(runtime.Result{ExitCode: runtime.ExitTrap, Error: err.Error()})
				break
			}
			serve(current, r.Then(ptr, mem))
		case "slow":
			// A call that took the guest worker slowCall ms or more, split by
			// worker.js: kept for whoever measures (self.__hostSlow, an array of
			// {name, at, total, wait, exec, ret}, at most slowKeep).
			slow := js.Global().Get("__hostSlow")
			if slow.IsUndefined() {
				slow = js.Global().Get("Array").New()
				js.Global().Set("__hostSlow", slow)
			}
			if slow.Length() < slowKeep {
				slow.Call("push", data)
			}
		case "exit":
			p.finish(runtime.GuestExit(uint32(int32(data.Get("code").Int()))))
		case "trap":
			p.finish(runtime.Result{ExitCode: runtime.ExitTrap, Error: data.Get("message").String()})
		}
		return nil
	})
	onError := js.FuncOf(func(_ js.Value, a []js.Value) any {
		msg := "worker error"
		if m := a[0].Get("message"); m.Type() == js.TypeString {
			msg = m.String()
		}
		p.finish(runtime.Result{ExitCode: runtime.ExitTrap, Error: msg})
		return nil
	})
	p.funcs = []js.Func{onMessage, onError}
	worker.Set("onmessage", onMessage)
	worker.Set("onerror", onError)

	funcs := make([]any, len(imports))
	for i, f := range imports {
		funcs[i] = []any{f.Module, f.Name, f.Params, f.Result}
	}
	msg := js.Global().Get("Object").New()
	msg.Set("module", mod)
	msg.Set("ctl", ctl)
	msg.Set("funcs", js.ValueOf(funcs))
	// The process's origin on the epoch clock: the worker answers the monotonic
	// clock_time_get ids itself, counting from it.
	msg.Set("origin", origin+perf.Call("now").Float()-float64(proc.Elapsed())/1e6)
	// The modules the GPU host worker serves: the guest's imports of them go to
	// that thread, not to this one (engine#84).
	if remote, transfer := e.attachRemote(p, proc, len(imports)); remote.Truthy() {
		msg.Set("remote", remote)
		worker.Call("postMessage", msg, transfer)
		return p
	}
	worker.Call("postMessage", msg)
	return p
}
