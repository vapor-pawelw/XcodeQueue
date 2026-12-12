package runner

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
	"xcodequeue/internal/store"
)

const (
	baseCommit = "1111111111111111111111111111111111111111"
	jobCommit  = "2222222222222222222222222222222222222222"
)

// harness runs workers in goroutines against a real store and fake ports.
type harness struct {
	t      *testing.T
	ctx    context.Context
	cancel context.CancelFunc
	dir    string
	reg    model.Registration
	store  *store.Store
	repo   *fakeRepo
	co     *fakeCheckout
	assets *fakeAssets
	proc   *fakeProcess
	r      *Runner

	spawns  atomic.Int32
	serving atomic.Int32 // Workers currently inside Serve.
	maxConc atomic.Int32
	wg      sync.WaitGroup
	errs    chan error
	quiet   atomic.Bool
	// claimGate, when set, delays every Claim until the channel is closed.
	claimGate atomic.Pointer[chan struct{}]
}

// gatedStore lets a test order Claim after another transaction.
type gatedStore struct {
	ports.Store
	h *harness
}

func (g gatedStore) Claim(ctx context.Context, token string, now time.Time) (ports.ClaimResult, error) {
	if gate := g.h.claimGate.Load(); gate != nil {
		select {
		case <-*gate:
		case <-ctx.Done():
			return ports.ClaimResult{}, ctx.Err()
		}
		now = time.Now()
	}
	return g.Store.Claim(ctx, token, now)
}

func newHarness(t *testing.T, mutate ...func(*Options)) *harness {
	t.Helper()
	// Match repository discovery. macOS commonly exposes TMPDIR via /var,
	// while output registration requires the physical state directory.
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	builder := t.TempDir()
	reg := model.Registration{
		Repository: model.Repository{ID: "repo", GitCommonDir: builder + "/.git", MainWorktree: builder, StateDir: dir},
		Builder:    model.Builder{Mode: model.BuilderDedicated, Path: builder},
	}
	st, err := store.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Initialize(t.Context(), reg); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	h := &harness{t: t, ctx: ctx, cancel: cancel, dir: dir, reg: reg, store: st, errs: make(chan error, 64)}
	h.repo = &fakeRepo{h: h, pins: map[string]string{}}
	h.co = &fakeCheckout{h: h}
	h.assets = &fakeAssets{}
	h.proc = &fakeProcess{h: h}
	opts := Options{
		PollInterval:       5 * time.Millisecond,
		CancelPollInterval: 5 * time.Millisecond,
		RecheckInterval:    40 * time.Millisecond,
		IdleTimeout:        60 * time.Millisecond,
		ActivateTimeout:    5 * time.Second,
		LockRetry:          150 * time.Millisecond,
		RecoverLockWait:    3 * time.Second,
		Logf: func(f string, a ...any) {
			if !h.quiet.Load() {
				t.Logf("worker: "+f, a...)
			}
		},
	}
	for _, m := range mutate {
		m(&opts)
	}
	h.r, err = New(Deps{
		Repository: h.repo,
		OpenStore:  func(string) (ports.Store, error) { return gatedStore{Store: st, h: h}, nil },
		Checkout:   h.co,
		Assets:     h.assets,
		Process:    h.proc,
		Spawner:    h,
		BuilderHead: func(context.Context, model.Builder) (string, error) {
			return baseCommit, nil
		},
	}, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		h.cancel()
		h.proc.releaseAll()
		done := make(chan struct{})
		go func() { h.wg.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("workers did not stop")
		}
		h.quiet.Store(true)
		close(h.errs)
		for err := range h.errs {
			t.Errorf("worker error: %v", err)
		}
	})
	return h
}

// Spawn implements Spawner with in-process workers.
func (h *harness) Spawn(_ context.Context, reg model.Registration) (<-chan error, error) {
	h.spawns.Add(1)
	exited := make(chan error, 1)
	h.wg.Add(1)
	go func() {
		defer h.wg.Done()
		err := h.serve(reg.Repository.StateDir)
		exited <- err
	}()
	return exited, nil
}

func (h *harness) serve(dir string) error {
	err := h.r.Serve(h.ctx, dir)
	if err != nil && h.ctx.Err() == nil {
		h.errs <- err
	}
	return err
}

// waitWorkers waits until no in-process worker is running.
func (h *harness) waitWorkers() {
	h.t.Helper()
	done := make(chan struct{})
	go func() { h.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		h.t.Fatal("worker did not exit")
	}
}

func (h *harness) enqueue(id string, mutate ...func(*model.JobRequest)) model.Job {
	h.t.Helper()
	req := model.JobRequest{
		Source: model.Source{Worktree: h.reg.Builder.Path, WorkingDir: ".", Commit: jobCommit, Branch: "task"},
		Argv:   []string{"build", id},
	}
	for _, m := range mutate {
		m(&req)
	}
	if err := h.repo.Pin(h.t.Context(), h.reg.Repository, id, req.Source.Commit); err != nil {
		h.t.Fatal(err)
	}
	adm, err := h.store.Enqueue(h.t.Context(), id, req, time.Now())
	if err != nil {
		h.t.Fatal(err)
	}
	return adm.Job
}

func (h *harness) activate() {
	h.t.Helper()
	if err := h.r.Activate(h.t.Context(), h.reg); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) snapshot() model.QueueSnapshot {
	h.t.Helper()
	snap, err := h.store.Snapshot(h.t.Context())
	if err != nil {
		h.t.Fatal(err)
	}
	return snap
}

func (h *harness) job(id string) model.Job {
	h.t.Helper()
	job := findJob(h.snapshot(), id)
	if job == nil {
		h.t.Fatalf("job %s missing", id)
	}
	return *job
}

func (h *harness) waitFor(what string, cond func(model.QueueSnapshot) bool) model.QueueSnapshot {
	h.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		snap := h.snapshot()
		if cond(snap) {
			return snap
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("timed out waiting for %s; state: %+v", what, snap)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func (h *harness) waitTerminal(id string) model.Job {
	h.t.Helper()
	snap := h.waitFor("job "+id+" to finish", func(s model.QueueSnapshot) bool {
		j := findJob(s, id)
		return j != nil && j.Outcome != ""
	})
	return *findJob(snap, id)
}

// fakeRepo records queue refs.
type fakeRepo struct {
	h      *harness
	mu     sync.Mutex
	pins   map[string]string
	unpins []string
}

func (r *fakeRepo) Discover(context.Context, string) (model.Location, error) {
	return model.Location{}, fmt.Errorf("unused")
}

func (r *fakeRepo) Registration(context.Context, model.Repository) (model.Registration, error) {
	return r.h.reg, nil
}

func (*fakeRepo) CheckIdleLock(context.Context, model.QueueSnapshot, int) error {
	return nil
}

func (r *fakeRepo) SingleBuilder(_ context.Context, snapshot model.QueueSnapshot) (model.Builder, error) {
	return snapshot.Registration.Builder, nil
}

func (r *fakeRepo) Setup(context.Context, model.Repository, model.BuilderMode) (model.Registration, error) {
	return model.Registration{}, fmt.Errorf("unused")
}

func (r *fakeRepo) ResolveSource(context.Context, model.Location) (model.SourceSelection, error) {
	return model.SourceSelection{}, fmt.Errorf("unused")
}

func (r *fakeRepo) ResolveSnapshot(context.Context, model.Location, model.Builder, []string) (model.SourceSelection, error) {
	panic("not used by the runner")
}

func (r *fakeRepo) Pin(_ context.Context, _ model.Repository, id, commit string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pins[id] = commit
	return nil
}

func (r *fakeRepo) Unpin(_ context.Context, _ model.Repository, id, commit string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if c, ok := r.pins[id]; ok && c != commit {
		return ports.ErrPinConflict
	}
	delete(r.pins, id)
	r.unpins = append(r.unpins, id)
	return nil
}

func (r *fakeRepo) pinned(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.pins[id]
	return ok
}

// fakeCheckout models the builder: staged or at its saved checkout. It
// asserts that each mutation is preceded by durable journal intent.
type fakeCheckout struct {
	h         *harness
	mu        sync.Mutex
	calls     []string
	staged    bool
	preflight func() error
	stage     func() error
	restore   func() error
}

func (c *fakeCheckout) set(f func(*fakeCheckout)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f(c)
}

func (c *fakeCheckout) hook(get func(*fakeCheckout) func() error) func() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return get(c)
}

func (c *fakeCheckout) record(call string) {
	c.mu.Lock()
	c.calls = append(c.calls, call)
	c.mu.Unlock()
}

func (c *fakeCheckout) callList() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return strings.Join(c.calls, ",")
}

func (c *fakeCheckout) count(call string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, x := range c.calls {
		if x == call {
			n++
		}
	}
	return n
}

func (c *fakeCheckout) Preflight(ctx context.Context, builder model.Builder, commit string) (model.SavedCheckout, error) {
	c.record("preflight")
	if builder != c.h.reg.Builder {
		return model.SavedCheckout{}, fmt.Errorf("wrong builder %+v", builder)
	}
	if f := c.hook(func(c *fakeCheckout) func() error { return c.preflight }); f != nil {
		if err := f(); err != nil {
			return model.SavedCheckout{}, err
		}
	}
	return model.SavedCheckout{Commit: baseCommit, BranchRef: "refs/heads/main"}, ctx.Err()
}

func (c *fakeCheckout) Stage(ctx context.Context, _ model.Builder, commit string, saved model.SavedCheckout) error {
	c.record("stage")
	snap, err := c.h.store.Snapshot(ctx)
	if err != nil || snap.Active == nil || !snap.Active.Journal.StageStarted ||
		snap.Active.Journal.SavedCheckout == nil || *snap.Active.Journal.SavedCheckout != saved {
		c.h.t.Errorf("stage without durable intent: %+v %v", snap.Active, err)
	}
	c.mu.Lock()
	c.staged = true
	c.mu.Unlock()
	if f := c.hook(func(c *fakeCheckout) func() error { return c.stage }); f != nil {
		return f()
	}
	return nil
}

func (c *fakeCheckout) Restore(ctx context.Context, _ model.Builder, commit string, saved model.SavedCheckout) error {
	c.record("restore")
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if saved.Commit != baseCommit {
		return fmt.Errorf("unexpected saved checkout %+v", saved)
	}
	if f := c.hook(func(c *fakeCheckout) func() error { return c.restore }); f != nil {
		if err := f(); err != nil {
			return fmt.Errorf("%w: %v", ports.ErrCheckoutUnsafe, err)
		}
	}
	c.mu.Lock()
	c.staged = false
	c.mu.Unlock()
	return nil
}

func (c *fakeCheckout) isStaged() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.staged
}

type fakeAssets struct {
	mu    sync.Mutex
	calls int
	paths [][]string
	fn    func(ctx context.Context) ([]model.AssetDiagnostic, error)
}

func (a *fakeAssets) set(fn func(ctx context.Context) ([]model.AssetDiagnostic, error)) {
	a.mu.Lock()
	a.fn = fn
	a.mu.Unlock()
}

func (a *fakeAssets) count() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.calls
}

func (a *fakeAssets) Materialize(ctx context.Context, req ports.AssetRequest) ([]model.AssetDiagnostic, error) {
	a.mu.Lock()
	a.calls++
	a.paths = append(a.paths, req.RequiredPaths)
	fn := a.fn
	a.mu.Unlock()
	if fn != nil {
		return fn(ctx)
	}
	return nil, ctx.Err()
}

// fakeProcess launches fakeHandles. behave runs for each launch and decides
// when the handle exits; the default exits at once with status 0.
type fakeProcess struct {
	h        *harness
	mu       sync.Mutex
	handles  []*fakeHandle
	specs    []ports.ProcessSpec
	startErr func() (ports.LaunchResult, error)
	behave   func(*fakeHandle)
	inspect  func(*model.ProcessIdentity) (model.ProcessActivity, error)
	inspects []*model.ProcessIdentity
	lookup   func(pid int) (model.ProcessIdentity, error)
	onStop   *model.ProcessResult // Result after RequestStop for new handles.
}

func (p *fakeProcess) set(f func(*fakeProcess)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	f(p)
}

func (p *fakeProcess) spec(i int) ports.ProcessSpec {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.specs[i]
}

func (p *fakeProcess) inspections() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.inspects)
}

func (p *fakeProcess) LookupIdentity(_ context.Context, pid int) (model.ProcessIdentity, error) {
	p.mu.Lock()
	lookup := p.lookup
	p.mu.Unlock()
	if lookup != nil {
		return lookup(pid)
	}
	return model.ProcessIdentity{}, ports.ErrProcessMissing
}

func (p *fakeProcess) Start(ctx context.Context, spec ports.ProcessSpec) (ports.LaunchResult, error) {
	snap, err := p.h.store.Snapshot(context.Background())
	if err != nil || snap.Active == nil || !snap.Active.Journal.LaunchPending {
		p.h.t.Errorf("start without durable launch intent: %+v %v", snap.Active, err)
	}
	p.mu.Lock()
	p.specs = append(p.specs, spec)
	startErr, behave := p.startErr, p.behave
	p.mu.Unlock()
	if startErr != nil {
		return startErr()
	}
	if err := ctx.Err(); err != nil {
		return ports.LaunchResult{Activity: model.ActivityStopped}, err
	}
	p.mu.Lock()
	fh := newFakeHandle(len(p.handles) + 100)
	fh.onStop = p.onStop
	p.handles = append(p.handles, fh)
	p.mu.Unlock()
	if behave == nil {
		behave = func(h *fakeHandle) { h.exit(0) }
	}
	go behave(fh)
	return ports.LaunchResult{Handle: fh}, nil
}

func (p *fakeProcess) Inspect(_ context.Context, id *model.ProcessIdentity, _ ports.ProcessSpec) (model.ProcessActivity, error) {
	p.mu.Lock()
	p.inspects = append(p.inspects, id)
	f := p.inspect
	p.mu.Unlock()
	if f == nil {
		return model.ActivityStopped, nil
	}
	return f(id)
}

func (p *fakeProcess) launches() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.specs)
}

func (p *fakeProcess) handle(i int) *fakeHandle {
	p.h.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		p.mu.Lock()
		if len(p.handles) > i {
			h := p.handles[i]
			p.mu.Unlock()
			return h
		}
		p.mu.Unlock()
		if time.Now().After(deadline) {
			p.h.t.Fatalf("process %d was not launched", i)
		}
		time.Sleep(time.Millisecond)
	}
}

func (p *fakeProcess) releaseAll() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, h := range p.handles {
		h.finish(model.ProcessResult{Activity: model.ActivityStopped}, nil)
	}
}

type fakeHandle struct {
	id       model.ProcessIdentity
	started  time.Time
	stopReq  chan struct{}
	stopping chan struct{}
	done     chan struct{}
	stopOnce sync.Once
	doneOnce sync.Once
	result   model.ProcessResult
	err      error
	output   atomic.Pointer[time.Time]
	// onStop, when set, is the result reported after RequestStop.
	onStop *model.ProcessResult
}

func newFakeHandle(pid int) *fakeHandle {
	return &fakeHandle{
		id:       model.ProcessIdentity{PID: pid, GroupID: pid, StartID: fmt.Sprintf("%d.000001", pid)},
		started:  time.Now().UTC(),
		stopReq:  make(chan struct{}),
		stopping: make(chan struct{}),
		done:     make(chan struct{}),
	}
}

func (f *fakeHandle) Identity() model.ProcessIdentity { return f.id }
func (f *fakeHandle) StartedAt() time.Time            { return f.started }
func (f *fakeHandle) LastOutputAt() *time.Time        { return f.output.Load() }
func (f *fakeHandle) Stopping() <-chan struct{}       { return f.stopping }
func (f *fakeHandle) Done() <-chan struct{}           { return f.done }

func (f *fakeHandle) RequestStop() {
	f.stopOnce.Do(func() {
		close(f.stopReq)
		close(f.stopping)
		res := model.ProcessResult{StopReason: model.StopRequested, Activity: model.ActivityStopped}
		if f.onStop != nil {
			res = *f.onStop
		}
		f.finish(res, nil)
	})
}

func (f *fakeHandle) exit(code int) {
	now := time.Now().UTC()
	f.finish(model.ProcessResult{ExitedAt: &now, ExitCode: &code, Activity: model.ActivityStopped}, nil)
}

func (f *fakeHandle) finish(res model.ProcessResult, err error) {
	f.doneOnce.Do(func() {
		f.result, f.err = res, err
		close(f.done)
	})
}

func (f *fakeHandle) Wait() (model.ProcessResult, error) {
	<-f.done
	return f.result, f.err
}

// waitForever keeps a fake child running until it is stopped.
func waitForever(*fakeHandle) {}
