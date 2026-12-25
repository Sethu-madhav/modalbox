package core

import (
	"context"
	"os"
	"sync"

	modal "github.com/modal-labs/modal-client/go"
	"google.golang.org/grpc"
)

// sdkEnvMu serializes the environment overrides in newSDKClient.
var sdkEnvMu sync.Mutex

// newSDKClient creates a Modal client that never resumes a paused persistent
// sandbox by itself, whatever the user's Modal configuration says. By default
// the SDK does so for every exec, snapshot and readiness check, so `modalbox ls`
// would wake each paused box, which then bills without modalbox knowing.
//
// The SDK reads this setting, and those in env, only from the environment or
// its unexported config type while a client is constructed. So the variables
// are set for that long and then restored.
//
// Call connectSDKClient instead: with several servers, which is the default, this
// blocks for up to 60 s and holds sdkEnvMu.
func newSDKClient(params modal.ClientParams, env map[string]string) (*modal.Client, error) {
	sdkEnvMu.Lock()
	defer sdkEnvMu.Unlock()
	overrides := map[string]string{"MODAL_SANDBOX_EXPLICIT_RESUME": "1"}
	for name, value := range env {
		overrides[name] = value
	}
	for name, value := range overrides {
		prev, had := os.LookupEnv(name)
		if err := os.Setenv(name, value); err != nil {
			return nil, err
		}
		defer func() {
			if had {
				_ = os.Setenv(name, prev)
			} else {
				_ = os.Unsetenv(name)
			}
		}()
	}
	params.GRPCUnaryInterceptors = append([]grpc.UnaryClientInterceptor{answerProbe, noteCreatedSandbox}, params.GRPCUnaryInterceptors...)
	return modal.NewClientWithOptions(&params)
}

type createdSandboxKey struct{}

// createdSandbox is where noteCreatedSandbox puts the ID of a persistent
// sandbox that a call with this context created.
type createdSandbox struct {
	mu sync.Mutex
	id string
}

func (c *createdSandbox) get() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.id
}

func withCreatedSandbox(ctx context.Context) (context.Context, *createdSandbox) {
	c := &createdSandbox{}
	return context.WithValue(ctx, createdSandboxKey{}, c), c
}

// noteCreatedSandbox records the ID of a persistent sandbox as soon as Modal
// has created it. Sandboxes.Create then still waits for the sandbox to start,
// and if that fails or is interrupted, it returns no handle and mostly not even
// the ID, although the sandbox may be running.
func noteCreatedSandbox(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	err := invoker(ctx, method, req, reply, cc, opts...)
	if err != nil || method != "/modal.client.ModalClient/SxSandboxCreate" {
		return err
	}
	created, _ := ctx.Value(createdSandboxKey{}).(*createdSandbox)
	if resp, ok := reply.(interface{ GetSxId() string }); ok && created != nil {
		created.mu.Lock()
		created.id = resp.GetSxId()
		created.mu.Unlock()
	}
	return nil
}
