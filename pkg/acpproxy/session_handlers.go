package acpproxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/quaywin/agys/pkg/profile"
	"github.com/quaywin/agys/pkg/session"
)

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

func (p *Proxy) handleSessionNew(ctx context.Context, msg *RPCMessage) {
	selection, targetProfile, err := p.resolveProfileForNewSession(ctx)
	if err != nil {
		p.sendError(msg.ID, -32000, err.Error())
		return
	}

	backend, err := p.ensureBackendWithOptions(ctx, targetProfile, true, true)
	if err != nil {
		p.sendError(msg.ID, -32000, err.Error())
		return
	}
	defer p.endBackendCall(targetProfile, backend)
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
		p.releaseBackendInstance(targetProfile, backend)
		p.sendError(msg.ID, -32000, callErr.Error())
		return
	}
	if rpcErr != nil {
		p.releaseBackendInstance(targetProfile, backend)
		_ = p.out.WriteMessage(&RPCMessage{JSONRPC: "2.0", ID: msg.ID, Error: rpcErr})
		return
	}

	resMap, parseErr := decodeObjectMap(result)
	if parseErr != nil {
		p.releaseBackendInstance(targetProfile, backend)
		p.sendError(msg.ID, -32603, fmt.Sprintf("invalid session/new response: %v", parseErr))
		return
	}

	backendSID := decodeStringField(resMap["sessionId"])
	if backendSID == "" {
		p.releaseBackendInstance(targetProfile, backend)
		p.sendError(msg.ID, -32603, "session/new response missing sessionId")
		return
	}

	newParamsMap, _ := decodeObjectMap(msg.Params)
	rawCfgOpts := resMap["configOptions"]
	model, thoughtLevel, mode := extractModelAndSettings(rawCfgOpts)

	autoApprove := false
	quotaFallback := !p.cfg.LockProfile && profile.IsAuto(selection)
	profOpt := p.buildProfileOptionFast(selection, targetProfile, model)
	proxySID := p.registerSession(&sessionState{
		selection:                selection,
		profileName:              targetProfile,
		backendSessionID:         backendSID,
		boundBackend:             backend,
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

func isEmptyOrNoisySessionTitle(rawTitle string) bool {
	t := strings.TrimSpace(rawTitle)
	if t == "" || session.IsInternalAutomatedSession(t) {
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
	if p.cfg.LockProfile && p.cfg.InitialResolved != "" {
		filtered := make([]Backend, 0, len(liveBackends))
		for _, b := range liveBackends {
			if b.Profile() == p.cfg.InitialResolved {
				filtered = append(filtered, b)
			}
		}
		liveBackends = filtered
	}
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
		var (
			items []SessionListItem
			err   error
		)
		if p.cfg.LockProfile && p.cfg.InitialResolved != "" {
			if sc, ok := p.cfg.Catalog.(ProfileSessionCatalog); ok {
				items, err = sc.ListProfileSessions(listCtx, p.cfg.InitialResolved, req.Cwd, 200)
			} else {
				allItems, listErr := p.cfg.Catalog.ListAllSessions(listCtx, req.Cwd, 200)
				err = listErr
				if listErr == nil {
					for _, it := range allItems {
						if it.Profile == "" || it.Profile == p.cfg.InitialResolved {
							items = append(items, it)
						}
					}
				}
			}
		} else {
			items, err = p.cfg.Catalog.ListAllSessions(listCtx, req.Cwd, 200)
		}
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
			if item.SessionID == "" || session.IsInternalAutomatedSession(item.Title) {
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
		if p.cfg.LockProfile && p.cfg.InitialResolved != "" && item.Profile != "" && item.Profile != p.cfg.InitialResolved {
			continue
		}
		if item.Profile != "" {
			p.sessionOwners[item.SessionID] = item.Profile
		}
		if isEmptyOrNoisySessionTitle(item.Title) || activeEmptyIDs[item.SessionID] {
			continue
		}
		if p.cfg.LockProfile {
			item.Title = strings.TrimSpace(item.Title)
		} else if item.Profile != "" {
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

func (p *Proxy) resolveTargetProfileForSession(ctx context.Context, reqSID string) (string, error) {
	if p.cfg.LockProfile {
		p.mu.Lock()
		targetProfile := p.cfg.InitialResolved
		p.mu.Unlock()
		if targetProfile != "" {
			return targetProfile, nil
		}
	}
	var targetProfile string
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
		return p.resolveAutoCached(ctx)
	}
	return targetProfile, nil
}

func (p *Proxy) handleSessionLoadOrResume(ctx context.Context, msg *RPCMessage) {
	reqSID := extractSessionID(msg.Params)
	existing := p.getSessionSnapshot(reqSID)
	if existing != nil {
		if err := p.waitForPendingSwitch(ctx, existing.proxySessionID); err != nil {
			p.sendError(msg.ID, -32000, err.Error())
			return
		}
		if err := p.waitForSessionWake(ctx, existing.proxySessionID); err != nil {
			p.sendError(msg.ID, -32000, err.Error())
			return
		}
		existing = p.getSessionSnapshot(reqSID)
	}

	var targetProfile, selection string
	var acquiredNewRef bool
	var wasAsleep bool
	var backend Backend
	var existingBackendSID string
	var err error

	if existing != nil {
		targetProfile = existing.profileName
		selection = existing.selection
		existingBackendSID = existing.backendSessionID
		if existingBackendSID != "" && existing.boundBackend != nil {
			backend = p.getLiveBoundBackend(targetProfile, existing.boundBackend)
		}
		if backend == nil || existingBackendSID == "" {
			wasAsleep = true
			backend, existingBackendSID, err = p.ensureSessionAwake(ctx, existing.proxySessionID)
		}
	} else {
		targetProfile, err = p.resolveTargetProfileForSession(ctx, reqSID)
		if err == nil {
			selection = targetProfile
			backend, err = p.ensureBackendWithOptions(ctx, targetProfile, true, true)
			acquiredNewRef = err == nil
		}
	}

	if err != nil {
		p.sendError(msg.ID, -32000, err.Error())
		return
	}
	if wasAsleep || (existing != nil && !acquiredNewRef) {
		if !p.beginBackendCall(targetProfile, backend) {
			backend, existingBackendSID, err = p.ensureSessionAwake(ctx, existing.proxySessionID)
			if err != nil {
				p.sendError(msg.ID, -32000, err.Error())
				return
			}
			_ = p.beginBackendCall(targetProfile, backend)
		}
	}
	defer p.endBackendCall(targetProfile, backend)
	p.closeIdleBackendsExcept(targetProfile)

	params := msg.Params
	var provisionalRegistered bool
	if existing != nil {
		params = rewriteSessionID(params, reqSID, existingBackendSID)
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
				boundBackend:     backend,
				diskProfile:      targetProfile,
				diskSessionID:    reqSID,
				newParams:        newParamsMap,
				quotaFallback:    !p.cfg.LockProfile && profile.IsAuto(selection),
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
			p.releaseBackendInstance(targetProfile, backend)
		}
		p.sendError(msg.ID, -32000, callErr.Error())
		return
	}
	if rpcErr != nil {
		cleanupProvisional()
		if acquiredNewRef {
			p.releaseBackendInstance(targetProfile, backend)
		}
		_ = p.out.WriteMessage(&RPCMessage{JSONRPC: "2.0", ID: msg.ID, Error: rpcErr})
		return
	}

	resMap, parseErr := decodeObjectMap(result)
	if parseErr != nil {
		cleanupProvisional()
		if acquiredNewRef {
			p.releaseBackendInstance(targetProfile, backend)
		}
		p.sendResult(msg.ID, result)
		return
	}

	backendSID := decodeStringField(resMap["sessionId"])
	if backendSID == "" {
		if existing != nil {
			backendSID = existingBackendSID
		} else {
			backendSID = reqSID
		}
	}

	rawCfgOpts := resMap["configOptions"]
	if wasAsleep && existing != nil && backendSID != "" && len(rawCfgOpts) > 0 && string(rawCfgOpts) != "null" &&
		(existing.activeModel != "" || existing.activeThoughtLevel != "" || existing.activeMode != "") {
		rawCfgOpts, _, _, _ = p.syncSessionSettings(ctx, backend, backendSID, rawCfgOpts, existing.activeModel, existing.activeThoughtLevel, existing.activeMode)
	}
	model, thoughtLevel, mode := extractModelAndSettings(rawCfgOpts)

	var proxySID string
	autoApprove := false
	quotaFallback := !p.cfg.LockProfile && profile.IsAuto(selection)
	if existing != nil {
		p.mu.Lock()
		if cur, ok := p.sessions[existing.proxySessionID]; ok {
			cur.hasHistory = true
			cur.hibernated = false
			cur.boundBackend = backend
			if backendSID != "" {
				if cur.backendSessionID != "" && cur.backendSessionID != backendSID {
					delete(p.backendToProxy, backendSessionKey{profileName: cur.profileName, backendSessionID: cur.backendSessionID})
				}
				cur.backendSessionID = backendSID
				cur.diskProfile = cur.profileName
				cur.diskSessionID = backendSID
				p.backendToProxy[backendSessionKey{profileName: cur.profileName, backendSessionID: backendSID}] = existing.proxySessionID
				p.sessionOwners[backendSID] = cur.profileName
			}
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
			cur.boundBackend = backend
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
			boundBackend:             backend,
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
	var forkBackendSID string
	var backend Backend
	var err error
	if existing != nil {
		var resolvedSnap *sessionState
		resolvedSnap, _, forkBackendSID, err = p.resolveSessionBackend(ctx, existing.proxySessionID)
		if err == nil {
			targetProfile = resolvedSnap.profileName
			selection = resolvedSnap.selection
			backend, err = p.ensureBackendWithOptions(ctx, targetProfile, true, true)
		}
	} else {
		targetProfile, err = p.resolveTargetProfileForSession(ctx, reqSID)
		if err == nil {
			selection = targetProfile
			backend, err = p.ensureBackendWithOptions(ctx, targetProfile, true, true)
		}
	}

	if err != nil {
		p.sendError(msg.ID, -32000, err.Error())
		return
	}
	defer p.endBackendCall(targetProfile, backend)
	p.closeIdleBackendsExcept(targetProfile)

	params := msg.Params
	if existing != nil {
		params = rewriteSessionID(params, reqSID, forkBackendSID)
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
		p.releaseBackendInstance(targetProfile, backend)
		p.sendError(msg.ID, -32000, callErr.Error())
		return
	}
	if rpcErr != nil {
		p.releaseBackendInstance(targetProfile, backend)
		_ = p.out.WriteMessage(&RPCMessage{JSONRPC: "2.0", ID: msg.ID, Error: rpcErr})
		return
	}

	resMap, parseErr := decodeObjectMap(result)
	if parseErr != nil {
		p.releaseBackendInstance(targetProfile, backend)
		p.sendResult(msg.ID, result)
		return
	}

	backendSID := decodeStringField(resMap["sessionId"])
	if backendSID == "" {
		p.releaseBackendInstance(targetProfile, backend)
		p.sendError(msg.ID, -32603, "session/fork response missing sessionId")
		return
	}

	rawCfgOpts := resMap["configOptions"]
	model, thoughtLevel, mode := extractModelAndSettings(rawCfgOpts)
	var newParams map[string]json.RawMessage
	autoApprove := false
	quotaFallback := !p.cfg.LockProfile && profile.IsAuto(selection)
	if existing != nil {
		newParams = existing.newParams
		autoApprove = existing.autoApprove
		quotaFallback = !p.cfg.LockProfile && existing.quotaFallback
	}

	profOpt := p.buildProfileOptionFast(selection, targetProfile, model)
	proxySID := p.registerSession(&sessionState{
		selection:                selection,
		profileName:              targetProfile,
		backendSessionID:         backendSID,
		boundBackend:             backend,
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

func (p *Proxy) handleSessionClose(ctx context.Context, msg *RPCMessage) {
	proxySID := extractSessionID(msg.Params)
	if proxySID != "" {
		p.cancelSessionPrompts(proxySID)
	}

	var (
		ps           *pendingSwitch
		profileName  string
		backendSID   string
		boundBackend Backend
		diskProfile  string
		diskSID      string
		hasHistory   bool
		backend      Backend
	)
	for {
		p.mu.Lock()
		sess, ok := p.sessions[proxySID]
		if !ok {
			p.mu.Unlock()
			p.sendError(msg.ID, -32602, fmt.Sprintf("unknown sessionId %q", proxySID))
			return
		}
		if sess.wakeDone != nil {
			waitCh := sess.wakeDone
			p.mu.Unlock()
			select {
			case <-waitCh:
				continue
			case <-ctx.Done():
				p.sendError(msg.ID, -32000, ctx.Err().Error())
				return
			}
		}
		ps = sess.pending
		if ps != nil {
			ps.cancel()
			sess.switchGen++
			sess.pending = nil
		}
		profileName = sess.profileName
		backendSID = sess.backendSessionID
		boundBackend = sess.boundBackend
		diskProfile = sess.diskProfile
		diskSID = sess.diskSessionID
		hasHistory = sess.hasHistory
		if backendSID != "" && boundBackend != nil {
			if entry, exists := p.backends[profileName]; exists && entry.backend == boundBackend {
				backend = entry.backend
			}
			delete(p.backendToProxy, backendSessionKey{profileName: profileName, backendSessionID: backendSID})
		}
		delete(p.sessions, proxySID)
		p.mu.Unlock()
		break
	}

	var result json.RawMessage
	var rpcErr *RPCError
	var callErr error
	if backend != nil && backendSID != "" {
		if p.beginBackendCall(profileName, backend) {
			params := rewriteSessionID(msg.Params, proxySID, backendSID)
			result, rpcErr, callErr = backend.Call(ctx, "session/close", params)
			p.endBackendCall(profileName, backend)
		}
	}

	if boundBackend != nil && backendSID != "" {
		p.releaseBackendInstance(profileName, boundBackend)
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
