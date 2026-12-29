package core

import (
	"context"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	modal "github.com/modal-labs/modal-client/go"
	pb "github.com/modal-labs/modal-client/go/proto/modal_proto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// meeting makes calls wait until enough of them are in progress together.
type meeting struct {
	need int
	full chan struct{}

	open sync.Once

	mu      sync.Mutex
	now     int
	highest int
}

func newMeeting(need int) *meeting { return &meeting{need: need, full: make(chan struct{})} }

func (m *meeting) enter() (leave func(), err error) {
	m.mu.Lock()
	m.now++
	m.highest = max(m.highest, m.now)
	if m.now == m.need {
		m.open.Do(func() { close(m.full) })
	}
	m.mu.Unlock()
	leave = func() { m.mu.Lock(); m.now--; m.mu.Unlock() }
	select {
	case <-m.full:
		return leave, nil
	case <-time.After(20 * time.Second):
		m.open.Do(func() { close(m.full) }) // one timeout is enough
		return leave, fmt.Errorf("never %d calls at once", m.need)
	}
}

func TestInParallelIsBounded(t *testing.T) {
	const n = 50
	m := newMeeting(ParallelCalls)
	var mu sync.Mutex
	calls := make([]int, n)
	InParallel(context.Background(), n, ParallelCalls, func(i int) error {
		leave, err := m.enter()
		defer leave()
		if err != nil {
			t.Error(err)
		}
		mu.Lock()
		calls[i]++
		mu.Unlock()
		return errors.New("must not stop the others")
	})
	if m.highest != ParallelCalls {
		t.Errorf("%d calls at once, want %d", m.highest, ParallelCalls)
	}
	for i, c := range calls {
		if c != 1 {
			t.Errorf("do(%d) called %d times", i, c)
		}
	}
}

func noThrottlePause(t *testing.T) {
	prev := throttlePause
	throttlePause = 0
	t.Cleanup(func() { throttlePause = prev })
}

// A server that takes only one call at a time must see no more failures than
// from a loop.
func TestInParallelGoesOnSeriallyWhenRefused(t *testing.T) {
	noThrottlePause(t)
	const n = 40
	var mu sync.Mutex
	inFlight, refused := 0, 0
	ok := make([]int, n)
	overlap := make(chan struct{})
	InParallel(context.Background(), n, ParallelCalls, func(i int) error {
		mu.Lock()
		if inFlight > 0 {
			refused++
			if refused == 1 {
				close(overlap)
			}
			mu.Unlock()
			return fmt.Errorf("wrapped: %w", status.Error(codes.ResourceExhausted, "slow down"))
		}
		inFlight++
		first := i == 0
		mu.Unlock()
		if first {
			select {
			case <-overlap:
			case <-time.After(20 * time.Second):
				t.Error("no second call at the same time")
			}
		}
		mu.Lock()
		inFlight--
		ok[i]++
		mu.Unlock()
		return nil
	})
	for i, c := range ok {
		if c != 1 {
			t.Errorf("do(%d) succeeded %d times, want once", i, c)
		}
	}
	if refused > ParallelCalls {
		t.Errorf("%d calls refused, want at most one per worker", refused)
	}
}

func TestInParallelDoesNotRepeatInALoopOfOne(t *testing.T) {
	calls := 0
	InParallel(context.Background(), 1, ParallelCalls, func(int) error {
		calls++
		return status.Error(codes.ResourceExhausted, "slow down")
	})
	if calls != 1 {
		t.Errorf("called %d times, want 1 as without InParallel", calls)
	}
}

// listServer lists sandboxes through both SDK backends and counts tag reads.
type listServer struct {
	fakeModalServer
	v2, v1    [][]string // pages
	v2Err     error      // after the last page
	v1Err     error
	tagsErr   map[string]error
	tagsEnter func() (leave func(), err error)
	// refuseOnce is the sandbox whose first tag read exceeds the rate limit.
	refuseOnce string

	mu    sync.Mutex
	reads map[string]int
}

func (s *listServer) SandboxListPage(_ context.Context, req *pb.SandboxListPageRequest) (*pb.SandboxListPageResponse, error) {
	at, _ := strconv.Atoi(req.GetPageToken())
	if at >= len(s.v2) {
		return &pb.SandboxListPageResponse{}, s.v2Err
	}
	var entries []*pb.SandboxEntry
	for _, id := range s.v2[at] {
		entries = append(entries, pb.SandboxEntry_builder{Sandbox: pb.SandboxInfo_builder{Id: id}.Build()}.Build())
	}
	return pb.SandboxListPageResponse_builder{Sandboxes: entries, NextPageToken: strconv.Itoa(at + 1)}.Build(), nil
}

func (s *listServer) SandboxList(_ context.Context, req *pb.SandboxListRequest) (*pb.SandboxListResponse, error) {
	// CreatedAt of a page is minus its number, starting with 1.
	at := int(-req.GetBeforeTimestamp())
	if at >= len(s.v1) {
		return &pb.SandboxListResponse{}, s.v1Err
	}
	var infos []*pb.SandboxInfo
	for _, id := range s.v1[at] {
		infos = append(infos, pb.SandboxInfo_builder{Id: id, CreatedAt: float64(-at - 1)}.Build())
	}
	return pb.SandboxListResponse_builder{Sandboxes: infos}.Build(), nil
}

func (s *listServer) SandboxTagsGet(_ context.Context, req *pb.SandboxTagsGetRequest) (*pb.SandboxTagsGetResponse, error) {
	id := req.GetSandboxId()
	s.mu.Lock()
	s.reads[id]++
	refuse := id == s.refuseOnce && s.reads[id] == 1
	s.mu.Unlock()
	if refuse {
		return nil, status.Error(codes.ResourceExhausted, "slow down")
	}
	if s.tagsEnter != nil {
		leave, err := s.tagsEnter()
		defer leave()
		if err != nil {
			return nil, status.Error(codes.FailedPrecondition, err.Error())
		}
	}
	if err := s.tagsErr[id]; err != nil {
		return nil, err
	}
	return pb.SandboxTagsGetResponse_builder{Tags: []*pb.SandboxTag{
		pb.SandboxTag_builder{TagName: TagBox, TagValue: "box-of-" + id}.Build(),
	}}.Build(), nil
}

func (s *listServer) SandboxTagsGetV2(ctx context.Context, req *pb.SandboxTagsGetRequest) (*pb.SandboxTagsGetResponse, error) {
	return s.SandboxTagsGet(ctx, req)
}

func (s *listServer) list(t *testing.T) (*SandboxListing, error) {
	t.Helper()
	s.reads = map[string]int{}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gs := grpc.NewServer()
	pb.RegisterModalClientServer(gs, s)
	go func() { _ = gs.Serve(ln) }()
	t.Cleanup(gs.Stop)
	t.Setenv("MODAL_CONFIG_PATH", filepath.Join(t.TempDir(), "absent.toml"))
	t.Setenv("MODAL_SERVER_URL", "http://"+ln.Addr().String())
	params := modal.ClientParams{TokenID: "ak-test", TokenSecret: "as-test"}
	client, err := newSDKClient(params, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	return (&modalSDKBackend{client: client, clientParams: params}).ListSandboxes(ctx, "modalbox", nil)
}

func sandboxIDs(prefix string, n int) []string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf("sb-%s%021d", prefix, i)
	}
	return ids
}

func TestListSandboxesReadsTagsInParallelAndKeepsTheOrder(t *testing.T) {
	v2, gpu := sandboxIDs("a", 20), sandboxIDs("b", 3)
	m := newMeeting(ParallelCalls)
	s := &listServer{
		v2: [][]string{v2[:12], v2[12:]},
		v1: [][]string{{v2[3], gpu[0]}, gpu[1:]},
		tagsErr: map[string]error{
			v2[1]:  status.Error(codes.PermissionDenied, "not one"),
			v2[2]:  status.Error(codes.PermissionDenied, "not two"),
			gpu[1]: status.Error(codes.PermissionDenied, "not three"),
		},
		tagsEnter: m.enter,
	}
	got, err := s.list(t)
	if err != nil || len(got.Warnings) > 0 {
		t.Fatalf("ListSandboxes = %v, warnings %v", err, got.Warnings)
	}
	var ids []string
	for _, sb := range got.Sandboxes {
		ids = append(ids, sb.SandboxID)
		want := s.tagsErr[sb.SandboxID]
		switch {
		case want == nil && (sb.TagsError != "" || sb.BoxName() != "box-of-"+sb.SandboxID):
			t.Errorf("%s has tags %v, error %q", sb.SandboxID, sb.Tags, sb.TagsError)
		case want != nil && (sb.Tags != nil || !strings.Contains(sb.TagsError, status.Convert(want).Message())):
			t.Errorf("%s has tags %v, error %q; want %v", sb.SandboxID, sb.Tags, sb.TagsError, want)
		}
	}
	if want := append(append([]string{}, v2...), gpu...); !reflect.DeepEqual(ids, want) {
		t.Errorf("listed %v\nwant   %v", ids, want)
	}
	for id, n := range s.reads {
		if n != 1 {
			t.Errorf("tags of %s read %d times", id, n)
		}
	}
	if m.highest != ParallelCalls {
		t.Errorf("%d tag reads at once, want %d", m.highest, ParallelCalls)
	}
}

func TestListSandboxesThatBreaksOff(t *testing.T) {
	denied := status.Error(codes.PermissionDenied, "no more pages")
	v2, gpu := sandboxIDs("a", 3), sandboxIDs("b", 2)

	s := &listServer{v2: [][]string{v2}, v1: [][]string{gpu}, v1Err: denied}
	got, err := s.list(t)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Sandboxes) != 5 || got.Sandboxes[4].BoxName() != "box-of-"+gpu[1] {
		t.Errorf("sandboxes before the failure = %+v, want all 5 with tags", got.Sandboxes)
	}
	if len(got.Warnings) != 1 || !strings.Contains(got.Warnings[0], "no more pages") {
		t.Errorf("warnings = %v", got.Warnings)
	}

	s = &listServer{v2: [][]string{v2}, v2Err: denied}
	if got, err := s.list(t); err == nil {
		t.Errorf("a broken V2 listing returned %+v and no error", got)
	}
}

func TestListSandboxesReadsRefusedTagsAgain(t *testing.T) {
	noThrottlePause(t)
	ids := sandboxIDs("a", 30)
	s := &listServer{v2: [][]string{ids}, refuseOnce: ids[0]}
	got, err := s.list(t)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Sandboxes) != len(ids) {
		t.Errorf("%d sandboxes, want %d", len(got.Sandboxes), len(ids))
	}
	for _, sb := range got.Sandboxes {
		if sb.TagsError != "" {
			t.Errorf("%s: %s", sb.SandboxID, sb.TagsError)
		}
	}
	if s.reads[ids[0]] != 2 {
		t.Errorf("refused tags read %d times, want 2", s.reads[ids[0]])
	}
}
