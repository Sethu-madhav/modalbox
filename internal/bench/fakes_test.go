package bench

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/timing"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

// eventLog is shared by the fakes so tests can assert cross-component order.
type eventLog struct {
	mu     sync.Mutex
	events []string
}

func (l *eventLog) add(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, fmt.Sprintf(format, args...))
}

func (l *eventLog) list() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.events...)
}

func (l *eventLog) count(prefix string) int {
	n := 0
	for _, e := range l.list() {
		if strings.HasPrefix(e, prefix) {
			n++
		}
	}
	return n
}

func (l *eventLog) index(prefix string) int {
	for i, e := range l.list() {
		if strings.HasPrefix(e, prefix) {
			return i
		}
	}
	return -1
}

// fakeStore is an in-memory types.Store.
type fakeStore struct {
	mu        sync.Mutex
	boxes     map[string]*types.Box
	createErr error
	deleteErr error
	log       *eventLog
}

func newFakeStore(log *eventLog) *fakeStore {
	return &fakeStore{boxes: map[string]*types.Box{}, log: log}
}

func cloneBox(b *types.Box) *types.Box {
	if b == nil {
		return nil
	}
	c := *b
	return &c
}

func (s *fakeStore) CreateBox(_ context.Context, box *types.Box) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.log.add("store.CreateBox %s", box.Name)
	if s.createErr != nil {
		return s.createErr
	}
	if _, ok := s.boxes[box.Name]; ok {
		return types.ErrBoxExists
	}
	s.boxes[box.Name] = cloneBox(box)
	return nil
}

func (s *fakeStore) GetBox(_ context.Context, name string) (*types.Box, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.boxes[name]
	if !ok {
		return nil, types.ErrBoxNotFound
	}
	return cloneBox(b), nil
}

func (s *fakeStore) ListBoxes(context.Context) ([]*types.Box, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*types.Box, 0, len(s.boxes))
	for _, b := range s.boxes {
		out = append(out, cloneBox(b))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (s *fakeStore) UpdateBox(_ context.Context, box *types.Box) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.log.add("store.UpdateBox %s %s", box.Name, box.Status)
	if _, ok := s.boxes[box.Name]; !ok {
		return types.ErrBoxNotFound
	}
	s.boxes[box.Name] = cloneBox(box)
	return nil
}

func (s *fakeStore) UpdateBoxStatus(_ context.Context, name string, status types.BoxStatus, lastActive time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.boxes[name]
	if !ok {
		return types.ErrBoxNotFound
	}
	b.Status = status
	b.LastActiveAt = lastActive
	return nil
}

func (s *fakeStore) DeleteBox(_ context.Context, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.log.add("store.DeleteBox %s", name)
	if s.deleteErr != nil {
		return s.deleteErr
	}
	if _, ok := s.boxes[name]; !ok {
		return types.ErrBoxNotFound
	}
	delete(s.boxes, name)
	return nil
}

func (s *fakeStore) set(box *types.Box) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.boxes[box.Name] = cloneBox(box)
}

func (s *fakeStore) len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.boxes)
}

func (s *fakeStore) CreateSnapshot(context.Context, *types.Snapshot) error { return nil }
func (s *fakeStore) GetSnapshot(context.Context, string) (*types.Snapshot, error) {
	return nil, types.ErrSnapshotNotFound
}
func (s *fakeStore) ListSnapshots(context.Context, string) ([]*types.Snapshot, error) {
	return nil, nil
}
func (s *fakeStore) DeleteSnapshot(context.Context, string) error { return nil }
func (s *fakeStore) LogEvent(context.Context, string, types.EventType, string) error {
	return nil
}
func (s *fakeStore) ListEvents(context.Context, string, int) ([]*types.Event, error) {
	return nil, nil
}
func (s *fakeStore) Close() error { return nil }

// terminateCall records what Terminate saw.
type terminateCall struct {
	box         types.Box
	ctxErr      error
	hasDeadline bool
	hasRecorder bool
}

// deleteImageCall records what DeleteImage saw.
type deleteImageCall struct {
	imageID     string
	ctxErr      error
	hasDeadline bool
}

var _ types.ImageDeleter = (*fakeLifecycle)(nil)

// fakeLifecycle is a types.LifecycleClient that records sub-phases into the
// context recorder like the real client.
type fakeLifecycle struct {
	mu             sync.Mutex
	log            *eventLog
	sandboxPfx     string // "sx-" (persistent) or "sb-" (snapshot)
	created        int
	authErr        error
	createErr      error // returned together with a box (a half-created sandbox)
	pauseErr       error
	onPause        func() // runs when Pause is called
	terminateErr   error
	deleteImageErr error
	terminates     []terminateCall
	deletedImages  []deleteImageCall
}

func newFakeLifecycle(log *eventLog) *fakeLifecycle {
	return &fakeLifecycle{log: log, sandboxPfx: "sx-"}
}

func (f *fakeLifecycle) CheckAuth(ctx context.Context) error {
	f.log.add("lc.CheckAuth")
	timing.FromContext(ctx).Add("auth.check_app", msd(40))
	return f.authErr
}

func (f *fakeLifecycle) Create(ctx context.Context, opts types.CreateOpts) (*types.Box, error) {
	f.mu.Lock()
	f.created++
	id := fmt.Sprintf("%s%d", f.sandboxPfx, f.created)
	f.mu.Unlock()
	f.log.add("lc.Create %s", opts.Name)
	rec := timing.FromContext(ctx)
	rec.Add("create.sandbox", msd(3000))
	rec.Add("create.bootstrap", msd(1000))
	box := &types.Box{
		Name:      opts.Name,
		SandboxID: id,
		Profile:   opts.Profile,
		Runtime:   opts.Runtime,
		IdleSecs:  opts.IdleSecs,
		Status:    types.StatusRunning,
	}
	if f.createErr != nil {
		return box, f.createErr
	}
	return box, nil
}

func (f *fakeLifecycle) EnsureRunning(_ context.Context, box *types.Box) (*types.Box, error) {
	return box, nil
}

func (f *fakeLifecycle) Pause(ctx context.Context, box *types.Box) (*types.Box, error) {
	f.log.add("lc.Pause %s %s", box.Name, box.SandboxID)
	if f.onPause != nil {
		f.onPause()
	}
	timing.FromContext(ctx).Add("pause.rpc", msd(700))
	if f.pauseErr != nil {
		return nil, f.pauseErr
	}
	out := cloneBox(box)
	out.Status = types.StatusPaused
	if !out.IsPersistent() {
		out.SnapshotImageID = "im-pause-" + out.SandboxID
	}
	return out, nil
}

func (f *fakeLifecycle) Snapshot(context.Context, *types.Box) (string, error) { return "", nil }

func (f *fakeLifecycle) Terminate(ctx context.Context, box *types.Box) error {
	_, hasDeadline := ctx.Deadline()
	f.mu.Lock()
	f.terminates = append(f.terminates, terminateCall{
		box:         *box,
		ctxErr:      ctx.Err(),
		hasDeadline: hasDeadline,
		hasRecorder: timing.FromContext(ctx) != nil,
	})
	f.mu.Unlock()
	f.log.add("lc.Terminate %s %s", box.Name, box.SandboxID)
	timing.FromContext(ctx).Add("terminate.rpc", msd(200))
	return f.terminateErr
}

func (f *fakeLifecycle) terminateCalls() []terminateCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]terminateCall(nil), f.terminates...)
}

func (f *fakeLifecycle) DeleteImage(ctx context.Context, imageID string) error {
	_, hasDeadline := ctx.Deadline()
	f.mu.Lock()
	f.deletedImages = append(f.deletedImages, deleteImageCall{
		imageID:     imageID,
		ctxErr:      ctx.Err(),
		hasDeadline: hasDeadline,
	})
	f.mu.Unlock()
	f.log.add("lc.DeleteImage %s", imageID)
	return f.deleteImageErr
}

func (f *fakeLifecycle) deleteImageCalls() []deleteImageCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]deleteImageCall(nil), f.deletedImages...)
}

func (f *fakeLifecycle) ExecStream(context.Context, *types.Box, []string, *types.ExecOpts) (*types.ExecPipes, error) {
	return nil, errors.New("not implemented")
}
func (f *fakeLifecycle) RefreshStatus(context.Context, *types.Box) (types.BoxStatus, error) {
	return types.StatusRunning, nil
}
func (f *fakeLifecycle) TunnelURL(context.Context, *types.Box) (string, error) { return "", nil }

// fakeDriver simulates the SSH side. Connect consults the store: a paused box
// is "woken" (status running, and for snapshot-backed boxes a new sandbox ID,
// just like the ssh-proxy child would write to state.db).
type fakeDriver struct {
	log    *eventLog
	store  *fakeStore
	mux    bool
	failOn map[string]error // op name -> error
	// hook runs at the start of every op; it may cancel contexts or panic.
	hook func(op string, n int)
	// hangWake makes the wake connect block until its context ends, like a
	// wake that never finishes.
	hangWake bool
	calls    map[string]int
	remote   map[string][]byte
	corrupt  bool
	master   string
}

func newFakeDriver(log *eventLog, store *fakeStore) *fakeDriver {
	return &fakeDriver{
		log:    log,
		store:  store,
		mux:    true,
		failOn: map[string]error{},
		calls:  map[string]int{},
		remote: map[string][]byte{},
	}
}

func (d *fakeDriver) begin(op string) error {
	d.calls[op]++
	d.log.add("drv.%s", op)
	if d.hook != nil {
		d.hook(op, d.calls[op])
	}
	return d.failOn[op]
}

func (d *fakeDriver) PublicKey() string  { return "ssh-ed25519 AAAAfake bench" }
func (d *fakeDriver) MuxSupported() bool { return d.mux }

func (d *fakeDriver) Connect(ctx context.Context, host string) (time.Duration, []timing.Phase, error) {
	box, err := d.store.GetBox(ctx, types.NormalizeBoxName(host))
	if err != nil {
		return 0, nil, err
	}
	if box.Status == types.StatusPaused {
		if err := d.begin("Connect.wake"); err != nil {
			return 0, nil, err
		}
		if d.hangWake {
			<-ctx.Done()
		}
		if ctx.Err() != nil {
			return 0, nil, ctx.Err()
		}
		box.Status = types.StatusRunning
		if !box.IsPersistent() {
			box.SandboxID = "sb-recreated"
		}
		d.store.set(box)
		return msd(6000), []timing.Phase{
			{Name: "proxy.init", MS: 100},
			{Name: "ensure.resume", MS: 4000},
			{Name: "ensure.wait_ready", MS: 900},
			{Name: "proxy.wake", MS: 5000},
			{Name: "proxy.exec_start", MS: 50},
			{Name: "proxy.first_byte", MS: 30},
		}, nil
	}
	if err := d.begin("Connect"); err != nil {
		return 0, nil, err
	}
	if ctx.Err() != nil {
		return 0, nil, ctx.Err()
	}
	return msd(1000), []timing.Phase{
		{Name: "proxy.init", MS: 100},
		{Name: "ensure.ready_check", MS: 150},
		{Name: "proxy.wake", MS: 200},
		{Name: "proxy.exec_start", MS: 50},
		{Name: "proxy.first_byte", MS: 30},
	}, nil
}

func (d *fakeDriver) OpenMaster(_ context.Context, host string) error {
	if err := d.begin("OpenMaster"); err != nil {
		return err
	}
	d.master = host
	return nil
}

func (d *fakeDriver) CloseMaster(_ context.Context, _ string) error {
	if d.master == "" {
		return nil
	}
	d.master = ""
	d.log.add("drv.CloseMaster")
	return nil
}

func (d *fakeDriver) Exec(ctx context.Context, _ string) (time.Duration, error) {
	if err := d.begin("Exec"); err != nil {
		return 0, err
	}
	return msd(40), ctx.Err()
}

func (d *fakeDriver) RoundTrips(ctx context.Context, _ string, n int) ([]time.Duration, error) {
	if err := d.begin("RoundTrips"); err != nil {
		return nil, err
	}
	out := make([]time.Duration, n)
	for i := range out {
		out[i] = msd(float64(20 + i))
	}
	return out, ctx.Err()
}

func (d *fakeDriver) Upload(_ context.Context, _, localPath, remotePath string) (time.Duration, error) {
	if err := d.begin("Upload"); err != nil {
		return 0, err
	}
	data, err := os.ReadFile(localPath)
	if err != nil {
		return 0, err
	}
	d.remote[remotePath] = data
	return 2 * time.Second, nil
}

func (d *fakeDriver) Download(_ context.Context, _, remotePath, localPath string) (time.Duration, error) {
	if err := d.begin("Download"); err != nil {
		return 0, err
	}
	data, ok := d.remote[remotePath]
	if !ok {
		return 0, fmt.Errorf("no such remote file %s", remotePath)
	}
	if d.corrupt {
		data = append([]byte{data[0] ^ 0xff}, data[1:]...)
	}
	return time.Second, os.WriteFile(localPath, data, 0o600)
}

func (d *fakeDriver) Close() error { return nil }
