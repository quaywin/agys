package acpproxy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/quaywin/agys/pkg/profile"
)

const (
	quotaRefreshCooldown       = 45 * time.Second
	quotaErrorRetryCooldown    = 5 * time.Second
	quotaFetchTimeout          = 15 * time.Second
	oldSessionCloseWait        = 1 * time.Second
	autoResolveCacheTTL        = 30 * time.Second
	profileListCacheTTL        = 30 * time.Second
	fallbackQuotaLookupTimeout = 4 * time.Second
	maxQuotaFallbackHops       = 2
	maxEarlyNotifsPerSession   = 32
)

// Config configures an ACP multiplexing proxy instance.
type Config struct {
	InitialSelection string
	InitialResolved  string
	LockProfile      bool
	IdleTimeout      time.Duration
	PassThroughArgs  []string
	Catalog          ProfileCatalog
	Factory          BackendFactory
	InitCache        InitResultCache
	Stdin            io.Reader
	Stdout           io.Writer
	Stderr           io.Writer
}

type backendEntry struct {
	backend        Backend
	refCount       int
	inFlightCalls  int
	lastActivityAt time.Time
}

type backendSessionKey struct {
	profileName      string
	backendSessionID string
}

type serverReqRoute struct {
	profileName string
	originalID  json.RawMessage
}

type pendingSwitch struct {
	gen             uint64
	target          string
	cancel          context.CancelFunc
	done            chan struct{}
	err             error
	migratedProfile string
}

type sessionState struct {
	proxySessionID           string
	selection                string
	profileName              string
	backendSessionID         string
	boundBackend             Backend
	diskProfile              string
	diskSessionID            string
	newParams                map[string]json.RawMessage
	activeModel              string
	activeThoughtLevel       string
	activeMode               string
	autoApprove              bool
	quotaFallback            bool
	lastBackendConfigOptions json.RawMessage
	inFlightPrompts          int
	promptCancels            map[uint64]context.CancelFunc
	hasHistory               bool
	hibernated               bool
	deferringNotifs          bool
	switching                bool
	switchGen                uint64
	pending                  *pendingSwitch
	wakeDone                 chan struct{}
	lastSwitchErr            error
}

// Proxy multiplexes a single ACP client stdio connection across per-profile ACP backends
// while injecting and handling the agys_profile configOption dropdown.
type Proxy struct {
	cfg Config
	out *jsonWriter

	spawnMu sync.Mutex // Serializes backend creation + initialize replay without nesting WithKeychainLock.
	mu      sync.Mutex

	initParams       json.RawMessage
	initResult       json.RawMessage
	initDone         bool
	firstSessionUsed bool

	backends           map[string]*backendEntry
	sessions           map[string]*sessionState
	backendToProxy     map[backendSessionKey]string
	sessionOwners      map[string]string
	pendingServerReqs  map[string]serverReqRoute
	pendingCreateCount map[string]int
	earlyNotifs        map[backendSessionKey][]*RPCMessage

	lastRefreshAt    map[string]time.Time
	inFlightRefresh  map[string]int
	quotaCache       map[string]map[string]*QuotaSnapshot // modelName -> profileName -> snapshot
	cachedProfiles   []string
	cachedProfilesAt time.Time
	lastAutoProfile  string
	lastAutoAt       time.Time

	nextProxySID atomic.Int64
	nextSrvReqID atomic.Int64
	nextPromptID atomic.Uint64
	runCtx       context.Context
	bgWg         sync.WaitGroup
}

// New constructs a Proxy with sensible defaults for stdio, catalog, and backend factory.
func New(cfg Config) *Proxy {
	if cfg.Catalog == nil {
		cfg.Catalog = DefaultProfileCatalog{}
	}
	if cfg.Stderr == nil {
		cfg.Stderr = os.Stderr
	}
	if cfg.Factory == nil {
		if cfg.InitCache == nil {
			cfg.InitCache = NewDiskInitResultCache()
		}
		stderr := cfg.Stderr
		cfg.Factory = func(ctx context.Context, profileName string, passThroughArgs []string, onServerMsg func(string, *RPCMessage)) (Backend, error) {
			return newProcessBackendWithStderr(ctx, profileName, passThroughArgs, stderr, onServerMsg)
		}
	}
	if cfg.Stdin == nil {
		cfg.Stdin = os.Stdin
	}
	if cfg.Stdout == nil {
		cfg.Stdout = os.Stdout
	}
	if cfg.InitialSelection == "" {
		cfg.InitialSelection = cfg.InitialResolved
	}
	if cfg.InitialSelection == "" {
		cfg.InitialSelection = profile.AutoProfileKeyword
	}
	if cfg.LockProfile {
		if cfg.InitialResolved != "" {
			cfg.InitialSelection = cfg.InitialResolved
		} else if !profile.IsAuto(cfg.InitialSelection) {
			cfg.InitialResolved = cfg.InitialSelection
		}
	}

	var lastAutoProf string
	var lastAutoAt time.Time
	if profile.IsAuto(cfg.InitialSelection) && cfg.InitialResolved != "" {
		lastAutoProf = cfg.InitialResolved
		lastAutoAt = time.Now()
	}

	return &Proxy{
		cfg:                cfg,
		out:                newJSONWriter(cfg.Stdout),
		backends:           make(map[string]*backendEntry),
		sessions:           make(map[string]*sessionState),
		backendToProxy:     make(map[backendSessionKey]string),
		sessionOwners:      make(map[string]string),
		pendingServerReqs:  make(map[string]serverReqRoute),
		pendingCreateCount: make(map[string]int),
		earlyNotifs:        make(map[backendSessionKey][]*RPCMessage),
		lastRefreshAt:      make(map[string]time.Time),
		inFlightRefresh:    make(map[string]int),
		quotaCache:         make(map[string]map[string]*QuotaSnapshot),
		lastAutoProfile:    lastAutoProf,
		lastAutoAt:         lastAutoAt,
	}
}

// Run reads JSON-RPC messages from Stdin until EOF or ctx cancellation, multiplexing across backends.
func (p *Proxy) Run(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	p.mu.Lock()
	p.runCtx = runCtx
	p.mu.Unlock()

	type readResult struct {
		line []byte
		err  error
	}
	lines := make(chan readResult, 16)
	go func() {
		reader := bufio.NewReaderSize(p.cfg.Stdin, 64*1024)
		for {
			line, err := readLine(reader)
			lines <- readResult{line: line, err: err}
			if err != nil {
				close(lines)
				return
			}
		}
	}()

	var wg sync.WaitGroup
	var runErr error

	if p.cfg.IdleTimeout > 0 {
		sweepInterval := p.cfg.IdleTimeout / 2
		if sweepInterval > time.Minute {
			sweepInterval = time.Minute
		}
		if sweepInterval < 10*time.Millisecond {
			sweepInterval = 10 * time.Millisecond
		}
		p.bgWg.Add(1)
		go func() {
			defer p.bgWg.Done()
			ticker := time.NewTicker(sweepInterval)
			defer ticker.Stop()
			for {
				select {
				case <-runCtx.Done():
					return
				case <-ticker.C:
					p.hibernateIdleBackends()
				}
			}
		}()
	}

readLoop:
	for {
		select {
		case <-runCtx.Done():
			break readLoop
		case res, ok := <-lines:
			if !ok {
				break readLoop
			}
			if len(res.line) > 0 {
				var msg RPCMessage
				if err := json.Unmarshal(res.line, &msg); err != nil {
					p.logf("ignoring malformed JSON-RPC frame from client: %v", err)
				} else if msg.Method == "" && canonicalIDKey(msg.ID) != "" {
					// Client response to a server-initiated request must route immediately without blocking.
					p.handleClientResponse(&msg)
				} else if msg.Method == "initialize" {
					// Run initialize synchronously so initParams/initDone are ready before session/new.
					p.handleClientMessage(runCtx, &msg)
				} else {
					msgCopy := msg
					wg.Add(1)
					go func() {
						defer wg.Done()
						p.handleClientMessage(runCtx, &msgCopy)
					}()
				}
			}
			if res.err != nil {
				if !errors.Is(res.err, io.EOF) {
					runErr = res.err
				}
				break readLoop
			}
		}
	}

	cancel()
	waitWithTimeout(&wg, 2*time.Second)
	waitWithTimeout(&p.bgWg, 500*time.Millisecond)
	p.closeAllBackends()
	p.cleanupEmptySessions()

	return runErr
}

func waitWithTimeout(wg *sync.WaitGroup, timeout time.Duration) {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
	}
}

func (p *Proxy) logf(format string, args ...any) {
	if p.cfg.Stderr != nil {
		fmt.Fprintf(p.cfg.Stderr, "[agys-acp] "+format+"\n", args...)
	}
}

func (p *Proxy) sendError(id json.RawMessage, code int, message string) {
	if canonicalIDKey(id) == "" {
		return
	}
	_ = p.out.WriteMessage(&RPCMessage{
		JSONRPC: "2.0",
		ID:      id,
		Error: &RPCError{
			Code:    code,
			Message: message,
		},
	})
}

func (p *Proxy) sendResult(id json.RawMessage, result json.RawMessage) {
	if canonicalIDKey(id) == "" {
		return
	}
	_ = p.out.WriteMessage(&RPCMessage{
		JSONRPC: "2.0",
		ID:      id,
		Result:  result,
	})
}

func (p *Proxy) handleClientResponse(msg *RPCMessage) {
	idKey := canonicalIDKey(msg.ID)
	p.mu.Lock()
	route, ok := p.pendingServerReqs[idKey]
	if ok {
		delete(p.pendingServerReqs, idKey)
	}
	var backend Backend
	if ok {
		if entry, exists := p.backends[route.profileName]; exists {
			backend = entry.backend
		}
	}
	p.mu.Unlock()

	if !ok || backend == nil {
		return
	}
	_ = backend.Respond(route.originalID, msg.Result, msg.Error)
}

func (p *Proxy) handleClientMessage(ctx context.Context, msg *RPCMessage) {
	switch msg.Method {
	case "initialize":
		p.handleInitialize(ctx, msg)
	case "session/new":
		p.handleSessionNew(ctx, msg)
	case "session/list":
		p.handleSessionList(ctx, msg)
	case "session/load", "session/resume":
		p.handleSessionLoadOrResume(ctx, msg)
	case "session/fork":
		p.handleSessionFork(ctx, msg)
	case "session/set_config_option":
		p.handleSetConfigOption(ctx, msg)
	case "session/prompt":
		p.handleSessionPrompt(ctx, msg)
	case "session/close":
		p.handleSessionClose(ctx, msg)
	default:
		p.handlePassthrough(ctx, msg)
	}
}

func (p *Proxy) handleInitialize(ctx context.Context, msg *RPCMessage) {
	p.mu.Lock()
	p.initParams = append(json.RawMessage(nil), msg.Params...)
	target := p.cfg.InitialResolved
	p.mu.Unlock()

	var cacheKey string
	if p.cfg.InitCache != nil {
		cacheKey = buildInitCacheKey(p.cfg.PassThroughArgs, msg.Params)
		if cacheKey != "" {
			if cached, ok := p.cfg.InitCache.Load(cacheKey); ok && len(cached) > 0 {
				p.mu.Lock()
				p.initResult = append(json.RawMessage(nil), cached...)
				p.initDone = true
				p.mu.Unlock()
				p.sendResult(msg.ID, cached)
				return
			}
		}
	}

	if target == "" {
		resolved, err := p.resolveAutoCached(ctx)
		if err != nil {
			p.sendError(msg.ID, -32000, fmt.Sprintf("failed to resolve initial profile: %v", err))
			return
		}
		target = resolved
		p.mu.Lock()
		if p.cfg.InitialResolved == "" {
			p.cfg.InitialResolved = resolved
		}
		p.mu.Unlock()
	}

	backend, err := p.ensureBackend(ctx, target, false)
	if err != nil {
		p.sendError(msg.ID, -32000, err.Error())
		return
	}

	p.mu.Lock()
	res := p.initResult
	done := p.initDone
	p.mu.Unlock()

	if done && len(res) > 0 {
		p.sendResult(msg.ID, res)
		return
	}

	// ensureBackend already initializes newly spawned backends when initDone is true,
	// or we call initialize directly here on the very first backend.
	result, rpcErr, callErr := backend.Call(ctx, "initialize", msg.Params)
	if callErr != nil {
		p.sendError(msg.ID, -32000, callErr.Error())
		return
	}
	if rpcErr != nil {
		_ = p.out.WriteMessage(&RPCMessage{JSONRPC: "2.0", ID: msg.ID, Error: rpcErr})
		return
	}

	p.mu.Lock()
	p.initResult = append(json.RawMessage(nil), result...)
	p.initDone = true
	p.mu.Unlock()

	if p.cfg.InitCache != nil && cacheKey != "" {
		p.cfg.InitCache.Save(cacheKey, result)
	}

	p.sendResult(msg.ID, result)
}

func (p *Proxy) handlePassthrough(ctx context.Context, msg *RPCMessage) {
	proxySID := extractSessionID(msg.Params)
	if msg.Method == "session/cancel" && proxySID != "" {
		p.cancelSessionPrompts(proxySID)
	}
	var backend Backend
	var backendSID string
	var selection string
	var profileName string
	var model string
	var autoApprove, quotaFallback bool
	var trackProfile string
	var releaseCall func()

	if proxySID != "" {
		if msg.Method == "session/cancel" && canonicalIDKey(msg.ID) == "" {
			if snap := p.getSessionSnapshot(proxySID); snap != nil && snap.backendSessionID != "" && snap.boundBackend != nil {
				backendSID = snap.backendSessionID
				profileName = snap.profileName
				backend = p.getLiveBoundBackend(profileName, snap.boundBackend)
			}
		} else {
			snap, resolvedBackend, resolvedSID, endCall, resErr := p.acquireSessionBackendCall(ctx, proxySID)
			if resErr != nil {
				if msg.Method == "session/cancel" {
					p.sendResult(msg.ID, json.RawMessage("{}"))
					return
				}
				p.sendError(msg.ID, -32000, resErr.Error())
				return
			}
			backend = resolvedBackend
			backendSID = resolvedSID
			selection = snap.selection
			profileName = snap.profileName
			model = snap.activeModel
			autoApprove = snap.autoApprove
			quotaFallback = snap.quotaFallback
			trackProfile = profileName
			releaseCall = endCall
		}
	}
	if releaseCall != nil {
		defer releaseCall()
	}
	if msg.Method == "session/cancel" && proxySID != "" && (backend == nil || backendSID == "") {
		if canonicalIDKey(msg.ID) != "" {
			p.sendResult(msg.ID, json.RawMessage("{}"))
		}
		return
	}
	if backend == nil {
		if b, pName := p.getAnyBackendWithProfile(); b != nil {
			backend = b
			trackProfile = pName
			if p.beginBackendCall(pName, b) {
				defer p.endBackendCall(pName, b)
			}
		}
	}
	if backend == nil {
		p.mu.Lock()
		target := p.cfg.InitialResolved
		p.mu.Unlock()
		if target == "" {
			target, _ = p.resolveAutoCached(ctx)
		}
		if target != "" {
			if b, bErr := p.ensureBackendWithOptions(ctx, target, false, true); bErr == nil {
				backend = b
				trackProfile = target
				defer p.endBackendCall(target, b)
			}
		}
	}
	if backend == nil {
		p.sendError(msg.ID, -32000, "no active ACP backend")
		return
	}

	params := msg.Params
	if proxySID != "" && backendSID != "" {
		params = rewriteSessionID(params, proxySID, backendSID)
	}

	if canonicalIDKey(msg.ID) == "" {
		p.touchBackend(trackProfile)
		_ = backend.Notify(msg.Method, params)
		return
	}

	result, rpcErr, callErr := backend.Call(ctx, msg.Method, params)
	if callErr != nil {
		p.sendError(msg.ID, -32000, callErr.Error())
		return
	}
	if rpcErr != nil {
		_ = p.out.WriteMessage(&RPCMessage{JSONRPC: "2.0", ID: msg.ID, Error: rpcErr})
		return
	}

	if proxySID != "" && backendSID != "" && len(result) > 0 {
		if msg.Method == "session/set_mode" || msg.Method == "session/set_model" {
			var legacyReq struct {
				ModeID  string `json:"modeId"`
				ModelID string `json:"modelId"`
			}
			if json.Unmarshal(msg.Params, &legacyReq) == nil {
				var modelChanged bool
				p.mu.Lock()
				if cur, ok := p.sessions[proxySID]; ok {
					if msg.Method == "session/set_mode" && legacyReq.ModeID != "" {
						cur.activeMode = legacyReq.ModeID
					}
					if msg.Method == "session/set_model" && legacyReq.ModelID != "" && legacyReq.ModelID != cur.activeModel {
						cur.activeModel = legacyReq.ModelID
						modelChanged = true
					}
				}
				p.mu.Unlock()
				if modelChanged {
					p.spawnQuotaRefresh(proxySID, false)
				}
			}
		}
		result = rewriteSessionID(result, backendSID, proxySID)
		if resMap, mErr := decodeObjectMap(result); mErr == nil {
			if rawOpts, hasOpts := resMap["configOptions"]; hasOpts {
				profOpt := p.buildProfileOptionFast(selection, profileName, model)
				resMap["configOptions"] = p.mergeProxyConfigOptions(rawOpts, profOpt, autoApprove, quotaFallback)
				if updated, uErr := json.Marshal(resMap); uErr == nil {
					result = updated
				}
			}
		}
	}

	p.sendResult(msg.ID, result)
}

func (p *Proxy) ensureBackend(ctx context.Context, profileName string, incrementRef bool) (Backend, error) {
	return p.ensureBackendWithOptions(ctx, profileName, incrementRef, false)
}

func (p *Proxy) ensureBackendWithOptions(ctx context.Context, profileName string, incrementRef, trackCall bool) (Backend, error) {
	p.spawnMu.Lock()
	defer p.spawnMu.Unlock()

	p.mu.Lock()
	if entry, ok := p.backends[profileName]; ok {
		select {
		case <-entry.backend.Done():
			delete(p.backends, profileName)
		default:
			if incrementRef {
				entry.refCount++
			}
			if trackCall {
				entry.inFlightCalls++
			}
			entry.lastActivityAt = time.Now()
			b := entry.backend
			p.mu.Unlock()
			return b, nil
		}
	}
	initParams := append(json.RawMessage(nil), p.initParams...)
	shouldReplayInit := p.initDone && len(initParams) > 0
	p.mu.Unlock()

	// Backend processes must be bound to the proxy lifetime (runCtx), NOT a transient request/switch ctx,
	// otherwise cancelling a switch context kills the newly spawned agy acp process.
	backend, err := p.cfg.Factory(p.getRunCtx(), profileName, p.cfg.PassThroughArgs, p.onBackendMessage)
	if err != nil {
		return nil, err
	}

	if shouldReplayInit {
		res, rpcErr, callErr := backend.Call(ctx, "initialize", initParams)
		if callErr != nil {
			_ = backend.Close()
			return nil, fmt.Errorf("initialize replay failed for profile %q: %w", profileName, callErr)
		}
		if rpcErr != nil {
			_ = backend.Close()
			return nil, fmt.Errorf("initialize replay RPC error for profile %q: %s", profileName, rpcErr.Message)
		}
		_ = res
	}

	p.mu.Lock()
	refs := 0
	if incrementRef {
		refs = 1
	}
	calls := 0
	if trackCall {
		calls = 1
	}
	p.backends[profileName] = &backendEntry{
		backend:        backend,
		refCount:       refs,
		inFlightCalls:  calls,
		lastActivityAt: time.Now(),
	}
	p.mu.Unlock()

	return backend, nil
}

func (p *Proxy) releaseBackend(profileName string) {
	p.releaseBackendInstance(profileName, nil)
}

func (p *Proxy) releaseBackendInstance(profileName string, expected Backend) {
	if profileName == "" {
		return
	}
	var toClose Backend
	p.mu.Lock()
	if entry, ok := p.backends[profileName]; ok && (expected == nil || entry.backend == expected) {
		if entry.refCount > 0 {
			entry.refCount--
		}
		if entry.refCount == 0 {
			toClose = entry.backend
			delete(p.backends, profileName)
		}
	}
	p.mu.Unlock()

	if toClose != nil {
		_ = toClose.Close()
	}
}

func (p *Proxy) closeBackendSession(ctx context.Context, backend Backend, backendSID string) {
	if backend == nil || backendSID == "" {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	closeParams, _ := json.Marshal(map[string]string{"sessionId": backendSID})
	closeCtx, cancelClose := context.WithTimeout(ctx, oldSessionCloseWait)
	_, _, _ = backend.Call(closeCtx, "session/close", closeParams)
	cancelClose()
}

func (p *Proxy) closeAndReleaseBackendSession(backend Backend, profileName, backendSID string) {
	p.closeBackendSession(p.getRunCtx(), backend, backendSID)
	p.releaseBackendInstance(profileName, backend)
}

// closeIdleBackendsExcept closes any zero-refcount backends other than keepProfile (e.g. an initial
// warm backend spawned on a cold-cache initialize when the first session/load targets another profile).
func (p *Proxy) closeIdleBackendsExcept(keepProfile string) {
	p.spawnMu.Lock()
	defer p.spawnMu.Unlock()

	var toClose []Backend
	p.mu.Lock()
	for name, entry := range p.backends {
		if name != keepProfile && entry.refCount == 0 && entry.inFlightCalls == 0 {
			toClose = append(toClose, entry.backend)
			delete(p.backends, name)
		}
	}
	p.mu.Unlock()

	for _, b := range toClose {
		_ = b.Close()
	}
}

func (p *Proxy) closeAllBackends() {
	p.mu.Lock()
	entries := make([]Backend, 0, len(p.backends))
	for name, entry := range p.backends {
		entries = append(entries, entry.backend)
		delete(p.backends, name)
	}
	p.mu.Unlock()

	for _, b := range entries {
		_ = b.Close()
	}
}

func (p *Proxy) resolveAutoCached(ctx context.Context) (string, error) {
	p.mu.Lock()
	cached := p.lastAutoProfile
	at := p.lastAutoAt
	p.mu.Unlock()

	if cached != "" && time.Since(at) < autoResolveCacheTTL {
		if err := p.cfg.Catalog.ExistsAndEnabled(cached); err == nil {
			return cached, nil
		}
	}

	best, err := p.cfg.Catalog.ResolveAutoProfile(ctx)
	if err != nil {
		return "", err
	}

	p.mu.Lock()
	p.lastAutoProfile = best
	p.lastAutoAt = time.Now()
	p.mu.Unlock()

	return best, nil
}

func (p *Proxy) resolveProfileForNewSession(ctx context.Context) (selection, resolved string, err error) {
	p.mu.Lock()
	isFirst := !p.firstSessionUsed
	if isFirst {
		p.firstSessionUsed = true
	}
	initSel := p.cfg.InitialSelection
	initRes := p.cfg.InitialResolved
	p.mu.Unlock()

	if isFirst && initRes != "" {
		return initSel, initRes, nil
	}

	if p.cfg.LockProfile {
		if initRes == "" {
			initRes = initSel
		}
		if vErr := p.cfg.Catalog.ExistsAndEnabled(initRes); vErr != nil {
			return "", "", vErr
		}
		return initRes, initRes, nil
	}

	if profile.IsAuto(initSel) || initSel == "" {
		best, rErr := p.resolveAutoCached(ctx)
		if rErr != nil {
			if initRes != "" {
				return profile.AutoProfileKeyword, initRes, nil
			}
			return "", "", rErr
		}
		return profile.AutoProfileKeyword, best, nil
	}

	if vErr := p.cfg.Catalog.ExistsAndEnabled(initSel); vErr != nil {
		return "", "", vErr
	}
	return initSel, initSel, nil
}

func (p *Proxy) getRunCtx() context.Context {
	p.mu.Lock()
	ctx := p.runCtx
	p.mu.Unlock()
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func (p *Proxy) getLiveBackend(profileName string) Backend {
	return p.getLiveBoundBackend(profileName, nil)
}

func (p *Proxy) getLiveBoundBackend(profileName string, expected Backend) Backend {
	p.mu.Lock()
	defer p.mu.Unlock()
	entry, ok := p.backends[profileName]
	if !ok {
		return nil
	}
	select {
	case <-entry.backend.Done():
		delete(p.backends, profileName)
		return nil
	default:
		if expected != nil && entry.backend != expected {
			return nil
		}
		entry.lastActivityAt = time.Now()
		return entry.backend
	}
}

func (p *Proxy) beginBackendCall(profileName string, expected Backend) bool {
	if profileName == "" || expected == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	entry, ok := p.backends[profileName]
	if !ok || entry.backend != expected {
		return false
	}
	entry.inFlightCalls++
	entry.lastActivityAt = time.Now()
	return true
}

func (p *Proxy) endBackendCall(profileName string, expected Backend) {
	if profileName == "" || expected == nil {
		return
	}
	p.mu.Lock()
	if entry, ok := p.backends[profileName]; ok && entry.backend == expected {
		if entry.inFlightCalls > 0 {
			entry.inFlightCalls--
		}
		entry.lastActivityAt = time.Now()
	}
	p.mu.Unlock()
}

func (p *Proxy) touchBackend(profileName string) {
	if profileName == "" {
		return
	}
	p.mu.Lock()
	if entry, ok := p.backends[profileName]; ok {
		entry.lastActivityAt = time.Now()
	}
	p.mu.Unlock()
}

func (p *Proxy) getAnyBackend() Backend {
	b, _ := p.getAnyBackendWithProfile()
	return b
}

func (p *Proxy) getAnyBackendWithProfile() (Backend, string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for name, entry := range p.backends {
		select {
		case <-entry.backend.Done():
			delete(p.backends, name)
		default:
			entry.lastActivityAt = time.Now()
			return entry.backend, name
		}
	}
	return nil, ""
}

func (p *Proxy) getAllLiveBackends() []Backend {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]Backend, 0, len(p.backends))
	for name, entry := range p.backends {
		select {
		case <-entry.backend.Done():
			delete(p.backends, name)
		default:
			out = append(out, entry.backend)
		}
	}
	return out
}

func decodeObjectMap(raw json.RawMessage) (map[string]json.RawMessage, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return map[string]json.RawMessage{}, nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	if m == nil {
		m = map[string]json.RawMessage{}
	}
	return m, nil
}

func decodeStringField(raw json.RawMessage) string {
	if len(bytes.TrimSpace(raw)) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return ""
	}
	return s
}
