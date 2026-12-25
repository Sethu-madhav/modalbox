package core

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"strings"
	"sync"
	"time"

	modal "github.com/modal-labs/modal-client/go"
	pb "github.com/modal-labs/modal-client/go/proto/modal_proto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/status"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

// patience is how long a caller waits for a connection to Modal. It says nothing
// about the requests that follow.
type patience int

const (
	// patient tries for as long as the SDK does. It is for everything that
	// creates, changes or removes a sandbox.
	patient patience = iota
	// brief is for callers that can do without an answer. It also gives up as
	// soon as every server has failed once.
	brief
)

// connectLimits says how to try. An attempt keeps the ones it started with.
type connectLimits struct {
	total     time.Duration
	headStart time.Duration // that each server gets over the next
	redial    time.Duration // the longest pause between two attempts at a server
	failFast  bool          // give up when every server has failed once
}

// The minute and the head start are the SDK's own. In 6 s, the second server has
// 3 s left if the first does not answer: several round trips of 300 ms and one
// lost packet. gRPC's pauses would grow to 17 s within the minute, and a network
// that is back would be noticed late.
var limitsFor = map[patience]connectLimits{
	patient: {total: 60 * time.Second, headStart: 3 * time.Second, redial: 5 * time.Second},
	brief:   {total: 6 * time.Second, headStart: 3 * time.Second, redial: 5 * time.Second, failFast: true},
}

// connectSDKClient creates a Modal client and waits until it is connected, but
// not longer than ctx and limits allow.
//
// The SDK does the same if it has several servers, as it has by default, but its
// constructor takes no context. It blocks for 60 s when no server can be reached,
// even if every attempt fails at once, and newSDKClient holds sdkEnvMu all that
// time. With one server the constructor returns immediately. So this creates one
// client per server and chooses between them by the SDK's rules: each server
// starts when the one before it has failed, or after its head start.
func connectSDKClient(ctx context.Context, params modal.ClientParams, env map[string]string, limits connectLimits) (*modal.Client, error) {
	servers, err := sdkServers(params, env)
	if err != nil {
		return nil, err
	}
	if len(servers) == 1 && !limits.failFast {
		return newSDKClient(params, env) // as in the SDK, the first request connects
	}

	dialCtx, cancel := context.WithTimeout(ctx, limits.total)
	defer cancel()

	type result struct {
		client *modal.Client
		err    error
	}
	results := make(chan result, len(servers))
	failed := make([]chan struct{}, len(servers))
	for i := range failed {
		failed[i] = make(chan struct{})
	}
	for i, server := range servers {
		go func() {
			markFailed := sync.OnceFunc(func() { close(failed[i]) })
			if i > 0 {
				select {
				case <-failed[i-1]:
				case <-time.After(time.Duration(i) * limits.headStart):
				case <-dialCtx.Done():
				}
			}
			client, err := connectServer(dialCtx, params, env, server, limits, markFailed)
			if err != nil {
				markFailed()
				err = fmt.Errorf("%s: %w", server, err)
			}
			results <- result{client, err}
		}()
	}

	var winner *modal.Client
	var errs []string
	for range servers {
		switch r := <-results; {
		case r.err != nil:
			errs = append(errs, r.err.Error())
		case winner == nil:
			winner = r.client
			cancel()
		default:
			r.client.Close()
		}
	}
	if winner != nil {
		return winner, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return nil, fmt.Errorf("%w (%s)", types.ErrModalUnreachable, strings.Join(errs, "; "))
}

// connectServer creates a client for one server and waits until it is connected.
// It calls failed when an attempt has failed, which means that no address of the
// server, or no proxy configured for it, could be used.
func connectServer(ctx context.Context, params modal.ClientParams, env map[string]string, server string, limits connectLimits, failed func()) (_ *modal.Client, err error) {
	if ctx.Err() != nil {
		return nil, errors.New("not tried")
	}
	if server == "" { // the SDK would take the default servers
		return nil, errors.New("empty server URL")
	}
	env = maps.Clone(env)
	if env == nil {
		env = map[string]string{}
	}
	env["MODAL_SERVER_URL"] = server
	client, err := newSDKClient(params, env)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			client.Close()
		}
	}()
	conn, err := sdkConn(client)
	if err != nil {
		return nil, err
	}

	started := time.Now()
	var reason error
	for {
		conn.Connect()
		state := conn.GetState()
		if state == connectivity.TransientFailure {
			failed()
			if reason == nil {
				reason = lastConnError(ctx, conn)
			}
			state = conn.GetState()
		}
		switch {
		case state == connectivity.Ready:
			return client, nil
		case state == connectivity.TransientFailure && limits.failFast && reason != nil:
			return nil, reason
		case ctx.Err() != nil:
			if reason == nil {
				reason = fmt.Errorf("no answer within %s", time.Since(started).Round(100*time.Millisecond))
			}
			return nil, reason
		}
		waitCtx, cancel := context.WithTimeout(ctx, limits.redial)
		changed := conn.WaitForStateChange(waitCtx, state)
		cancel()
		if !changed && state == connectivity.TransientFailure {
			conn.ResetConnectBackoff()
		}
	}
}

// sdkServers returns the servers that the SDK would use, from the environment,
// the user's .modal.toml or its default. It exposes them nowhere, so this reads
// its unexported field; TestSDKServers fails if an upgrade moves it.
func sdkServers(params modal.ClientParams, env map[string]string) ([]string, error) {
	params.ControlPlaneClient = pb.NewModalClientClient(nil) // connects to nothing
	client, err := newSDKClient(params, env)
	if err != nil {
		return nil, err
	}
	profile := reflect.ValueOf(client).Elem().FieldByName("profile")
	if profile.Kind() != reflect.Struct {
		return nil, errors.New("this version of the Modal SDK has no profile")
	}
	url := profile.FieldByName("ServerURL")
	if url.Kind() != reflect.String || url.String() == "" {
		return nil, errors.New("this version of the Modal SDK has no server URL")
	}
	servers := strings.Split(url.String(), ",")
	for i, s := range servers {
		servers[i] = strings.TrimSpace(s)
	}
	return servers, nil
}

type (
	findConnKey struct{}
	tryOnceKey  struct{}
)

// answerProbe is an interceptor that serves sdkConn and lastConnError. The SDK
// puts it last, after its own.
func answerProbe(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	if found, ok := ctx.Value(findConnKey{}).(chan *grpc.ClientConn); ok {
		select {
		case found <- cc:
		default:
		}
		return errors.New("not sent")
	}
	err := invoker(ctx, method, req, reply, cc, opts...)
	if err != nil && ctx.Value(tryOnceKey{}) != nil {
		return errors.New(status.Convert(err).Message()) // the SDK retries only gRPC errors
	}
	return err
}

// sdkConn returns the connection of client, which the SDK does not expose. The
// request that it makes for this ends in answerProbe and is never sent.
func sdkConn(client *modal.Client) (*grpc.ClientConn, error) {
	found := make(chan *grpc.ClientConn, 1)
	_, err := client.Environments.FromContext(context.WithValue(context.Background(), findConnKey{}, found))
	select {
	case conn := <-found:
		return conn, nil
	default:
		return nil, fmt.Errorf("find the connection of the Modal client: %w", err)
	}
}

// lastConnError returns why conn, whose last attempt failed, has no connection.
// gRPC tells only in the error of a request, which fails without being sent.
func lastConnError(ctx context.Context, conn *grpc.ClientConn) error {
	ctx, cancel := context.WithTimeout(context.WithValue(ctx, tryOnceKey{}, true), time.Second)
	defer cancel()
	_, err := pb.NewModalClientClient(conn).AuthTokenGet(ctx, &pb.AuthTokenGetRequest{})
	if err == nil {
		return nil
	}
	msg := strings.TrimPrefix(err.Error(), "last connection error: ")
	if _, dialErr, ok := strings.Cut(msg, "Error while dialing: "); ok {
		msg = strings.TrimSuffix(dialErr, `"`)
	}
	// gRPC does not treat an unknown host as an error of the lookup.
	msg = strings.Replace(msg, "produced zero addresses", "no address found for the host name", 1)
	return errors.New(msg)
}

// connectAttempt is a connection being made for all callers that wait for it.
type connectAttempt struct {
	cancel  context.CancelFunc
	waiting int           // guarded by ModalClient.backendMu
	done    chan struct{} // closed when the attempt is over
	err     error         // valid once done is closed
}

// connectBackend returns the connection to Modal, and makes one if there is none.
//
// Callers with the same patience that wait at the same time share one attempt and
// its result, so that a run with many sandboxes fails once and not once for each.
// The attempt ends when the last of them has gone. A failure is not kept: the
// next caller tries again.
func (c *ModalClient) connectBackend(ctx context.Context, p patience) (sandboxBackend, error) {
	c.backendMu.Lock()
	defer c.backendMu.Unlock()

	if c.backend != nil {
		return c.backend, nil
	}
	params, err := c.clientParams()
	if err != nil {
		return nil, err
	}
	if ctx.Err() != nil {
		return nil, fmt.Errorf("connect to Modal: %w", ctx.Err())
	}

	a := c.connecting[p]
	if a == nil {
		a = c.startConnecting(ctx, params, p)
	}
	a.waiting++
	c.backendMu.Unlock()
	select {
	case <-a.done:
		err = a.err
	case <-ctx.Done():
		err = fmt.Errorf("connect to Modal: %w", ctx.Err())
	}
	c.backendMu.Lock()
	if a.waiting--; a.waiting == 0 {
		c.stopConnecting(p, a)
	}
	if c.backend != nil { // from this attempt, or from one with other patience
		return c.backend, nil
	}
	if err == nil { // connected, but closed since
		err = errors.New("the Modal client was closed")
	}
	return nil, err
}

// startConnecting needs backendMu.
func (c *ModalClient) startConnecting(ctx context.Context, params modal.ClientParams, p patience) *connectAttempt {
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	a := &connectAttempt{cancel: cancel, done: make(chan struct{})}
	if c.connecting == nil {
		c.connecting = map[patience]*connectAttempt{}
	}
	c.connecting[p] = a
	limits := limitsFor[p]
	go func() {
		defer cancel()
		client, err := connectSDKClient(ctx, params, nil, limits)

		c.backendMu.Lock()
		defer c.backendMu.Unlock()
		current := c.connecting[p] == a
		switch {
		case err != nil:
			a.err = err
			if !errors.Is(err, types.ErrModalUnreachable) {
				a.err = fmt.Errorf("initialize modal sdk client: %w", err)
			}
		case current && c.backend == nil:
			c.backend = &modalSDKBackend{client: client, environment: params.Environment, clientParams: params}
			for other, waiting := range c.connecting {
				c.stopConnecting(other, waiting)
			}
		default: // too late
			client.Close()
		}
		c.stopConnecting(p, a)
		close(a.done)
	}()
	return a
}

// stopConnecting ends a. The next caller starts a new attempt. It needs backendMu.
func (c *ModalClient) stopConnecting(p patience, a *connectAttempt) {
	a.cancel()
	if c.connecting[p] == a {
		delete(c.connecting, p)
	}
}
