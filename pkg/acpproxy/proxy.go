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
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/quaywin/agys/pkg/profile"
)

const (
	quotaRefreshCooldown       = 20 * time.Second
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
	PassThroughArgs  []string
	Catalog          ProfileCatalog
	Factory          BackendFactory
	InitCache        InitResultCache
	Stdin            io.Reader
	Stdout           io.Writer
	Stderr           io.Writer
}

type backendEntry struct {
	backend  Backend
	refCount int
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
	deferringNotifs          bool
	switching                bool
	switchGen                uint64
	pending                  *pendingSwitch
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

	var lastAutoProf string
	var lastAutoAt time.Time
	if profile.IsAuto(cfg.InitialSelection) && cfg.InitialResolved != "" {
		lastAutoProf = cfg.InitialResolved
		lastAutoAt = time.Now()
	}

	return &Proxy{
		cfg:               cfg,
		out:               newJSONWriter(cfg.Stdout),
		backends:           make(map[string]*backendEntry),
		sessions:           make(map[string]*sessionState),
		backendToProxy:     make(map[backendSessionKey]string),
		sessionOwners:      make(map[string]string),
		pendingServerReqs:  make(map[string]serverReqRoute),
		pendingCreateCount: make(map[string]int),
		earlyNotifs:        make(map[backendSessionKey][]*RPCMessage),
		lastRefreshAt:      make(map[string]time.Time),
		quotaCache:         make(map[string]map[string]*QuotaSnapshot),
		lastAutoProfile:   lastAutoProf,
		lastAutoAt:        lastAutoAt,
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

	// Unblock Stdin reading when context cancels? We stop processing once ctx is done
	// and close all child backends on exit.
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

type emptySessionTarget struct {
	profileName string
	sessionID   string
}

func (p *Proxy) pruneEmptySession(profileName, sessionID, reason string) {
	if p.cfg.Catalog == nil || profileName == "" || sessionID == "" {
		return
	}
	if err := p.cfg.Catalog.DeleteEmptySession(profileName, sessionID); err != nil {
		p.logf("failed to prune empty session %s/%s (%s): %v", profileName, sessionID, reason, err)
	}
}

func (p *Proxy) cleanupEmptySessions() {
	if p.cfg.Catalog == nil {
		return
	}
	var targets []emptySessionTarget
	p.mu.Lock()
	for _, sess := range p.sessions {
		if sess == nil || sess.hasHistory {
			continue
		}
		prof := sess.diskProfile
		sid := sess.diskSessionID
		if prof == "" {
			prof = sess.profileName
		}
		if sid == "" {
			sid = sess.backendSessionID
		}
		if prof != "" && sid != "" {
			targets = append(targets, emptySessionTarget{profileName: prof, sessionID: sid})
		}
	}
	p.mu.Unlock()

	for _, t := range targets {
		p.pruneEmptySession(t.profileName, t.sessionID, "shutdown")
	}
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

func (p *Proxy) ensureBackend(ctx context.Context, profileName string, incrementRef bool) (Backend, error) {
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
	// Re-check under mu in case another caller closed proxy meanwhile.
	refs := 0
	if incrementRef {
		refs = 1
	}
	p.backends[profileName] = &backendEntry{
		backend:  backend,
		refCount: refs,
	}
	p.mu.Unlock()

	return backend, nil
}

func (p *Proxy) releaseBackend(profileName string) {
	if profileName == "" {
		return
	}
	var toClose Backend
	p.mu.Lock()
	if entry, ok := p.backends[profileName]; ok {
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

// closeIdleBackendsExcept closes any zero-refcount backends other than keepProfile (e.g. an initial
// warm backend spawned on a cold-cache initialize when the first session/load targets another profile).
func (p *Proxy) closeIdleBackendsExcept(keepProfile string) {
	p.spawnMu.Lock()
	defer p.spawnMu.Unlock()

	var toClose []Backend
	p.mu.Lock()
	for name, entry := range p.backends {
		if name != keepProfile && entry.refCount == 0 {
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

var errUnknownSession = errors.New("unknown sessionId")

func (p *Proxy) waitForPendingSwitch(ctx context.Context, proxySID string) error {
	if proxySID == "" {
		return nil
	}
	for {
		p.mu.Lock()
		sess, ok := p.sessions[proxySID]
		if !ok {
			p.mu.Unlock()
			return fmt.Errorf("%w %q", errUnknownSession, proxySID)
		}
		ps := sess.pending
		p.mu.Unlock()

		if ps == nil {
			return nil
		}

		select {
		case <-ps.done:
			if ps.err != nil {
				// Only return ps.err if no newer switch superseded it.
				p.mu.Lock()
				cur := p.sessions[proxySID]
				superseded := cur != nil && cur.switchGen != ps.gen
				p.mu.Unlock()
				if !superseded {
					return ps.err
				}
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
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

func (p *Proxy) handleSessionNew(ctx context.Context, msg *RPCMessage) {
	selection, targetProfile, err := p.resolveProfileForNewSession(ctx)
	if err != nil {
		p.sendError(msg.ID, -32000, err.Error())
		return
	}

	backend, err := p.ensureBackend(ctx, targetProfile, true)
	if err != nil {
		p.sendError(msg.ID, -32000, err.Error())
		return
	}
	p.closeIdleBackendsExcept(targetProfile)

	p.beginPendingCreate(targetProfile)
	createFinished := false
	defer func() {
		if !createFinished {
			p.cancelPendingCreate(targetProfile)
		}
	}()

	result, rpcErr, callErr := backend.Call(ctx, "session/new", msg.Params)
	if callErr != nil {
		p.releaseBackend(targetProfile)
		p.sendError(msg.ID, -32000, callErr.Error())
		return
	}
	if rpcErr != nil {
		p.releaseBackend(targetProfile)
		_ = p.out.WriteMessage(&RPCMessage{JSONRPC: "2.0", ID: msg.ID, Error: rpcErr})
		return
	}

	resMap, parseErr := decodeObjectMap(result)
	if parseErr != nil {
		p.releaseBackend(targetProfile)
		p.sendError(msg.ID, -32603, fmt.Sprintf("invalid session/new response: %v", parseErr))
		return
	}

	backendSID := decodeStringField(resMap["sessionId"])
	if backendSID == "" {
		p.releaseBackend(targetProfile)
		p.sendError(msg.ID, -32603, "session/new response missing sessionId")
		return
	}

	newParamsMap, _ := decodeObjectMap(msg.Params)
	rawCfgOpts := resMap["configOptions"]
	model, thoughtLevel, mode := extractModelAndSettings(rawCfgOpts)

	autoApprove := false
	quotaFallback := profile.IsAuto(selection)
	profOpt := p.buildProfileOptionFast(selection, targetProfile, model)
	proxySID := p.registerSession(&sessionState{
		selection:                selection,
		profileName:              targetProfile,
		backendSessionID:         backendSID,
		newParams:                newParamsMap,
		activeModel:              model,
		activeThoughtLevel:       thoughtLevel,
		activeMode:               mode,
		autoApprove:              autoApprove,
		quotaFallback:            quotaFallback,
		lastBackendConfigOptions: append(json.RawMessage(nil), rawCfgOpts...),
		deferringNotifs:          true,
	})

	if proxySID != backendSID {
		resMap["sessionId"], _ = json.Marshal(proxySID)
	}

	resMap["configOptions"] = p.mergeProxyConfigOptions(rawCfgOpts, profOpt, autoApprove, quotaFallback)

	outResult, err := json.Marshal(resMap)
	if err != nil {
		p.sendResult(msg.ID, result)
	} else {
		p.sendResult(msg.ID, outResult)
	}
	createFinished = true
	p.finishSessionCreateAndFlush(targetProfile, backendSID, proxySID)

	p.spawnQuotaRefresh(proxySID, false)
}

func (p *Proxy) registerSession(sess *sessionState) string {
	p.mu.Lock()
	defer p.mu.Unlock()

	proxySID := sess.backendSessionID
	if proxySID == "" || p.sessions[proxySID] != nil {
		for {
			candidate := fmt.Sprintf("agys-sess-%d", p.nextProxySID.Add(1))
			if p.sessions[candidate] == nil {
				proxySID = candidate
				break
			}
		}
	}
	sess.proxySessionID = proxySID
	if sess.diskProfile == "" {
		sess.diskProfile = sess.profileName
	}
	if sess.diskSessionID == "" {
		sess.diskSessionID = sess.backendSessionID
	}
	p.sessions[proxySID] = sess
	p.backendToProxy[backendSessionKey{
		profileName:      sess.profileName,
		backendSessionID: sess.backendSessionID,
	}] = proxySID
	if sess.backendSessionID != "" {
		p.sessionOwners[sess.backendSessionID] = sess.profileName
	}
	return proxySID
}

func (p *Proxy) lookupSessionOwner(sessionID string) string {
	if sessionID == "" {
		return ""
	}
	p.mu.Lock()
	owner := p.sessionOwners[sessionID]
	p.mu.Unlock()
	return owner
}

func isEmptyOrNoisySessionTitle(rawTitle string) bool {
	t := strings.TrimSpace(rawTitle)
	if t == "" || profile.IsInternalAutomatedSession(t) {
		return true
	}
	switch strings.ToLower(t) {
	case "(no prompt summary)", "untitled", "new session", "new thread", "new chat":
		return true
	default:
		return false
	}
}

func (p *Proxy) handleSessionList(ctx context.Context, msg *RPCMessage) {
	var req struct {
		Cwd string `json:"cwd"`
	}
	if len(bytes.TrimSpace(msg.Params)) > 0 {
		_ = json.Unmarshal(msg.Params, &req)
	}

	callParams := msg.Params
	if len(bytes.TrimSpace(callParams)) == 0 {
		callParams = json.RawMessage(`{}`)
	}

	listCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	liveBackends := p.getAllLiveBackends()
	type backendListResult struct {
		profile string
		items   []SessionListItem
	}

	var mu sync.Mutex
	var liveResults []backendListResult
	var diskItems []SessionListItem
	var wg sync.WaitGroup

	for _, b := range liveBackends {
		wg.Add(1)
		go func(backend Backend) {
			defer wg.Done()
			resRaw, rpcErr, callErr := backend.Call(listCtx, "session/list", callParams)
			if callErr != nil || rpcErr != nil || len(resRaw) == 0 {
				return
			}
			var parsed struct {
				Sessions []SessionListItem `json:"sessions"`
			}
			if json.Unmarshal(resRaw, &parsed) != nil {
				return
			}
			prof := backend.Profile()
			for i := range parsed.Sessions {
				parsed.Sessions[i].Profile = prof
			}
			mu.Lock()
			liveResults = append(liveResults, backendListResult{profile: prof, items: parsed.Sessions})
			mu.Unlock()
		}(b)
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		items, err := p.cfg.Catalog.ListAllSessions(listCtx, req.Cwd, 200)
		if err != nil {
			return
		}
		mu.Lock()
		diskItems = items
		mu.Unlock()
	}()

	wg.Wait()

	mergedMap := make(map[string]SessionListItem, len(diskItems))
	for _, item := range diskItems {
		if item.SessionID == "" {
			continue
		}
		mergedMap[item.SessionID] = item
	}
	for _, res := range liveResults {
		for _, item := range res.items {
			if item.SessionID == "" || profile.IsInternalAutomatedSession(item.Title) {
				continue
			}
			if existing, ok := mergedMap[item.SessionID]; ok {
				if item.Title != "" && (!isEmptyOrNoisySessionTitle(item.Title) || isEmptyOrNoisySessionTitle(existing.Title)) {
					existing.Title = item.Title
				}
				if item.UpdatedAt != "" {
					existing.UpdatedAt = item.UpdatedAt
				}
				if item.Cwd != "" {
					existing.Cwd = item.Cwd
				}
				if item.Profile != "" {
					existing.Profile = item.Profile
				}
				mergedMap[item.SessionID] = existing
			} else {
				mergedMap[item.SessionID] = item
			}
		}
	}

	merged := make([]SessionListItem, 0, len(mergedMap))
	p.mu.Lock()
	activeEmptyIDs := make(map[string]bool)
	for _, sess := range p.sessions {
		if sess == nil || sess.hasHistory {
			continue
		}
		if sess.proxySessionID != "" {
			activeEmptyIDs[sess.proxySessionID] = true
		}
		if sess.backendSessionID != "" {
			activeEmptyIDs[sess.backendSessionID] = true
		}
		if sess.diskSessionID != "" {
			activeEmptyIDs[sess.diskSessionID] = true
		}
	}
	for _, item := range mergedMap {
		if item.Profile != "" {
			p.sessionOwners[item.SessionID] = item.Profile
		}
		if isEmptyOrNoisySessionTitle(item.Title) || activeEmptyIDs[item.SessionID] {
			continue
		}
		if item.Profile != "" {
			title := strings.TrimSpace(item.Title)
			prefix := fmt.Sprintf("[%s] ", item.Profile)
			if !strings.HasPrefix(title, prefix) {
				item.Title = prefix + title
			} else {
				item.Title = title
			}
		}
		merged = append(merged, item)
	}
	p.mu.Unlock()

	sort.Slice(merged, func(i, j int) bool {
		ti := parseSessionTimestamp(merged[i].UpdatedAt)
		tj := parseSessionTimestamp(merged[j].UpdatedAt)
		if !ti.Equal(tj) {
			return ti.After(tj)
		}
		return merged[i].SessionID < merged[j].SessionID
	})

	if len(merged) > 200 {
		merged = merged[:200]
	}

	payload, err := json.Marshal(map[string]any{
		"sessions": merged,
	})
	if err != nil {
		p.sendError(msg.ID, -32603, err.Error())
		return
	}
	p.sendResult(msg.ID, payload)
}

func parseSessionTimestamp(raw string) time.Time {
	if raw == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t
	}
	return time.Time{}
}

func (p *Proxy) handleSessionLoadOrResume(ctx context.Context, msg *RPCMessage) {
	reqSID := extractSessionID(msg.Params)
	existing := p.getSessionSnapshot(reqSID)
	if existing != nil {
		if err := p.waitForPendingSwitch(ctx, existing.proxySessionID); err != nil {
			p.sendError(msg.ID, -32000, err.Error())
			return
		}
		existing = p.getSessionSnapshot(reqSID)
	}

	var targetProfile, selection string
	var acquiredNewRef bool
	var backend Backend
	var err error

	if existing != nil {
		targetProfile = existing.profileName
		selection = existing.selection
		backend = p.getLiveBackend(targetProfile)
		if backend == nil {
			backend, err = p.ensureBackend(ctx, targetProfile, true)
			acquiredNewRef = err == nil
		}
	} else {
		if reqSID != "" {
			targetProfile = p.lookupSessionOwner(reqSID)
			if targetProfile == "" {
				targetProfile = p.cfg.Catalog.FindProfileForSession(reqSID)
			}
		}
		if targetProfile == "" {
			p.mu.Lock()
			targetProfile = p.cfg.InitialResolved
			p.mu.Unlock()
		}
		if targetProfile == "" {
			targetProfile, err = p.resolveAutoCached(ctx)
		}
		if err == nil {
			selection = targetProfile
			backend, err = p.ensureBackend(ctx, targetProfile, true)
			acquiredNewRef = err == nil
		}
	}

	if err != nil {
		p.sendError(msg.ID, -32000, err.Error())
		return
	}
	p.closeIdleBackendsExcept(targetProfile)

	params := msg.Params
	var provisionalRegistered bool
	if existing != nil {
		params = rewriteSessionID(params, reqSID, existing.backendSessionID)
	} else if reqSID != "" {
		// Pre-register the session route BEFORE backend.Call because agy acp streams
		// historical session/update notifications (user_message_chunk, agent_message_chunk, tool_call)
		// prior to returning the session/load response.
		newParamsMap, _ := decodeObjectMap(msg.Params)
		delete(newParamsMap, "sessionId")

		p.mu.Lock()
		if p.sessions[reqSID] == nil {
			p.sessions[reqSID] = &sessionState{
				proxySessionID:   reqSID,
				selection:        selection,
				profileName:      targetProfile,
				backendSessionID: reqSID,
				diskProfile:      targetProfile,
				diskSessionID:    reqSID,
				newParams:        newParamsMap,
				quotaFallback:    profile.IsAuto(selection),
				hasHistory:       true,
			}
			p.backendToProxy[backendSessionKey{
				profileName:      targetProfile,
				backendSessionID: reqSID,
			}] = reqSID
			p.sessionOwners[reqSID] = targetProfile
			provisionalRegistered = true
		}
		p.mu.Unlock()
	}

	cleanupProvisional := func() {
		if !provisionalRegistered {
			return
		}
		p.mu.Lock()
		delete(p.sessions, reqSID)
		delete(p.backendToProxy, backendSessionKey{
			profileName:      targetProfile,
			backendSessionID: reqSID,
		})
		p.mu.Unlock()
	}

	result, rpcErr, callErr := backend.Call(ctx, msg.Method, params)
	if callErr != nil {
		cleanupProvisional()
		if acquiredNewRef {
			p.releaseBackend(targetProfile)
		}
		p.sendError(msg.ID, -32000, callErr.Error())
		return
	}
	if rpcErr != nil {
		cleanupProvisional()
		if acquiredNewRef {
			p.releaseBackend(targetProfile)
		}
		_ = p.out.WriteMessage(&RPCMessage{JSONRPC: "2.0", ID: msg.ID, Error: rpcErr})
		return
	}

	resMap, parseErr := decodeObjectMap(result)
	if parseErr != nil {
		cleanupProvisional()
		if acquiredNewRef {
			p.releaseBackend(targetProfile)
		}
		p.sendResult(msg.ID, result)
		return
	}

	backendSID := decodeStringField(resMap["sessionId"])
	if backendSID == "" {
		if existing != nil {
			backendSID = existing.backendSessionID
		} else {
			backendSID = reqSID
		}
	}

	rawCfgOpts := resMap["configOptions"]
	model, thoughtLevel, mode := extractModelAndSettings(rawCfgOpts)

	var proxySID string
	autoApprove := false
	quotaFallback := profile.IsAuto(selection)
	if existing != nil {
		p.mu.Lock()
		if cur, ok := p.sessions[existing.proxySessionID]; ok {
			cur.hasHistory = true
			if len(rawCfgOpts) > 0 && string(rawCfgOpts) != "null" {
				cur.lastBackendConfigOptions = append(json.RawMessage(nil), rawCfgOpts...)
			}
			if model != "" {
				cur.activeModel = model
			}
			if thoughtLevel != "" {
				cur.activeThoughtLevel = thoughtLevel
			}
			if mode != "" {
				cur.activeMode = mode
			}
			model = cur.activeModel
			selection = cur.selection
			targetProfile = cur.profileName
			autoApprove = cur.autoApprove
			quotaFallback = cur.quotaFallback
		}
		p.mu.Unlock()
		proxySID = existing.proxySessionID
	} else if provisionalRegistered {
		p.mu.Lock()
		if cur, ok := p.sessions[reqSID]; ok {
			if len(rawCfgOpts) > 0 && string(rawCfgOpts) != "null" {
				cur.lastBackendConfigOptions = append(json.RawMessage(nil), rawCfgOpts...)
			}
			if model != "" {
				cur.activeModel = model
			}
			if thoughtLevel != "" {
				cur.activeThoughtLevel = thoughtLevel
			}
			if mode != "" {
				cur.activeMode = mode
			}
			if backendSID != "" && backendSID != reqSID {
				delete(p.backendToProxy, backendSessionKey{profileName: targetProfile, backendSessionID: reqSID})
				p.backendToProxy[backendSessionKey{profileName: targetProfile, backendSessionID: backendSID}] = reqSID
				cur.backendSessionID = backendSID
				cur.diskSessionID = backendSID
				p.sessionOwners[backendSID] = targetProfile
			}
			autoApprove = cur.autoApprove
			quotaFallback = cur.quotaFallback
		}
		p.mu.Unlock()
		proxySID = reqSID
	} else if backendSID != "" {
		newParamsMap, _ := decodeObjectMap(msg.Params)
		delete(newParamsMap, "sessionId")
		proxySID = p.registerSession(&sessionState{
			selection:                selection,
			profileName:              targetProfile,
			backendSessionID:         backendSID,
			newParams:                newParamsMap,
			activeModel:              model,
			activeThoughtLevel:       thoughtLevel,
			activeMode:               mode,
			autoApprove:              autoApprove,
			quotaFallback:            quotaFallback,
			lastBackendConfigOptions: append(json.RawMessage(nil), rawCfgOpts...),
			hasHistory:               true,
		})
	}

	if proxySID != "" && resMap["sessionId"] != nil {
		resMap["sessionId"], _ = json.Marshal(proxySID)
	}
	if rawCfgOpts != nil {
		profOpt := p.buildProfileOptionFast(selection, targetProfile, model)
		resMap["configOptions"] = p.mergeProxyConfigOptions(rawCfgOpts, profOpt, autoApprove, quotaFallback)
	}

	if outResult, mErr := json.Marshal(resMap); mErr == nil {
		p.sendResult(msg.ID, outResult)
	} else {
		p.sendResult(msg.ID, result)
	}

	if proxySID != "" {
		p.spawnQuotaRefresh(proxySID, false)
	}
}

func (p *Proxy) handleSessionFork(ctx context.Context, msg *RPCMessage) {
	reqSID := extractSessionID(msg.Params)
	existing := p.getSessionSnapshot(reqSID)
	if existing != nil {
		if err := p.waitForPendingSwitch(ctx, existing.proxySessionID); err != nil {
			p.sendError(msg.ID, -32000, err.Error())
			return
		}
		existing = p.getSessionSnapshot(reqSID)
	}

	var targetProfile, selection string
	var err error
	if existing != nil {
		targetProfile = existing.profileName
		selection = existing.selection
	} else {
		if reqSID != "" {
			targetProfile = p.lookupSessionOwner(reqSID)
			if targetProfile == "" {
				targetProfile = p.cfg.Catalog.FindProfileForSession(reqSID)
			}
		}
		if targetProfile == "" {
			p.mu.Lock()
			targetProfile = p.cfg.InitialResolved
			p.mu.Unlock()
		}
		if targetProfile == "" {
			targetProfile, err = p.resolveAutoCached(ctx)
			if err != nil {
				p.sendError(msg.ID, -32000, err.Error())
				return
			}
		}
		selection = targetProfile
	}

	backend, err := p.ensureBackend(ctx, targetProfile, true)
	if err != nil {
		p.sendError(msg.ID, -32000, err.Error())
		return
	}
	p.closeIdleBackendsExcept(targetProfile)

	params := msg.Params
	if existing != nil {
		params = rewriteSessionID(params, reqSID, existing.backendSessionID)
	}

	p.beginPendingCreate(targetProfile)
	createFinished := false
	defer func() {
		if !createFinished {
			p.cancelPendingCreate(targetProfile)
		}
	}()

	result, rpcErr, callErr := backend.Call(ctx, "session/fork", params)
	if callErr != nil {
		p.releaseBackend(targetProfile)
		p.sendError(msg.ID, -32000, callErr.Error())
		return
	}
	if rpcErr != nil {
		p.releaseBackend(targetProfile)
		_ = p.out.WriteMessage(&RPCMessage{JSONRPC: "2.0", ID: msg.ID, Error: rpcErr})
		return
	}

	resMap, parseErr := decodeObjectMap(result)
	if parseErr != nil {
		p.releaseBackend(targetProfile)
		p.sendResult(msg.ID, result)
		return
	}

	backendSID := decodeStringField(resMap["sessionId"])
	if backendSID == "" {
		p.releaseBackend(targetProfile)
		p.sendError(msg.ID, -32603, "session/fork response missing sessionId")
		return
	}

	rawCfgOpts := resMap["configOptions"]
	model, thoughtLevel, mode := extractModelAndSettings(rawCfgOpts)
	var newParams map[string]json.RawMessage
	autoApprove := false
	quotaFallback := profile.IsAuto(selection)
	if existing != nil {
		newParams = existing.newParams
		autoApprove = existing.autoApprove
		quotaFallback = existing.quotaFallback
	}

	profOpt := p.buildProfileOptionFast(selection, targetProfile, model)
	proxySID := p.registerSession(&sessionState{
		selection:                selection,
		profileName:              targetProfile,
		backendSessionID:         backendSID,
		newParams:                newParams,
		activeModel:              model,
		activeThoughtLevel:       thoughtLevel,
		activeMode:               mode,
		autoApprove:              autoApprove,
		quotaFallback:            quotaFallback,
		lastBackendConfigOptions: append(json.RawMessage(nil), rawCfgOpts...),
		hasHistory:               true,
		deferringNotifs:          true,
	})

	if proxySID != backendSID {
		resMap["sessionId"], _ = json.Marshal(proxySID)
	}
	resMap["configOptions"] = p.mergeProxyConfigOptions(rawCfgOpts, profOpt, autoApprove, quotaFallback)

	if outResult, mErr := json.Marshal(resMap); mErr == nil {
		p.sendResult(msg.ID, outResult)
	} else {
		p.sendResult(msg.ID, result)
	}
	createFinished = true
	p.finishSessionCreateAndFlush(targetProfile, backendSID, proxySID)

	p.spawnQuotaRefresh(proxySID, false)
}

func (p *Proxy) handleSetConfigOption(ctx context.Context, msg *RPCMessage) {
	var req struct {
		SessionID string `json:"sessionId"`
		ConfigID  string `json:"configId"`
		Value     string `json:"value"`
	}
	if err := json.Unmarshal(msg.Params, &req); err != nil {
		p.sendError(msg.ID, -32602, fmt.Sprintf("invalid params: %v", err))
		return
	}

	if req.ConfigID == ProfileConfigOptionID {
		p.handleSwitchProfile(ctx, msg.ID, req.SessionID, req.Value)
		return
	}
	if req.ConfigID == AutoApproveConfigOptionID || req.ConfigID == QuotaFallbackConfigOptionID {
		p.handleSetProxyToggleOption(msg.ID, req.SessionID, req.ConfigID, req.Value)
		return
	}

	if err := p.waitForPendingSwitch(ctx, req.SessionID); err != nil {
		p.sendError(msg.ID, -32000, err.Error())
		return
	}

	snap := p.getSessionSnapshot(req.SessionID)
	if snap == nil {
		p.sendError(msg.ID, -32602, fmt.Sprintf("unknown sessionId %q", req.SessionID))
		return
	}
	backend := p.getLiveBackend(snap.profileName)
	if backend == nil || snap.backendSessionID == "" {
		if snap.lastSwitchErr != nil {
			p.sendError(msg.ID, -32000, snap.lastSwitchErr.Error())
		} else {
			p.sendError(msg.ID, -32000, fmt.Sprintf("backend for profile %q is not active", snap.profileName))
		}
		return
	}

	params := rewriteSessionID(msg.Params, req.SessionID, snap.backendSessionID)
	result, rpcErr, callErr := backend.Call(ctx, "session/set_config_option", params)
	if callErr != nil {
		p.sendError(msg.ID, -32000, callErr.Error())
		return
	}
	if rpcErr != nil {
		_ = p.out.WriteMessage(&RPCMessage{JSONRPC: "2.0", ID: msg.ID, Error: rpcErr})
		return
	}

	resMap, parseErr := decodeObjectMap(result)
	if parseErr != nil {
		p.sendResult(msg.ID, result)
		return
	}

	rawCfgOpts := resMap["configOptions"]
	newModel, newThought, newMode := extractModelAndSettings(rawCfgOpts)

	p.mu.Lock()
	var oldModel, sel, prof string
	var autoApprove, quotaFallback bool
	if cur, ok := p.sessions[snap.proxySessionID]; ok {
		oldModel = cur.activeModel
		if len(rawCfgOpts) > 0 && string(rawCfgOpts) != "null" {
			cur.lastBackendConfigOptions = append(json.RawMessage(nil), rawCfgOpts...)
		}
		if newModel != "" {
			cur.activeModel = newModel
		}
		if newThought != "" {
			cur.activeThoughtLevel = newThought
		}
		if newMode != "" {
			cur.activeMode = newMode
		}
		newModel = cur.activeModel
		sel = cur.selection
		prof = cur.profileName
		autoApprove = cur.autoApprove
		quotaFallback = cur.quotaFallback
	}
	p.mu.Unlock()

	profOpt := p.buildProfileOptionFast(sel, prof, newModel)
	resMap["configOptions"] = p.mergeProxyConfigOptions(rawCfgOpts, profOpt, autoApprove, quotaFallback)
	if outResult, mErr := json.Marshal(resMap); mErr == nil {
		p.sendResult(msg.ID, outResult)
	} else {
		p.sendResult(msg.ID, result)
	}

	if req.ConfigID == "model" && newModel != "" && newModel != oldModel {
		p.spawnQuotaRefresh(snap.proxySessionID, false)
	}
}

func (p *Proxy) handleSetProxyToggleOption(reqID json.RawMessage, proxySID, configID, value string) {
	if value != "on" && value != "off" {
		p.sendError(reqID, -32602, fmt.Sprintf("invalid value %q for %s (expected \"on\" or \"off\")", value, configID))
		return
	}
	enabled := value == "on"

	p.mu.Lock()
	sess, ok := p.sessions[proxySID]
	if !ok {
		p.mu.Unlock()
		p.sendError(reqID, -32602, fmt.Sprintf("unknown sessionId %q", proxySID))
		return
	}
	switch configID {
	case AutoApproveConfigOptionID:
		sess.autoApprove = enabled
	case QuotaFallbackConfigOptionID:
		sess.quotaFallback = enabled
	}
	sel := sess.selection
	prof := sess.profileName
	model := sess.activeModel
	isPending := sess.pending != nil
	lastErr := sess.lastSwitchErr
	hasActiveSID := sess.backendSessionID != ""
	autoApprove := sess.autoApprove
	quotaFallback := sess.quotaFallback
	rawBackendOpts := append(json.RawMessage(nil), sess.lastBackendConfigOptions...)
	p.mu.Unlock()

	profOpt := p.buildProfileOptionFast(sel, prof, model)
	baseOpts := rawBackendOpts
	if isPending {
		profOpt = markProfileOptionSwitching(profOpt, prof)
		baseOpts = markModelOptionSwitching(baseOpts)
	} else if lastErr != nil && !hasActiveSID {
		profOpt = markProfileOptionFailed(profOpt, prof, lastErr)
	}
	merged := p.mergeProxyConfigOptions(baseOpts, profOpt, autoApprove, quotaFallback)
	p.replyAndNotifyConfigOptions(reqID, proxySID, merged)
}

func (p *Proxy) handleSwitchProfile(ctx context.Context, reqID json.RawMessage, proxySID, value string) {
	p.mu.Lock()
	sess, ok := p.sessions[proxySID]
	if !ok {
		p.mu.Unlock()
		p.sendError(reqID, -32602, fmt.Sprintf("unknown sessionId %q", proxySID))
		return
	}
	if sess.inFlightPrompts > 0 {
		p.mu.Unlock()
		p.sendError(reqID, -32000, "cannot switch profile while a prompt is in progress")
		return
	}
	if sess.switching {
		p.mu.Unlock()
		p.sendError(reqID, -32000, "profile switch already in progress")
		return
	}
	sess.switching = true
	curProfile := sess.profileName
	curBackendSID := sess.backendSessionID
	hasHistory := sess.hasHistory
	curPending := sess.pending
	curBackendCfgOpts := append(json.RawMessage(nil), sess.lastBackendConfigOptions...)
	curModel := sess.activeModel
	curThought := sess.activeThoughtLevel
	curMode := sess.activeMode
	curAutoApprove := sess.autoApprove
	curQuotaFallback := sess.quotaFallback
	newParamsCopy := make(map[string]json.RawMessage, len(sess.newParams))
	for k, v := range sess.newParams {
		newParamsCopy[k] = v
	}
	var oldBackend Backend
	if curBackendSID != "" {
		if oldEntry, exists := p.backends[curProfile]; exists {
			oldBackend = oldEntry.backend
		}
	}
	p.mu.Unlock()

	defer func() {
		p.mu.Lock()
		if cur, exists := p.sessions[proxySID]; exists {
			cur.switching = false
		}
		p.mu.Unlock()
	}()

	if value == "" {
		p.sendError(reqID, -32602, "profile value must not be empty")
		return
	}

	targetProfile := value
	if profile.IsAuto(value) {
		best, err := p.resolveAutoCached(ctx)
		if err != nil {
			p.sendError(reqID, -32000, fmt.Sprintf("auto profile selection failed: %v", err))
			return
		}
		targetProfile = best
		value = profile.AutoProfileKeyword
	} else if err := p.cfg.Catalog.ExistsAndEnabled(value); err != nil {
		p.sendError(reqID, -32602, err.Error())
		return
	}

	// Same backend profile: just update selection label ("auto" <-> explicit name),
	// unless a prior switch left this session with no active backend and no pending switch.
	if targetProfile == curProfile && (curBackendSID != "" || curPending != nil) {
		var isPending, autoApprove, quotaFallback bool
		p.mu.Lock()
		if cur, exists := p.sessions[proxySID]; exists {
			cur.selection = value
			cur.switching = false
			isPending = cur.pending != nil
			autoApprove = cur.autoApprove
			quotaFallback = cur.quotaFallback
		}
		p.mu.Unlock()

		profOpt := p.buildProfileOptionFast(value, targetProfile, curModel)
		baseOpts := curBackendCfgOpts
		if isPending {
			profOpt = markProfileOptionSwitching(profOpt, targetProfile)
			baseOpts = markModelOptionSwitching(baseOpts)
		}
		merged := p.mergeProxyConfigOptions(baseOpts, profOpt, autoApprove, quotaFallback)
		p.replyAndNotifyConfigOptions(reqID, proxySID, merged)
		return
	}

	if _, hasCwd := newParamsCopy["cwd"]; !hasCwd {
		newParamsCopy["cwd"], _ = json.Marshal(".")
	}
	if _, hasMcp := newParamsCopy["mcpServers"]; !hasMcp {
		newParamsCopy["mcpServers"] = json.RawMessage("[]")
	}

	// Fast lazy-switch path before the first prompt: reply to the client immediately (~0ms)
	// and bring up the new backend + tear down the old one in the background.
	if !hasHistory {
		swCtx, swCancel := context.WithCancel(p.getRunCtx())
		var ps *pendingSwitch

		p.mu.Lock()
		cur, exists := p.sessions[proxySID]
		if !exists {
			p.mu.Unlock()
			swCancel()
			p.sendError(reqID, -32602, fmt.Sprintf("unknown sessionId %q", proxySID))
			return
		}
		prevPending := cur.pending
		if prevPending != nil {
			prevPending.cancel()
		}
		cur.switchGen++
		gen := cur.switchGen
		ps = &pendingSwitch{
			gen:    gen,
			target: targetProfile,
			cancel: swCancel,
			done:   make(chan struct{}),
		}

		ownedOldProfile := cur.profileName
		ownedOldSID := cur.backendSessionID
		var ownedOldBackend Backend
		if ownedOldSID != "" {
			if oldEntry, ok := p.backends[ownedOldProfile]; ok {
				ownedOldBackend = oldEntry.backend
			}
			delete(p.backendToProxy, backendSessionKey{profileName: ownedOldProfile, backendSessionID: ownedOldSID})
		}

		cur.profileName = targetProfile
		cur.selection = value
		cur.backendSessionID = ""
		cur.pending = ps
		cur.lastSwitchErr = nil
		cur.switching = false
		p.mu.Unlock()

		profOpt := p.buildProfileOptionFast(value, targetProfile, curModel)
		profOpt = markProfileOptionSwitching(profOpt, targetProfile)
		merged := p.mergeProxyConfigOptions(markModelOptionSwitching(curBackendCfgOpts), profOpt, curAutoApprove, curQuotaFallback)
		p.replyAndNotifyConfigOptions(reqID, proxySID, merged)

		p.bgWg.Add(1)
		go p.runLazySwitch(swCtx, proxySID, ps, prevPending, targetProfile, ownedOldProfile, ownedOldBackend, ownedOldSID, newParamsCopy)
		return
	}

	if curPending != nil {
		if err := p.waitForPendingSwitch(ctx, proxySID); err != nil {
			p.sendError(reqID, -32000, err.Error())
			return
		}
	}

	newBackend, err := p.ensureBackend(ctx, targetProfile, true)
	if err != nil {
		p.sendError(reqID, -32000, err.Error())
		return
	}

	var newResRaw json.RawMessage
	var rpcErr *RPCError
	var callErr error
	var usedResume bool
	var oldSessionClosed bool
	var oldReleased bool

	if hasHistory && curBackendSID != "" {
		// Flush/close the source session and release an idle source backend so SQLite WAL is checkpointed before migrating.
		if oldBackend != nil {
			closeParams, _ := json.Marshal(map[string]string{"sessionId": curBackendSID})
			closeCtx, cancelClose := context.WithTimeout(ctx, oldSessionCloseWait)
			_, _, _ = oldBackend.Call(closeCtx, "session/close", closeParams)
			cancelClose()
			oldSessionClosed = true
		}
		p.mu.Lock()
		delete(p.backendToProxy, backendSessionKey{profileName: curProfile, backendSessionID: curBackendSID})
		p.mu.Unlock()
		p.releaseBackend(curProfile)
		oldReleased = true

		newResRaw, usedResume, rpcErr, callErr = p.tryMigrateAndResume(ctx, proxySID, nil, newBackend, targetProfile, curProfile, curBackendSID, newParamsCopy)
	}

	if !usedResume {
		newParamsBytes, _ := json.Marshal(newParamsCopy)
		newResRaw, rpcErr, callErr = newBackend.Call(ctx, "session/new", newParamsBytes)
	}

	if callErr != nil {
		p.releaseBackend(targetProfile)
		p.sendError(reqID, -32000, fmt.Sprintf("failed to create session on profile %q: %v", targetProfile, callErr))
		return
	}
	if rpcErr != nil {
		p.releaseBackend(targetProfile)
		_ = p.out.WriteMessage(&RPCMessage{JSONRPC: "2.0", ID: reqID, Error: rpcErr})
		return
	}

	newResMap, parseErr := decodeObjectMap(newResRaw)
	if parseErr != nil {
		p.releaseBackend(targetProfile)
		p.sendError(reqID, -32603, fmt.Sprintf("invalid session response from profile %q: %v", targetProfile, parseErr))
		return
	}
	newBackendSID := decodeStringField(newResMap["sessionId"])
	if newBackendSID == "" && usedResume {
		newBackendSID = curBackendSID
	}
	if newBackendSID == "" {
		p.releaseBackend(targetProfile)
		p.sendError(reqID, -32603, fmt.Sprintf("profile %q session response missing sessionId", targetProfile))
		return
	}

	// Register the new backendSessionID -> proxySID route BEFORE syncing settings so early
	// notifications (available_commands_update, usage_update) from the new backend are not dropped.
	p.mu.Lock()
	p.backendToProxy[backendSessionKey{profileName: targetProfile, backendSessionID: newBackendSID}] = proxySID
	p.mu.Unlock()

	newBackendCfgOpts := newResMap["configOptions"]
	newModel, newThought, newMode := extractModelAndSettings(newBackendCfgOpts)

	// Best-effort preserve the user's selected model, thinking level, and mode on the new profile.
	newBackendCfgOpts = p.syncSettingIfDifferent(ctx, newBackend, newBackendSID, "model", curModel, newModel, newBackendCfgOpts)
	newBackendCfgOpts = p.syncSettingIfDifferent(ctx, newBackend, newBackendSID, "thought_level", curThought, newThought, newBackendCfgOpts)
	newBackendCfgOpts = p.syncSettingIfDifferent(ctx, newBackend, newBackendSID, "mode", curMode, newMode, newBackendCfgOpts)
	finalModel, finalThought, finalMode := extractModelAndSettings(newBackendCfgOpts)

	p.mu.Lock()
	cur, ok := p.sessions[proxySID]
	if !ok {
		delete(p.backendToProxy, backendSessionKey{profileName: targetProfile, backendSessionID: newBackendSID})
		p.mu.Unlock()
		p.releaseBackend(targetProfile)
		p.sendError(reqID, -32602, fmt.Sprintf("session %q was closed during switch", proxySID))
		return
	}

	delete(p.backendToProxy, backendSessionKey{profileName: curProfile, backendSessionID: curBackendSID})
	p.backendToProxy[backendSessionKey{profileName: targetProfile, backendSessionID: newBackendSID}] = proxySID
	p.sessionOwners[newBackendSID] = targetProfile

	cur.profileName = targetProfile
	cur.selection = value
	cur.backendSessionID = newBackendSID
	cur.diskProfile = targetProfile
	cur.diskSessionID = newBackendSID
	cur.lastBackendConfigOptions = append(json.RawMessage(nil), newBackendCfgOpts...)
	cur.lastSwitchErr = nil
	cur.switching = false
	if finalModel != "" {
		cur.activeModel = finalModel
	}
	if finalThought != "" {
		cur.activeThoughtLevel = finalThought
	}
	if finalMode != "" {
		cur.activeMode = finalMode
	}
	effectiveModel := cur.activeModel
	autoApprove := cur.autoApprove
	quotaFallback := cur.quotaFallback
	p.mu.Unlock()

	if !oldSessionClosed && oldBackend != nil && curBackendSID != "" {
		closeParams, _ := json.Marshal(map[string]string{"sessionId": curBackendSID})
		closeCtx, cancelClose := context.WithTimeout(ctx, oldSessionCloseWait)
		_, _, _ = oldBackend.Call(closeCtx, "session/close", closeParams)
		cancelClose()
	}
	if !oldReleased {
		p.releaseBackend(curProfile)
	}

	profOpt := p.buildProfileOptionFast(value, targetProfile, effectiveModel)
	merged := p.mergeProxyConfigOptions(newBackendCfgOpts, profOpt, autoApprove, quotaFallback)
	p.replyAndNotifyConfigOptions(reqID, proxySID, merged)

	p.spawnQuotaRefresh(proxySID, false)
}

func (p *Proxy) tryMigrateAndResume(
	ctx context.Context,
	proxySID string,
	ps *pendingSwitch,
	newBackend Backend,
	targetProfile, srcProfile, srcSID string,
	newParamsCopy map[string]json.RawMessage,
) (newResRaw json.RawMessage, usedResume bool, rpcErr *RPCError, callErr error) {
	if srcSID == "" || srcProfile == "" {
		return nil, false, nil, nil
	}
	if srcProfile != targetProfile {
		if migErr := p.cfg.Catalog.MigrateConversation(srcSID, srcProfile, targetProfile); migErr != nil {
			p.logf("conversation migration %q (%s -> %s) failed, falling back to new session: %v", srcSID, srcProfile, targetProfile, migErr)
			return nil, false, nil, nil
		}
		p.mu.Lock()
		if cur, ok := p.sessions[proxySID]; ok {
			cur.diskProfile = targetProfile
			cur.diskSessionID = srcSID
		}
		if ps != nil {
			ps.migratedProfile = targetProfile
		}
		p.sessionOwners[srcSID] = targetProfile
		p.mu.Unlock()
	}

	resumeParams := make(map[string]json.RawMessage, len(newParamsCopy)+1)
	for k, v := range newParamsCopy {
		resumeParams[k] = v
	}
	resumeParams["sessionId"], _ = json.Marshal(srcSID)
	resumeBytes, _ := json.Marshal(resumeParams)
	newResRaw, rpcErr, callErr = newBackend.Call(ctx, "session/resume", resumeBytes)
	if callErr == nil && rpcErr == nil {
		return newResRaw, true, nil, nil
	}
	p.logf("session/resume for %q on profile %q failed, falling back to session/new (rpcErr=%v, callErr=%v)", srcSID, targetProfile, rpcErr, callErr)
	return nil, false, rpcErr, callErr
}

func (p *Proxy) runLazySwitch(
	swCtx context.Context,
	proxySID string,
	ps *pendingSwitch,
	prevPending *pendingSwitch,
	targetProfile string,
	oldProfile string,
	oldBackend Backend,
	oldBackendSID string,
	newParamsCopy map[string]json.RawMessage,
) {
	defer p.bgWg.Done()
	defer close(ps.done)
	defer ps.cancel()

	oldCleaned := oldBackendSID == ""
	cleanupOld := func() {
		if oldCleaned {
			return
		}
		oldCleaned = true
		if oldBackend != nil {
			closeParams, _ := json.Marshal(map[string]string{"sessionId": oldBackendSID})
			closeCtx, cancelClose := context.WithTimeout(context.Background(), oldSessionCloseWait)
			_, _, _ = oldBackend.Call(closeCtx, "session/close", closeParams)
			cancelClose()
		}
		p.releaseBackend(oldProfile)
	}
	defer cleanupOld()

	if prevPending != nil {
		select {
		case <-prevPending.done:
		case <-swCtx.Done():
			return
		}
	}

	if swCtx.Err() != nil {
		return
	}

	newBackend, err := p.ensureBackend(swCtx, targetProfile, true)
	if err != nil {
		p.failPendingSwitch(swCtx, proxySID, ps, targetProfile, err)
		return
	}

	// Safe to tear down the previous profile's backend now that the new backend is initialized.
	cleanupOld()

	if swCtx.Err() != nil {
		p.releaseBackend(targetProfile)
		return
	}

	p.mu.Lock()
	var srcDiskProfile, canonicalSID string
	if cur, ok := p.sessions[proxySID]; ok {
		srcDiskProfile = cur.diskProfile
		canonicalSID = cur.diskSessionID
	}
	p.mu.Unlock()
	if srcDiskProfile == "" {
		srcDiskProfile = oldProfile
	}
	if canonicalSID == "" {
		canonicalSID = oldBackendSID
	}

	var newResRaw json.RawMessage
	var rpcErr *RPCError
	var callErr error
	var usedResume bool

	if canonicalSID != "" && srcDiskProfile != "" {
		newResRaw, usedResume, rpcErr, callErr = p.tryMigrateAndResume(swCtx, proxySID, ps, newBackend, targetProfile, srcDiskProfile, canonicalSID, newParamsCopy)
		if swCtx.Err() != nil {
			if usedResume {
				resumedSID := canonicalSID
				if m, mErr := decodeObjectMap(newResRaw); mErr == nil {
					if sid := decodeStringField(m["sessionId"]); sid != "" {
						resumedSID = sid
					}
				}
				p.closeAndReleaseBackendSession(newBackend, targetProfile, resumedSID)
				if resumedSID != "" && resumedSID != canonicalSID {
					p.pruneEmptySession(targetProfile, resumedSID, "abandoned lazy-switch resume")
				}
			} else {
				p.releaseBackend(targetProfile)
			}
			return
		}
	}

	if !usedResume {
		newParamsBytes, _ := json.Marshal(newParamsCopy)
		newResRaw, rpcErr, callErr = newBackend.Call(swCtx, "session/new", newParamsBytes)
	}

	if callErr != nil {
		p.releaseBackend(targetProfile)
		p.failPendingSwitch(swCtx, proxySID, ps, targetProfile, fmt.Errorf("failed to create session on profile %q: %w", targetProfile, callErr))
		return
	}
	if rpcErr != nil {
		p.releaseBackend(targetProfile)
		p.failPendingSwitch(swCtx, proxySID, ps, targetProfile, fmt.Errorf("session/new RPC error on profile %q: %s", targetProfile, rpcErr.Message))
		return
	}

	newResMap, parseErr := decodeObjectMap(newResRaw)
	if parseErr != nil {
		p.releaseBackend(targetProfile)
		p.failPendingSwitch(swCtx, proxySID, ps, targetProfile, fmt.Errorf("invalid session/new response from profile %q: %w", targetProfile, parseErr))
		return
	}
	newBackendSID := decodeStringField(newResMap["sessionId"])
	if newBackendSID == "" && usedResume {
		newBackendSID = canonicalSID
	}
	if newBackendSID == "" {
		p.releaseBackend(targetProfile)
		p.failPendingSwitch(swCtx, proxySID, ps, targetProfile, fmt.Errorf("profile %q session/new response missing sessionId", targetProfile))
		return
	}

	p.mu.Lock()
	cur, ok := p.sessions[proxySID]
	if !ok || cur.switchGen != ps.gen || swCtx.Err() != nil {
		p.mu.Unlock()
		p.closeAndReleaseBackendSession(newBackend, targetProfile, newBackendSID)
		if !usedResume || (newBackendSID != "" && newBackendSID != canonicalSID) {
			p.pruneEmptySession(targetProfile, newBackendSID, "abandoned lazy-switch")
		}
		return
	}
	p.backendToProxy[backendSessionKey{profileName: targetProfile, backendSessionID: newBackendSID}] = proxySID
	curModel := cur.activeModel
	curThought := cur.activeThoughtLevel
	curMode := cur.activeMode
	p.mu.Unlock()

	newBackendCfgOpts := newResMap["configOptions"]
	newModel, newThought, newMode := extractModelAndSettings(newBackendCfgOpts)

	newBackendCfgOpts = p.syncSettingIfDifferent(swCtx, newBackend, newBackendSID, "model", curModel, newModel, newBackendCfgOpts)
	newBackendCfgOpts = p.syncSettingIfDifferent(swCtx, newBackend, newBackendSID, "thought_level", curThought, newThought, newBackendCfgOpts)
	newBackendCfgOpts = p.syncSettingIfDifferent(swCtx, newBackend, newBackendSID, "mode", curMode, newMode, newBackendCfgOpts)
	finalModel, finalThought, finalMode := extractModelAndSettings(newBackendCfgOpts)

	p.mu.Lock()
	cur, ok = p.sessions[proxySID]
	if !ok || cur.switchGen != ps.gen || swCtx.Err() != nil {
		delete(p.backendToProxy, backendSessionKey{profileName: targetProfile, backendSessionID: newBackendSID})
		p.mu.Unlock()
		p.closeAndReleaseBackendSession(newBackend, targetProfile, newBackendSID)
		if !usedResume || (newBackendSID != "" && newBackendSID != canonicalSID) {
			p.pruneEmptySession(targetProfile, newBackendSID, "abandoned lazy-switch")
		}
		return
	}

	prevDiskProfile := cur.diskProfile
	prevDiskSID := cur.diskSessionID
	cur.backendSessionID = newBackendSID
	cur.diskProfile = targetProfile
	cur.diskSessionID = newBackendSID
	p.sessionOwners[newBackendSID] = targetProfile
	cur.lastBackendConfigOptions = append(json.RawMessage(nil), newBackendCfgOpts...)
	if finalModel != "" {
		cur.activeModel = finalModel
	}
	if finalThought != "" {
		cur.activeThoughtLevel = finalThought
	}
	if finalMode != "" {
		cur.activeMode = finalMode
	}
	cur.lastSwitchErr = nil
	cur.pending = nil
	sel := cur.selection
	effectiveModel := cur.activeModel
	autoApprove := cur.autoApprove
	quotaFallback := cur.quotaFallback
	p.mu.Unlock()

	if !usedResume && prevDiskProfile != "" && prevDiskSID != "" && (prevDiskProfile != targetProfile || prevDiskSID != newBackendSID) {
		p.pruneEmptySession(prevDiskProfile, prevDiskSID, "superseded empty fallback")
	}

	profOpt := p.buildProfileOptionFast(sel, targetProfile, effectiveModel)
	merged := p.mergeProxyConfigOptions(newBackendCfgOpts, profOpt, autoApprove, quotaFallback)
	p.emitConfigOptionUpdate(proxySID, merged)
	p.spawnQuotaRefresh(proxySID, false)
}

func (p *Proxy) failPendingSwitch(swCtx context.Context, proxySID string, ps *pendingSwitch, targetProfile string, err error) {
	ps.err = err

	var sel, model string
	var autoApprove, quotaFallback bool
	var rawBackendOpts json.RawMessage
	var shouldNotify bool

	p.mu.Lock()
	if cur, ok := p.sessions[proxySID]; ok && cur.pending == ps {
		cur.pending = nil
		if cur.switchGen == ps.gen && swCtx.Err() == nil {
			cur.lastSwitchErr = err
			sel = cur.selection
			model = cur.activeModel
			autoApprove = cur.autoApprove
			quotaFallback = cur.quotaFallback
			rawBackendOpts = append(json.RawMessage(nil), cur.lastBackendConfigOptions...)
			shouldNotify = true
		}
	}
	p.mu.Unlock()

	if shouldNotify {
		profOpt := p.buildProfileOptionFast(sel, targetProfile, model)
		profOpt = markProfileOptionFailed(profOpt, targetProfile, err)
		merged := p.mergeProxyConfigOptions(rawBackendOpts, profOpt, autoApprove, quotaFallback)
		p.emitConfigOptionUpdate(proxySID, merged)
	}
}

func (p *Proxy) closeAndReleaseBackendSession(backend Backend, profileName, backendSID string) {
	if backend != nil && backendSID != "" {
		closeParams, _ := json.Marshal(map[string]string{"sessionId": backendSID})
		closeCtx, cancelClose := context.WithTimeout(context.Background(), oldSessionCloseWait)
		_, _, _ = backend.Call(closeCtx, "session/close", closeParams)
		cancelClose()
	}
	p.releaseBackend(profileName)
}

func (p *Proxy) syncSettingIfDifferent(ctx context.Context, backend Backend, backendSID, configID, desired, current string, latestOpts json.RawMessage) json.RawMessage {
	if desired == "" || desired == current {
		return latestOpts
	}
	params, _ := json.Marshal(map[string]string{
		"sessionId": backendSID,
		"configId":  configID,
		"value":     desired,
	})
	syncCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	resRaw, rpcErr, err := backend.Call(syncCtx, "session/set_config_option", params)
	if err != nil || rpcErr != nil {
		return latestOpts
	}
	if resMap, mErr := decodeObjectMap(resRaw); mErr == nil {
		if opts, ok := resMap["configOptions"]; ok && len(opts) > 0 {
			return opts
		}
	}
	return latestOpts
}

func (p *Proxy) replyAndNotifyConfigOptions(reqID json.RawMessage, proxySID string, mergedConfigOptions json.RawMessage) {
	payload, err := json.Marshal(map[string]json.RawMessage{
		"configOptions": mergedConfigOptions,
	})
	if err == nil {
		p.sendResult(reqID, payload)
	}
	p.emitConfigOptionUpdate(proxySID, mergedConfigOptions)
}

func (p *Proxy) emitConfigOptionUpdate(proxySID string, mergedConfigOptions json.RawMessage) {
	notifParams, err := json.Marshal(map[string]any{
		"sessionId": proxySID,
		"update": map[string]any{
			"sessionUpdate": "config_option_update",
			"configOptions": mergedConfigOptions,
		},
	})
	if err != nil {
		return
	}
	_ = p.out.WriteMessage(&RPCMessage{
		JSONRPC: "2.0",
		Method:  "session/update",
		Params:  notifParams,
	})
}

func (p *Proxy) cancelSessionPrompts(proxySID string) {
	p.mu.Lock()
	var cancels []context.CancelFunc
	if sess, ok := p.sessions[proxySID]; ok && len(sess.promptCancels) > 0 {
		cancels = make([]context.CancelFunc, 0, len(sess.promptCancels))
		for _, c := range sess.promptCancels {
			if c != nil {
				cancels = append(cancels, c)
			}
		}
	}
	p.mu.Unlock()
	for _, c := range cancels {
		c()
	}
}

func (p *Proxy) handleSessionPrompt(ctx context.Context, msg *RPCMessage) {
	proxySID := extractSessionID(msg.Params)
	promptCtx, promptCancel := context.WithCancel(ctx)
	promptID := p.nextPromptID.Add(1)

	var sess *sessionState
	var backendSID string
	var diskSID string
	var profileName string
	var inFlight int
	var backend Backend
	for {
		if err := p.waitForPendingSwitch(ctx, proxySID); err != nil {
			promptCancel()
			if errors.Is(err, errUnknownSession) {
				p.sendError(msg.ID, -32602, err.Error())
			} else {
				p.sendError(msg.ID, -32000, err.Error())
			}
			return
		}

		p.mu.Lock()
		var ok bool
		sess, ok = p.sessions[proxySID]
		if !ok {
			p.mu.Unlock()
			promptCancel()
			p.sendError(msg.ID, -32602, fmt.Sprintf("unknown sessionId %q", proxySID))
			return
		}
		if sess.pending != nil {
			p.mu.Unlock()
			continue
		}
		if sess.switching {
			p.mu.Unlock()
			promptCancel()
			p.sendError(msg.ID, -32000, "profile switch in progress")
			return
		}
		if sess.lastSwitchErr != nil && sess.backendSessionID == "" {
			errMsg := sess.lastSwitchErr.Error()
			p.mu.Unlock()
			promptCancel()
			p.sendError(msg.ID, -32000, errMsg)
			return
		}
		sess.inFlightPrompts++
		inFlight = sess.inFlightPrompts
		sess.hasHistory = true
		if sess.promptCancels == nil {
			sess.promptCancels = make(map[uint64]context.CancelFunc)
		}
		sess.promptCancels[promptID] = promptCancel
		backendSID = sess.backendSessionID
		diskSID = sess.diskSessionID
		profileName = sess.profileName
		if entry, exists := p.backends[profileName]; exists {
			select {
			case <-entry.backend.Done():
				delete(p.backends, profileName)
			default:
				backend = entry.backend
			}
		}
		p.mu.Unlock()
		break
	}
	_ = sess

	var released bool
	releasePrompt := func() {
		if released {
			return
		}
		released = true
		p.mu.Lock()
		if cur, exists := p.sessions[proxySID]; exists {
			if cur.inFlightPrompts > 0 {
				cur.inFlightPrompts--
			}
			delete(cur.promptCancels, promptID)
		}
		p.mu.Unlock()
		promptCancel()
	}
	defer releasePrompt()

	if backend == nil {
		if profileName != "" && inFlight == 1 {
			recoveredBackend, recoveredSID, recErr := p.recoverDeadSessionBackend(promptCtx, proxySID, profileName, backendSID, diskSID)
			if recErr != nil {
				releasePrompt()
				p.sendError(msg.ID, -32000, fmt.Sprintf("backend for profile %q exited and recovery failed: %v", profileName, recErr))
				return
			}
			backend = recoveredBackend
			backendSID = recoveredSID
		} else {
			releasePrompt()
			p.sendError(msg.ID, -32000, fmt.Sprintf("backend for profile %q is not active", profileName))
			return
		}
	}

	tried := map[string]bool{profileName: true}
	params := rewriteSessionID(msg.Params, proxySID, backendSID)
	var result json.RawMessage
	var rpcErr *RPCError
	var callErr error

	for hop := 0; ; hop++ {
		result, rpcErr, callErr = backend.Call(ctx, "session/prompt", params)
		if callErr == nil && rpcErr == nil {
			break
		}
		if ctx.Err() != nil || promptCtx.Err() != nil || hop >= maxQuotaFallbackHops || !isQuotaLimitError(rpcErr, callErr) {
			break
		}

		var canFallback bool
		var activeModel string
		p.mu.Lock()
		if cur, ok := p.sessions[proxySID]; ok && cur.quotaFallback && cur.inFlightPrompts == 1 {
			canFallback = true
			activeModel = cur.activeModel
		}
		if canFallback {
			if p.quotaCache[activeModel] == nil {
				p.quotaCache[activeModel] = make(map[string]*QuotaSnapshot)
			}
			prev := p.quotaCache[activeModel][profileName]
			if prev != nil {
				cp := *prev
				cp.Fraction5H = 0
				p.quotaCache[activeModel][profileName] = &cp
			} else {
				p.quotaCache[activeModel][profileName] = &QuotaSnapshot{
					Fraction5H:     0,
					FractionWeekly: -1,
				}
			}
		}
		p.mu.Unlock()
		if !canFallback {
			break
		}

		nextProfile := p.selectFallbackProfile(promptCtx, activeModel, tried)
		if nextProfile == "" || promptCtx.Err() != nil {
			break
		}
		tried[nextProfile] = true

		newBackend, newBackendSID, migErr := p.fallbackMigrateSessionForPrompt(promptCtx, proxySID, profileName, backendSID, backend, nextProfile)
		if migErr != nil {
			p.logf("quota fallback %s -> %s failed: %v", profileName, nextProfile, migErr)
			break
		}
		profileName = nextProfile
		backendSID = newBackendSID
		backend = newBackend
		params = rewriteSessionID(msg.Params, proxySID, backendSID)
		if promptCtx.Err() != nil {
			break
		}
		p.emitAgentTextNotice(proxySID, fmt.Sprintf("\n> ⚡ Profile %q hit quota limit — switching to %q and retrying...\n\n", profileName, nextProfile))
	}

	releasePrompt()
	if callErr != nil {
		p.sendError(msg.ID, -32000, callErr.Error())
		return
	}
	if rpcErr != nil {
		_ = p.out.WriteMessage(&RPCMessage{JSONRPC: "2.0", ID: msg.ID, Error: rpcErr})
	} else {
		p.sendResult(msg.ID, result)
	}

	p.spawnQuotaRefresh(proxySID, true)
}

func isQuotaLimitError(rpcErr *RPCError, callErr error) bool {
	if rpcErr != nil && rpcErr.Code == 429 {
		return true
	}
	var parts []string
	if rpcErr != nil {
		if rpcErr.Message != "" {
			parts = append(parts, rpcErr.Message)
		}
		if len(rpcErr.Data) > 0 {
			parts = append(parts, string(rpcErr.Data))
		}
	}
	if callErr != nil {
		parts = append(parts, callErr.Error())
	}
	if len(parts) == 0 {
		return false
	}
	lower := strings.ToLower(strings.Join(parts, " "))
	for _, kw := range []string{
		"resource_exhausted",
		"http 429",
		"status 429",
		"code 429",
		"error 429",
		"too many requests",
		"quota exceeded",
		"quota exhausted",
		"out of quota",
		"quota limit",
		"insufficient quota",
		"rate limit",
		"rate_limit",
		"usage limit",
		"limit reached",
	} {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

func (p *Proxy) selectFallbackProfile(ctx context.Context, modelName string, tried map[string]bool) string {
	profiles, err := p.cfg.Catalog.ListEnabledProfiles()
	if err != nil || len(profiles) == 0 {
		return ""
	}
	var candidates []string
	for _, name := range profiles {
		if !tried[name] {
			candidates = append(candidates, name)
		}
	}
	if len(candidates) == 0 {
		return ""
	}

	lookupCtx, cancel := context.WithTimeout(ctx, fallbackQuotaLookupTimeout)
	defer cancel()

	quotas := make(map[string]*QuotaSnapshot, len(candidates))
	refreshedNames := make([]string, 0, len(candidates))
	var qMu sync.Mutex
	var wg sync.WaitGroup
	for _, name := range candidates {
		wg.Add(1)
		go func(profName string) {
			defer wg.Done()
			q := p.cfg.Catalog.RefreshQuota(lookupCtx, profName, modelName)
			refreshed := q != nil
			if q == nil {
				q = p.cfg.Catalog.GetFastQuota(profName, modelName)
			}
			if q != nil {
				qMu.Lock()
				quotas[profName] = q
				if refreshed {
					refreshedNames = append(refreshedNames, profName)
				}
				qMu.Unlock()
			}
		}(name)
	}
	wg.Wait()

	now := time.Now()
	p.mu.Lock()
	for _, name := range refreshedNames {
		p.lastRefreshAt[name] = now
	}
	if len(quotas) > 0 {
		if p.quotaCache[modelName] == nil {
			p.quotaCache[modelName] = make(map[string]*QuotaSnapshot, len(quotas))
		}
		for k, v := range quotas {
			p.quotaCache[modelName][k] = v
		}
	}
	memCache := p.quotaCache[modelName]
	for _, name := range candidates {
		if quotas[name] == nil && memCache != nil && memCache[name] != nil {
			quotas[name] = memCache[name]
		}
	}
	p.mu.Unlock()

	type rankedCandidate struct {
		name     string
		priority int
		frac5h   float64
		fracWk   float64
	}
	var viable []rankedCandidate
	for idx, name := range candidates {
		q := quotas[name]
		if q == nil {
			continue
		}
		f5, fw := q.Fraction5H, q.FractionWeekly
		ok := false
		if f5 >= 0 {
			ok = f5 > 0.02
		} else if fw >= 0 {
			ok = fw > 0.02
		}
		if !ok {
			continue
		}
		viable = append(viable, rankedCandidate{
			name:     name,
			priority: idx,
			frac5h:   f5,
			fracWk:   fw,
		})
	}
	if len(viable) == 0 {
		return ""
	}

	sort.SliceStable(viable, func(i, j int) bool {
		a, b := viable[i], viable[j]
		aHigh, bHigh := a.frac5h >= 0.90, b.frac5h >= 0.90
		if aHigh != bHigh {
			return aHigh
		}
		if aHigh && bHigh {
			if a.fracWk != b.fracWk {
				return a.fracWk > b.fracWk
			}
			if a.frac5h != b.frac5h {
				return a.frac5h > b.frac5h
			}
		} else {
			if a.frac5h != b.frac5h {
				return a.frac5h > b.frac5h
			}
			if a.fracWk != b.fracWk {
				return a.fracWk > b.fracWk
			}
		}
		return a.priority < b.priority
	})
	return viable[0].name
}

func (p *Proxy) fallbackMigrateSessionForPrompt(
	ctx context.Context,
	proxySID, oldProfile, oldBackendSID string,
	oldBackend Backend,
	nextProfile string,
) (Backend, string, error) {
	p.mu.Lock()
	sess, ok := p.sessions[proxySID]
	if !ok {
		p.mu.Unlock()
		return nil, "", fmt.Errorf("unknown sessionId %q", proxySID)
	}
	curModel := sess.activeModel
	curThought := sess.activeThoughtLevel
	curMode := sess.activeMode
	newParamsCopy := make(map[string]json.RawMessage, len(sess.newParams))
	for k, v := range sess.newParams {
		newParamsCopy[k] = v
	}
	p.mu.Unlock()

	if _, hasCwd := newParamsCopy["cwd"]; !hasCwd {
		newParamsCopy["cwd"], _ = json.Marshal(".")
	}
	if _, hasMcp := newParamsCopy["mcpServers"]; !hasMcp {
		newParamsCopy["mcpServers"] = json.RawMessage("[]")
	}

	newBackend, err := p.ensureBackend(ctx, nextProfile, true)
	if err != nil {
		return nil, "", err
	}

	if oldBackend != nil && oldBackendSID != "" {
		closeParams, _ := json.Marshal(map[string]string{"sessionId": oldBackendSID})
		closeCtx, cancelClose := context.WithTimeout(ctx, oldSessionCloseWait)
		_, _, _ = oldBackend.Call(closeCtx, "session/close", closeParams)
		cancelClose()
	}
	p.mu.Lock()
	delete(p.backendToProxy, backendSessionKey{profileName: oldProfile, backendSessionID: oldBackendSID})
	p.mu.Unlock()
	p.releaseBackend(oldProfile)

	markFailedAfterOldClosed := func(failErr error) {
		var sel, prof, model string
		var autoApprove, quotaFallback bool
		var rawBackendOpts json.RawMessage
		p.mu.Lock()
		if cur, exists := p.sessions[proxySID]; exists {
			cur.backendSessionID = ""
			cur.lastSwitchErr = failErr
			sel = cur.selection
			prof = cur.profileName
			model = cur.activeModel
			autoApprove = cur.autoApprove
			quotaFallback = cur.quotaFallback
			rawBackendOpts = append(json.RawMessage(nil), cur.lastBackendConfigOptions...)
		}
		p.mu.Unlock()
		if prof != "" {
			profOpt := p.buildProfileOptionFast(sel, prof, model)
			profOpt = markProfileOptionFailed(profOpt, nextProfile, failErr)
			p.emitConfigOptionUpdate(proxySID, p.mergeProxyConfigOptions(rawBackendOpts, profOpt, autoApprove, quotaFallback))
		}
	}

	newResRaw, usedResume, rpcErr, callErr := p.tryMigrateAndResume(ctx, proxySID, nil, newBackend, nextProfile, oldProfile, oldBackendSID, newParamsCopy)
	if !usedResume {
		newParamsBytes, _ := json.Marshal(newParamsCopy)
		newResRaw, rpcErr, callErr = newBackend.Call(ctx, "session/new", newParamsBytes)
	}
	if callErr != nil {
		p.releaseBackend(nextProfile)
		markFailedAfterOldClosed(callErr)
		return nil, "", callErr
	}
	if rpcErr != nil {
		p.releaseBackend(nextProfile)
		failErr := fmt.Errorf("%s", rpcErr.Message)
		markFailedAfterOldClosed(failErr)
		return nil, "", failErr
	}

	newResMap, parseErr := decodeObjectMap(newResRaw)
	if parseErr != nil {
		p.releaseBackend(nextProfile)
		markFailedAfterOldClosed(parseErr)
		return nil, "", parseErr
	}
	newBackendSID := decodeStringField(newResMap["sessionId"])
	if newBackendSID == "" && usedResume {
		newBackendSID = oldBackendSID
	}
	if newBackendSID == "" {
		p.releaseBackend(nextProfile)
		failErr := fmt.Errorf("profile %q session/new response missing sessionId", nextProfile)
		markFailedAfterOldClosed(failErr)
		return nil, "", failErr
	}

	p.mu.Lock()
	p.backendToProxy[backendSessionKey{profileName: nextProfile, backendSessionID: newBackendSID}] = proxySID
	p.mu.Unlock()

	newBackendCfgOpts := newResMap["configOptions"]
	newModel, newThought, newMode := extractModelAndSettings(newBackendCfgOpts)
	newBackendCfgOpts = p.syncSettingIfDifferent(ctx, newBackend, newBackendSID, "model", curModel, newModel, newBackendCfgOpts)
	newBackendCfgOpts = p.syncSettingIfDifferent(ctx, newBackend, newBackendSID, "thought_level", curThought, newThought, newBackendCfgOpts)
	newBackendCfgOpts = p.syncSettingIfDifferent(ctx, newBackend, newBackendSID, "mode", curMode, newMode, newBackendCfgOpts)
	finalModel, finalThought, finalMode := extractModelAndSettings(newBackendCfgOpts)

	var newSel, effectiveModel string
	var autoApprove, quotaFallback bool
	p.mu.Lock()
	if cur, exists := p.sessions[proxySID]; exists {
		cur.profileName = nextProfile
		if !profile.IsAuto(cur.selection) {
			cur.selection = nextProfile
		}
		cur.backendSessionID = newBackendSID
		cur.diskProfile = nextProfile
		cur.diskSessionID = newBackendSID
		p.sessionOwners[newBackendSID] = nextProfile
		cur.lastBackendConfigOptions = append(json.RawMessage(nil), newBackendCfgOpts...)
		if finalModel != "" {
			cur.activeModel = finalModel
		}
		if finalThought != "" {
			cur.activeThoughtLevel = finalThought
		}
		if finalMode != "" {
			cur.activeMode = finalMode
		}
		newSel = cur.selection
		effectiveModel = cur.activeModel
		autoApprove = cur.autoApprove
		quotaFallback = cur.quotaFallback
	}
	p.mu.Unlock()

	profOpt := p.buildProfileOptionFast(newSel, nextProfile, effectiveModel)
	merged := p.mergeProxyConfigOptions(newBackendCfgOpts, profOpt, autoApprove, quotaFallback)
	p.emitConfigOptionUpdate(proxySID, merged)
	return newBackend, newBackendSID, nil
}

func (p *Proxy) recoverDeadSessionBackend(
	ctx context.Context,
	proxySID, profileName, prevBackendSID, diskSID string,
) (Backend, string, error) {
	newBackend, err := p.ensureBackend(ctx, profileName, true)
	if err != nil {
		return nil, "", err
	}

	p.mu.Lock()
	var curModel, curThought, curMode string
	var newParamsCopy map[string]json.RawMessage
	if prevBackendSID != "" {
		delete(p.backendToProxy, backendSessionKey{profileName: profileName, backendSessionID: prevBackendSID})
	}
	if cur, ok := p.sessions[proxySID]; ok {
		curModel = cur.activeModel
		curThought = cur.activeThoughtLevel
		curMode = cur.activeMode
		newParamsCopy = make(map[string]json.RawMessage, len(cur.newParams))
		for k, v := range cur.newParams {
			newParamsCopy[k] = v
		}
	}
	p.mu.Unlock()

	if newParamsCopy == nil {
		newParamsCopy = make(map[string]json.RawMessage)
	}
	if _, hasCwd := newParamsCopy["cwd"]; !hasCwd {
		newParamsCopy["cwd"], _ = json.Marshal(".")
	}
	if _, hasMcp := newParamsCopy["mcpServers"]; !hasMcp {
		newParamsCopy["mcpServers"] = json.RawMessage("[]")
	}

	var newResRaw json.RawMessage
	var rpcErr *RPCError
	var callErr error
	var usedResume bool

	if diskSID != "" {
		resumeParams := make(map[string]json.RawMessage, len(newParamsCopy)+1)
		for k, v := range newParamsCopy {
			resumeParams[k] = v
		}
		resumeParams["sessionId"], _ = json.Marshal(diskSID)
		resumeBytes, _ := json.Marshal(resumeParams)
		newResRaw, rpcErr, callErr = newBackend.Call(ctx, "session/resume", resumeBytes)
		if callErr == nil && rpcErr == nil {
			usedResume = true
		}
	}

	if !usedResume {
		newParamsBytes, _ := json.Marshal(newParamsCopy)
		newResRaw, rpcErr, callErr = newBackend.Call(ctx, "session/new", newParamsBytes)
	}
	if callErr != nil {
		p.releaseBackend(profileName)
		return nil, "", callErr
	}
	if rpcErr != nil {
		p.releaseBackend(profileName)
		return nil, "", fmt.Errorf("%s", rpcErr.Message)
	}

	newResMap, parseErr := decodeObjectMap(newResRaw)
	if parseErr != nil {
		p.releaseBackend(profileName)
		return nil, "", parseErr
	}
	newBackendSID := decodeStringField(newResMap["sessionId"])
	if newBackendSID == "" && usedResume {
		newBackendSID = diskSID
	}
	if newBackendSID == "" {
		p.releaseBackend(profileName)
		return nil, "", fmt.Errorf("profile %q session response missing sessionId", profileName)
	}

	p.mu.Lock()
	p.backendToProxy[backendSessionKey{profileName: profileName, backendSessionID: newBackendSID}] = proxySID
	p.mu.Unlock()

	newBackendCfgOpts := newResMap["configOptions"]
	newModel, newThought, newMode := extractModelAndSettings(newBackendCfgOpts)
	newBackendCfgOpts = p.syncSettingIfDifferent(ctx, newBackend, newBackendSID, "model", curModel, newModel, newBackendCfgOpts)
	newBackendCfgOpts = p.syncSettingIfDifferent(ctx, newBackend, newBackendSID, "thought_level", curThought, newThought, newBackendCfgOpts)
	newBackendCfgOpts = p.syncSettingIfDifferent(ctx, newBackend, newBackendSID, "mode", curMode, newMode, newBackendCfgOpts)
	finalModel, finalThought, finalMode := extractModelAndSettings(newBackendCfgOpts)

	var sel, effectiveModel string
	var autoApprove, quotaFallback bool
	p.mu.Lock()
	if cur, exists := p.sessions[proxySID]; exists {
		cur.backendSessionID = newBackendSID
		cur.diskProfile = profileName
		cur.diskSessionID = newBackendSID
		cur.lastSwitchErr = nil
		cur.lastBackendConfigOptions = append(json.RawMessage(nil), newBackendCfgOpts...)
		if finalModel != "" {
			cur.activeModel = finalModel
		}
		if finalThought != "" {
			cur.activeThoughtLevel = finalThought
		}
		if finalMode != "" {
			cur.activeMode = finalMode
		}
		p.sessionOwners[newBackendSID] = profileName
		sel = cur.selection
		effectiveModel = cur.activeModel
		autoApprove = cur.autoApprove
		quotaFallback = cur.quotaFallback
	}
	p.mu.Unlock()

	p.emitAgentTextNotice(proxySID, fmt.Sprintf("\n> 🔄 Backend for profile %q restarted — resumed session.\n\n", profileName))
	profOpt := p.buildProfileOptionFast(sel, profileName, effectiveModel)
	p.emitConfigOptionUpdate(proxySID, p.mergeProxyConfigOptions(newBackendCfgOpts, profOpt, autoApprove, quotaFallback))
	return newBackend, newBackendSID, nil
}

func (p *Proxy) emitAgentTextNotice(proxySID, text string) {
	if proxySID == "" || text == "" {
		return
	}
	notifParams, err := json.Marshal(map[string]any{
		"sessionId": proxySID,
		"update": map[string]any{
			"sessionUpdate": "agent_message_chunk",
			"content": map[string]any{
				"type": "text",
				"text": text,
			},
		},
	})
	if err != nil {
		return
	}
	_ = p.out.WriteMessage(&RPCMessage{
		JSONRPC: "2.0",
		Method:  "session/update",
		Params:  notifParams,
	})
}

func (p *Proxy) handleSessionClose(ctx context.Context, msg *RPCMessage) {
	proxySID := extractSessionID(msg.Params)

	p.mu.Lock()
	sess, ok := p.sessions[proxySID]
	if !ok {
		p.mu.Unlock()
		p.sendError(msg.ID, -32602, fmt.Sprintf("unknown sessionId %q", proxySID))
		return
	}
	ps := sess.pending
	if ps != nil {
		ps.cancel()
		sess.switchGen++
		sess.pending = nil
	}
	profileName := sess.profileName
	backendSID := sess.backendSessionID
	diskProfile := sess.diskProfile
	diskSID := sess.diskSessionID
	hasHistory := sess.hasHistory
	var backend Backend
	if backendSID != "" {
		if entry, exists := p.backends[profileName]; exists {
			backend = entry.backend
		}
		delete(p.backendToProxy, backendSessionKey{profileName: profileName, backendSessionID: backendSID})
	}
	delete(p.sessions, proxySID)
	p.mu.Unlock()

	var result json.RawMessage
	var rpcErr *RPCError
	var callErr error
	if backend != nil && backendSID != "" {
		params := rewriteSessionID(msg.Params, proxySID, backendSID)
		result, rpcErr, callErr = backend.Call(ctx, "session/close", params)
	}

	if backendSID != "" {
		p.releaseBackend(profileName)
	} else if ps != nil {
		select {
		case <-ps.done:
		case <-time.After(oldSessionCloseWait):
		}
	}

	if ps != nil {
		p.mu.Lock()
		migratedProf := ps.migratedProfile
		p.mu.Unlock()
		if migratedProf != "" {
			diskProfile = migratedProf
		}
	}

	if !hasHistory {
		delProfile := diskProfile
		delSID := diskSID
		if delProfile == "" {
			delProfile = profileName
		}
		if delSID == "" {
			delSID = backendSID
		}
		p.pruneEmptySession(delProfile, delSID, "close")
	}

	if canonicalIDKey(msg.ID) == "" {
		return
	}
	if callErr != nil {
		p.sendError(msg.ID, -32000, callErr.Error())
		return
	}
	if rpcErr != nil {
		_ = p.out.WriteMessage(&RPCMessage{JSONRPC: "2.0", ID: msg.ID, Error: rpcErr})
		return
	}
	if len(result) == 0 {
		result = json.RawMessage("{}")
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

	if proxySID != "" {
		if msg.Method != "session/cancel" || canonicalIDKey(msg.ID) != "" {
			if err := p.waitForPendingSwitch(ctx, proxySID); err != nil {
				p.sendError(msg.ID, -32000, err.Error())
				return
			}
		}
		if snap := p.getSessionSnapshot(proxySID); snap != nil {
			backendSID = snap.backendSessionID
			selection = snap.selection
			profileName = snap.profileName
			model = snap.activeModel
			autoApprove = snap.autoApprove
			quotaFallback = snap.quotaFallback
			if backendSID != "" {
				backend = p.getLiveBackend(profileName)
			}
		}
	}
	if msg.Method == "session/cancel" && proxySID != "" && backendSID == "" {
		return
	}
	if backend == nil {
		backend = p.getAnyBackend()
	}
	if backend == nil {
		p.mu.Lock()
		target := p.cfg.InitialResolved
		p.mu.Unlock()
		if target == "" {
			target, _ = p.resolveAutoCached(ctx)
		}
		if target != "" {
			backend, _ = p.ensureBackend(ctx, target, false)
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

func (p *Proxy) beginPendingCreate(profileName string) {
	p.mu.Lock()
	p.pendingCreateCount[profileName]++
	p.mu.Unlock()
}

func (p *Proxy) decrementPendingCreateLocked(profileName string) {
	cnt := p.pendingCreateCount[profileName] - 1
	if cnt > 0 {
		p.pendingCreateCount[profileName] = cnt
		return
	}
	delete(p.pendingCreateCount, profileName)
	for k := range p.earlyNotifs {
		if k.profileName == profileName {
			if _, active := p.backendToProxy[k]; !active {
				delete(p.earlyNotifs, k)
			}
		}
	}
}

func (p *Proxy) cancelPendingCreate(profileName string) {
	p.mu.Lock()
	p.decrementPendingCreateLocked(profileName)
	p.mu.Unlock()
}

func (p *Proxy) finishSessionCreateAndFlush(profileName, backendSID, proxySID string) {
	key := backendSessionKey{profileName: profileName, backendSessionID: backendSID}
	for {
		p.mu.Lock()
		queued := p.earlyNotifs[key]
		if len(queued) == 0 {
			delete(p.earlyNotifs, key)
			if s := p.sessions[proxySID]; s != nil {
				s.deferringNotifs = false
			}
			p.decrementPendingCreateLocked(profileName)
			p.mu.Unlock()
			return
		}
		delete(p.earlyNotifs, key)
		var autoApprove bool
		if s := p.sessions[proxySID]; s != nil {
			autoApprove = s.autoApprove
		}
		p.mu.Unlock()

		for _, qMsg := range queued {
			p.forwardBackendMessage(profileName, backendSID, proxySID, true, autoApprove, false, qMsg)
		}
	}
}

func (p *Proxy) onBackendMessage(profileName string, msg *RPCMessage) {
	if msg == nil {
		return
	}
	isReq := canonicalIDKey(msg.ID) != "" && msg.Method != ""
	backendSID := extractSessionID(msg.Params)

	var proxySID string
	var hasSession bool
	var autoApprove bool
	if backendSID != "" {
		key := backendSessionKey{
			profileName:      profileName,
			backendSessionID: backendSID,
		}
		p.mu.Lock()
		proxySID, hasSession = p.backendToProxy[key]
		if hasSession {
			if s := p.sessions[proxySID]; s != nil {
				if s.deferringNotifs && !isReq {
					if len(p.earlyNotifs[key]) < maxEarlyNotifsPerSession {
						cp := *msg
						p.earlyNotifs[key] = append(p.earlyNotifs[key], &cp)
					}
					p.mu.Unlock()
					return
				}
				autoApprove = s.autoApprove
			}
		} else if !isReq && p.pendingCreateCount[profileName] > 0 {
			if len(p.earlyNotifs[key]) < maxEarlyNotifsPerSession {
				cp := *msg
				p.earlyNotifs[key] = append(p.earlyNotifs[key], &cp)
			}
			p.mu.Unlock()
			return
		}
		p.mu.Unlock()

		if !hasSession {
			// Session was closed or switched away: reject server-initiated requests cleanly and drop stale updates.
			if isReq {
				if b := p.getLiveBackend(profileName); b != nil {
					_ = b.Respond(msg.ID, nil, &RPCError{Code: -32000, Message: "session closed"})
				}
			}
			return
		}
	}

	p.forwardBackendMessage(profileName, backendSID, proxySID, hasSession, autoApprove, isReq, msg)
}

func (p *Proxy) forwardBackendMessage(profileName, backendSID, proxySID string, hasSession, autoApprove, isReq bool, msg *RPCMessage) {
	if isReq && hasSession && autoApprove && msg.Method == "session/request_permission" {
		if optionID, ok := selectAutoApproveOptionID(msg.Params); ok {
			if b := p.getLiveBackend(profileName); b != nil {
				resRaw, err := json.Marshal(map[string]any{
					"outcome": map[string]string{
						"outcome":  "selected",
						"optionId": optionID,
					},
				})
				if err == nil {
					_ = b.Respond(msg.ID, resRaw, nil)
					return
				}
			}
		}
	}

	params := msg.Params
	if hasSession {
		params = rewriteSessionID(params, backendSID, proxySID)
		if msg.Method == "session/update" {
			params = p.maybeInjectConfigOptionUpdate(proxySID, params)
		}
	}

	if !isReq {
		_ = p.out.WriteMessage(&RPCMessage{
			JSONRPC: "2.0",
			Method:  msg.Method,
			Params:  params,
		})
		return
	}

	proxyReqID, err := json.Marshal(fmt.Sprintf("agys-srv-%d", p.nextSrvReqID.Add(1)))
	if err != nil {
		return
	}
	idKey := canonicalIDKey(proxyReqID)

	p.mu.Lock()
	p.pendingServerReqs[idKey] = serverReqRoute{
		profileName: profileName,
		originalID:  append(json.RawMessage(nil), msg.ID...),
	}
	p.mu.Unlock()

	_ = p.out.WriteMessage(&RPCMessage{
		JSONRPC: "2.0",
		ID:      proxyReqID,
		Method:  msg.Method,
		Params:  params,
	})
}

func selectAutoApproveOptionID(params json.RawMessage) (string, bool) {
	var req struct {
		Options []struct {
			OptionID string `json:"optionId"`
			Kind     string `json:"kind"`
			Name     string `json:"name"`
		} `json:"options"`
	}
	if err := json.Unmarshal(params, &req); err != nil || len(req.Options) == 0 {
		return "", false
	}
	var allowAlways, allowOther, fallbackID string
	for _, opt := range req.Options {
		if opt.OptionID == "" {
			continue
		}
		lowerKind := strings.ToLower(strings.TrimSpace(opt.Kind))
		switch lowerKind {
		case "allow_once":
			return opt.OptionID, true
		case "allow_always":
			if allowAlways == "" {
				allowAlways = opt.OptionID
			}
		default:
			if strings.HasPrefix(lowerKind, "allow") && allowOther == "" {
				allowOther = opt.OptionID
			}
		}
		lowerID := strings.ToLower(opt.OptionID)
		if fallbackID == "" &&
			(strings.Contains(lowerID, "allow") || strings.Contains(lowerID, "proceed")) &&
			!strings.Contains(lowerID, "reject") &&
			!strings.Contains(lowerID, "deny") &&
			!strings.Contains(lowerID, "cancel") {
			fallbackID = opt.OptionID
		}
	}
	if allowAlways != "" {
		return allowAlways, true
	}
	if allowOther != "" {
		return allowOther, true
	}
	if fallbackID != "" {
		return fallbackID, true
	}
	return "", false
}

func (p *Proxy) maybeInjectConfigOptionUpdate(proxySID string, params json.RawMessage) json.RawMessage {
	if !bytes.Contains(params, []byte(`"config_option_update"`)) {
		return params
	}
	paramsMap, err := decodeObjectMap(params)
	if err != nil {
		return params
	}
	updateRaw, ok := paramsMap["update"]
	if !ok {
		return params
	}
	updateMap, err := decodeObjectMap(updateRaw)
	if err != nil {
		return params
	}
	if decodeStringField(updateMap["sessionUpdate"]) != "config_option_update" {
		return params
	}

	rawCfgOpts, hasOpts := updateMap["configOptions"]
	if !hasOpts {
		return params
	}

	newModel, newThought, newMode := extractModelAndSettings(rawCfgOpts)

	p.mu.Lock()
	var sel, prof, effectiveModel string
	var isPending, autoApprove, quotaFallback bool
	if sess, exists := p.sessions[proxySID]; exists {
		sess.lastBackendConfigOptions = append(json.RawMessage(nil), rawCfgOpts...)
		if newModel != "" {
			sess.activeModel = newModel
		}
		if newThought != "" {
			sess.activeThoughtLevel = newThought
		}
		if newMode != "" {
			sess.activeMode = newMode
		}
		sel = sess.selection
		prof = sess.profileName
		effectiveModel = sess.activeModel
		isPending = sess.pending != nil
		autoApprove = sess.autoApprove
		quotaFallback = sess.quotaFallback
	}
	p.mu.Unlock()

	profOpt, stale := p.buildProfileOption(sel, prof, effectiveModel, true)
	if stale {
		p.spawnQuotaRefresh(proxySID, false)
	}
	baseOpts := rawCfgOpts
	if isPending {
		profOpt = markProfileOptionSwitching(profOpt, prof)
		baseOpts = markModelOptionSwitching(baseOpts)
	}
	updateMap["configOptions"] = p.mergeProxyConfigOptions(baseOpts, profOpt, autoApprove, quotaFallback)
	encodedUpdate, err := json.Marshal(updateMap)
	if err != nil {
		return params
	}
	paramsMap["update"] = encodedUpdate
	encodedParams, err := json.Marshal(paramsMap)
	if err != nil {
		return params
	}
	return encodedParams
}

func (p *Proxy) getEnabledProfilesCached(memOnly bool) ([]string, bool) {
	p.mu.Lock()
	cached := p.cachedProfiles
	fresh := len(cached) > 0 && time.Since(p.cachedProfilesAt) < profileListCacheTTL
	if fresh || (memOnly && len(cached) > 0) {
		out := make([]string, len(cached))
		copy(out, cached)
		p.mu.Unlock()
		return out, !fresh
	}
	p.mu.Unlock()

	list, err := p.cfg.Catalog.ListEnabledProfiles()
	if err != nil {
		if len(cached) > 0 {
			out := make([]string, len(cached))
			copy(out, cached)
			return out, true
		}
		return nil, false
	}

	p.mu.Lock()
	p.cachedProfiles = append([]string(nil), list...)
	p.cachedProfilesAt = time.Now()
	p.mu.Unlock()
	return list, false
}

func (p *Proxy) buildProfileOptionFast(selection, resolvedProfile, modelName string) ConfigOption {
	opt, _ := p.buildProfileOption(selection, resolvedProfile, modelName, false)
	return opt
}

func (p *Proxy) buildProfileOption(selection, resolvedProfile, modelName string, memOnly bool) (ConfigOption, bool) {
	profiles, stale := p.getEnabledProfilesCached(memOnly)
	quotas := make(map[string]*QuotaSnapshot, len(profiles))

	var memCache map[string]*QuotaSnapshot
	p.mu.Lock()
	if src := p.quotaCache[modelName]; len(src) > 0 {
		memCache = make(map[string]*QuotaSnapshot, len(src))
		for k, v := range src {
			memCache[k] = v
		}
	}
	p.mu.Unlock()

	var loadedFromDisk map[string]*QuotaSnapshot
	lookupQuota := func(name string) *QuotaSnapshot {
		if memCache != nil && memCache[name] != nil && (memCache[name].Fraction5H >= 0 || memCache[name].FractionWeekly >= 0) {
			return memCache[name]
		}
		var diskSnap *QuotaSnapshot
		if !memOnly {
			diskSnap = p.cfg.Catalog.GetFastQuota(name, modelName)
			if diskSnap != nil && (diskSnap.Fraction5H >= 0 || diskSnap.FractionWeekly >= 0) {
				if loadedFromDisk == nil {
					loadedFromDisk = make(map[string]*QuotaSnapshot)
				}
				loadedFromDisk[name] = diskSnap
				return diskSnap
			}
		}
		if memCache != nil && memCache[name] != nil {
			return memCache[name]
		}
		if diskSnap != nil {
			if loadedFromDisk == nil {
				loadedFromDisk = make(map[string]*QuotaSnapshot)
			}
			loadedFromDisk[name] = diskSnap
			return diskSnap
		}
		return nil
	}

	for _, name := range profiles {
		if q := lookupQuota(name); q != nil {
			quotas[name] = q
		}
	}
	if resolvedProfile != "" && quotas[resolvedProfile] == nil {
		if q := lookupQuota(resolvedProfile); q != nil {
			quotas[resolvedProfile] = q
		}
	}

	if len(loadedFromDisk) > 0 {
		p.mu.Lock()
		if p.quotaCache[modelName] == nil {
			p.quotaCache[modelName] = make(map[string]*QuotaSnapshot, len(loadedFromDisk))
		}
		for k, v := range loadedFromDisk {
			if existing := p.quotaCache[modelName][k]; existing == nil || (existing.Fraction5H < 0 && existing.FractionWeekly < 0) {
				p.quotaCache[modelName][k] = v
			}
		}
		p.mu.Unlock()
	}

	return BuildProfileConfigOption(selection, resolvedProfile, modelName, profiles, quotas), stale
}

func (p *Proxy) mergeProxyConfigOptions(rawBackendOpts json.RawMessage, profOpt ConfigOption, autoApprove, quotaFallback bool) json.RawMessage {
	return injectProxyConfigOptions(
		rawBackendOpts,
		profOpt,
		BuildAutoApproveConfigOption(autoApprove),
		BuildQuotaFallbackConfigOption(quotaFallback),
	)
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

func (p *Proxy) spawnQuotaRefresh(proxySID string, forceActive bool) {
	parentCtx := p.getRunCtx()
	p.bgWg.Add(1)
	go func() {
		defer p.bgWg.Done()
		ctx, cancel := context.WithTimeout(parentCtx, quotaFetchTimeout)
		defer cancel()
		p.refreshSessionQuotas(ctx, proxySID, forceActive)
	}()
}

func (p *Proxy) refreshSessionQuotas(ctx context.Context, proxySID string, forceActive bool) {
	snap := p.getSessionSnapshot(proxySID)
	if snap == nil {
		return
	}

	profiles, err := p.cfg.Catalog.ListEnabledProfiles()
	if err != nil || len(profiles) == 0 {
		return
	}

	now := time.Now()
	var toFetch []string

	p.mu.Lock()
	p.cachedProfiles = append([]string(nil), profiles...)
	p.cachedProfilesAt = time.Now()
	for _, name := range profiles {
		force := forceActive && name == snap.profileName
		last, ok := p.lastRefreshAt[name]
		if force || !ok || now.Sub(last) >= quotaRefreshCooldown {
			toFetch = append(toFetch, name)
			p.lastRefreshAt[name] = now
		}
	}
	p.mu.Unlock()

	if len(toFetch) == 0 {
		// Even if network fetch is throttled, ensure we still update if model changed and fast cache differs.
		return
	}

	fetched := make(map[string]*QuotaSnapshot, len(toFetch))
	var fetchMu sync.Mutex
	var wg sync.WaitGroup

	for _, name := range toFetch {
		wg.Add(1)
		go func(profName string) {
			defer wg.Done()
			q := p.cfg.Catalog.RefreshQuota(ctx, profName, snap.activeModel)
			if q != nil {
				fetchMu.Lock()
				fetched[profName] = q
				fetchMu.Unlock()
			}
		}(name)
	}
	wg.Wait()

	if len(fetched) == 0 || p.getRunCtx().Err() != nil {
		return
	}

	p.mu.Lock()
	if p.quotaCache[snap.activeModel] == nil {
		p.quotaCache[snap.activeModel] = make(map[string]*QuotaSnapshot)
	}
	for k, v := range fetched {
		p.quotaCache[snap.activeModel][k] = v
	}
	cur, stillOpen := p.sessions[proxySID]
	if !stillOpen {
		p.mu.Unlock()
		return
	}
	sel := cur.selection
	prof := cur.profileName
	model := cur.activeModel
	isPending := cur.pending != nil
	lastErr := cur.lastSwitchErr
	hasActiveSID := cur.backendSessionID != ""
	autoApprove := cur.autoApprove
	quotaFallback := cur.quotaFallback
	rawBackendOpts := append(json.RawMessage(nil), cur.lastBackendConfigOptions...)
	p.mu.Unlock()

	// Build updated option merging fresh results + cached entries.
	quotas := make(map[string]*QuotaSnapshot, len(profiles))
	p.mu.Lock()
	memCache := p.quotaCache[model]
	for _, name := range profiles {
		if q, ok := fetched[name]; ok {
			quotas[name] = q
		} else if memCache != nil && memCache[name] != nil {
			quotas[name] = memCache[name]
		}
	}
	p.mu.Unlock()

	for _, name := range profiles {
		if quotas[name] == nil {
			quotas[name] = p.cfg.Catalog.GetFastQuota(name, model)
		}
	}

	profOpt := BuildProfileConfigOption(sel, prof, model, profiles, quotas)
	baseOpts := rawBackendOpts
	if isPending {
		profOpt = markProfileOptionSwitching(profOpt, prof)
		baseOpts = markModelOptionSwitching(baseOpts)
	} else if lastErr != nil && !hasActiveSID {
		profOpt = markProfileOptionFailed(profOpt, prof, lastErr)
	}
	merged := p.mergeProxyConfigOptions(baseOpts, profOpt, autoApprove, quotaFallback)
	p.emitConfigOptionUpdate(proxySID, merged)
}

func (p *Proxy) getSessionSnapshot(proxySID string) *sessionState {
	if proxySID == "" {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	sess, ok := p.sessions[proxySID]
	if !ok {
		return nil
	}
	copySess := *sess
	copySess.lastBackendConfigOptions = append(json.RawMessage(nil), sess.lastBackendConfigOptions...)
	return &copySess
}

func (p *Proxy) getLiveBackend(profileName string) Backend {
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
		return entry.backend
	}
}

func (p *Proxy) getAnyBackend() Backend {
	p.mu.Lock()
	defer p.mu.Unlock()
	for name, entry := range p.backends {
		select {
		case <-entry.backend.Done():
			delete(p.backends, name)
		default:
			return entry.backend
		}
	}
	return nil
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
