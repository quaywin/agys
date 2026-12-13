package acpproxy

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/quaywin/agys/pkg/mcp"
	"github.com/quaywin/agys/pkg/profile"
)

// Backend represents an active ACP backend connection bound to a single agys profile.
type Backend interface {
	Profile() string
	Call(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *RPCError, error)
	Notify(method string, params json.RawMessage) error
	Respond(id json.RawMessage, result json.RawMessage, rpcErr *RPCError) error
	Close() error
	Done() <-chan struct{}
}

// BackendFactory constructs and starts an ACP backend for the given profile.
type BackendFactory func(ctx context.Context, profileName string, passThroughArgs []string, onServerMsg func(profileName string, msg *RPCMessage)) (Backend, error)

type callResponse struct {
	result json.RawMessage
	rpcErr *RPCError
	err    error
}

// ProcessBackend runs `agy acp` as an isolated child process for a single profile.
type ProcessBackend struct {
	profileName          string
	profileDir           string
	expectedRefreshToken string

	cmd       *exec.Cmd
	cancel    context.CancelFunc
	stdinPipe io.WriteCloser
	writer    *jsonWriter

	onServerMsg func(profileName string, msg *RPCMessage)

	nextID    atomic.Int64
	pendingMu sync.Mutex
	pending   map[string]chan callResponse

	done      chan struct{}
	closeOnce sync.Once
	stderr    io.Writer
}

// NewProcessBackend prepares profile isolation and starts an `agy acp` child process.
func NewProcessBackend(ctx context.Context, profileName string, passThroughArgs []string, onServerMsg func(profileName string, msg *RPCMessage)) (Backend, error) {
	return newProcessBackendWithStderr(ctx, profileName, passThroughArgs, os.Stderr, onServerMsg)
}

var acpSyncTrustedOnce sync.Once

func newProcessBackendWithStderr(ctx context.Context, profileName string, passThroughArgs []string, stderr io.Writer, onServerMsg func(profileName string, msg *RPCMessage)) (*ProcessBackend, error) {
	profileDir, err := profile.GetProfileDir(profileName)
	if err != nil {
		return nil, err
	}

	_ = profile.SyncAllTokenLocations(profileDir)
	_ = profile.EnsureOnboardingCompleted(profileDir)
	mcp.MergeSharedMcpForLaunch(profileDir)

	var expectedRefreshToken string
	if initTok, readErr := profile.ReadToken(profileName); readErr == nil && initTok != nil {
		expectedRefreshToken = initTok.Token.RefreshToken
	}

	procCtx, cancel := context.WithCancel(context.Background())
	if ctx != nil {
		go func() {
			select {
			case <-ctx.Done():
				cancel()
			case <-procCtx.Done():
			}
		}()
	}

	agyArgs := append([]string{"acp"}, passThroughArgs...)
	cmd := profile.BuildACPCmdContext(procCtx, profileDir, agyArgs...)
	// BuildACPCmdContext wires os.Stdin/os.Stdout for interactive runs; detach them so pipes can be attached.
	cmd.Stdin = nil
	cmd.Stdout = nil
	if stderr != nil {
		cmd.Stderr = stderr
	}

	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("failed to attach stdin pipe for profile %q: %w", profileName, err)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdinPipe.Close()
		cancel()
		return nil, fmt.Errorf("failed to attach stdout pipe for profile %q: %w", profileName, err)
	}

	if err := cmd.Start(); err != nil {
		_ = stdinPipe.Close()
		cancel()
		return nil, fmt.Errorf("failed to start agy acp for profile %q: %w", profileName, err)
	}

	// Non-critical housekeeping runs in background while `agy acp` boots its language server.
	go func(pName, pDir string) {
		acpSyncTrustedOnce.Do(func() {
			_ = profile.SyncTrustedWorkspaces()
		})
		profile.ArmTokenKeepAlive(pName)
		_ = profile.EnsureGlobalSkills(pDir)
		profile.CleanStaleProfileBinaries(pDir)
	}(profileName, profileDir)

	pb := &ProcessBackend{
		profileName:          profileName,
		profileDir:           profileDir,
		expectedRefreshToken: expectedRefreshToken,
		cmd:                  cmd,
		cancel:               cancel,
		stdinPipe:            stdinPipe,
		writer:               newJSONWriter(stdinPipe),
		onServerMsg:          onServerMsg,
		pending:              make(map[string]chan callResponse),
		done:                 make(chan struct{}),
		stderr:               stderr,
	}

	go pb.readLoop(stdoutPipe)
	return pb, nil
}

func (pb *ProcessBackend) Profile() string {
	return pb.profileName
}

func (pb *ProcessBackend) Done() <-chan struct{} {
	return pb.done
}

func (pb *ProcessBackend) readLoop(stdout io.Reader) {
	defer pb.cancel()
	reader := bufio.NewReaderSize(stdout, 64*1024)
	for {
		line, err := readLine(reader)
		if len(line) > 0 {
			var msg RPCMessage
			if uErr := json.Unmarshal(line, &msg); uErr != nil {
				if pb.stderr != nil {
					fmt.Fprintf(pb.stderr, "[agys-acp] ignoring malformed JSON from backend %q: %v\n", pb.profileName, uErr)
				}
			} else {
				pb.dispatchIncoming(&msg)
			}
		}
		if err != nil {
			break
		}
	}

	waitErr := pb.cmd.Wait()
	pb.failAllPending(waitErr)
	close(pb.done)
}

func (pb *ProcessBackend) dispatchIncoming(msg *RPCMessage) {
	idKey := canonicalIDKey(msg.ID)
	// Response to a proxy-initiated Call
	if idKey != "" && msg.Method == "" {
		pb.pendingMu.Lock()
		ch, ok := pb.pending[idKey]
		if ok {
			delete(pb.pending, idKey)
		}
		pb.pendingMu.Unlock()

		if ok {
			ch <- callResponse{
				result: msg.Result,
				rpcErr: msg.Error,
			}
		}
		return
	}

	// Notification or server-initiated request
	if pb.onServerMsg != nil {
		pb.onServerMsg(pb.profileName, msg)
	}
}

func (pb *ProcessBackend) failAllPending(waitErr error) {
	errMsg := errors.New("backend process exited")
	if waitErr != nil {
		errMsg = fmt.Errorf("backend process exited: %w", waitErr)
	}

	pb.pendingMu.Lock()
	pending := pb.pending
	pb.pending = make(map[string]chan callResponse)
	pb.pendingMu.Unlock()

	for _, ch := range pending {
		ch <- callResponse{err: errMsg}
	}
}

func (pb *ProcessBackend) Call(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *RPCError, error) {
	select {
	case <-pb.done:
		return nil, nil, fmt.Errorf("backend %q is closed", pb.profileName)
	default:
	}

	idNum := pb.nextID.Add(1)
	rawID := json.RawMessage(strconv.FormatInt(idNum, 10))
	idKey := canonicalIDKey(rawID)

	ch := make(chan callResponse, 1)
	pb.pendingMu.Lock()
	select {
	case <-pb.done:
		pb.pendingMu.Unlock()
		return nil, nil, fmt.Errorf("backend %q is closed", pb.profileName)
	default:
		pb.pending[idKey] = ch
	}
	pb.pendingMu.Unlock()

	req := &RPCMessage{
		JSONRPC: "2.0",
		ID:      rawID,
		Method:  method,
		Params:  params,
	}
	if err := pb.writer.WriteMessage(req); err != nil {
		pb.pendingMu.Lock()
		delete(pb.pending, idKey)
		pb.pendingMu.Unlock()
		return nil, nil, err
	}

	select {
	case resp := <-ch:
		return resp.result, resp.rpcErr, resp.err
	case <-pb.done:
		return nil, nil, fmt.Errorf("backend %q exited during %s", pb.profileName, method)
	case <-ctx.Done():
		pb.pendingMu.Lock()
		delete(pb.pending, idKey)
		pb.pendingMu.Unlock()
		return nil, nil, ctx.Err()
	}
}

func (pb *ProcessBackend) Notify(method string, params json.RawMessage) error {
	select {
	case <-pb.done:
		return fmt.Errorf("backend %q is closed", pb.profileName)
	default:
	}
	return pb.writer.WriteMessage(&RPCMessage{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	})
}

func (pb *ProcessBackend) Respond(id json.RawMessage, result json.RawMessage, rpcErr *RPCError) error {
	select {
	case <-pb.done:
		return fmt.Errorf("backend %q is closed", pb.profileName)
	default:
	}
	return pb.writer.WriteMessage(&RPCMessage{
		JSONRPC: "2.0",
		ID:      id,
		Result:  result,
		Error:   rpcErr,
	})
}

func (pb *ProcessBackend) Close() error {
	pb.closeOnce.Do(func() {
		_ = pb.stdinPipe.Close()

		select {
		case <-pb.done:
		case <-time.After(2 * time.Second):
			pb.cancel()
			if pb.cmd.Process != nil {
				_ = pb.cmd.Process.Kill()
			}
			select {
			case <-pb.done:
			case <-time.After(1 * time.Second):
			}
		}
		pb.cancel()

		profile.SyncKeychainTokenToDisk(pb.profileDir, pb.expectedRefreshToken)
	})
	return nil
}
