package acpproxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/quaywin/agys/pkg/profile"
)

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
		prevProfile := profileName
		profileName = nextProfile
		backendSID = newBackendSID
		backend = newBackend
		params = rewriteSessionID(msg.Params, proxySID, backendSID)
		if promptCtx.Err() != nil {
			break
		}
		p.emitAgentTextNotice(proxySID, fmt.Sprintf("\n> ⚡ Profile %q hit quota limit — switching to %q and retrying...\n\n", prevProfile, nextProfile))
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
	newParamsCopy := normalizeSessionNewParams(sess.newParams)
	p.mu.Unlock()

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
	newBackendSID, newResMap, openErr := p.finishOpenOrNewSession(ctx, newBackend, nextProfile, oldBackendSID, usedResume, newResRaw, rpcErr, callErr, newParamsCopy)
	if openErr != nil {
		p.releaseBackend(nextProfile)
		markFailedAfterOldClosed(openErr)
		return nil, "", openErr
	}

	p.mu.Lock()
	p.backendToProxy[backendSessionKey{profileName: nextProfile, backendSessionID: newBackendSID}] = proxySID
	p.mu.Unlock()

	newBackendCfgOpts, finalModel, finalThought, finalMode := p.syncSessionSettings(ctx, newBackend, newBackendSID, newResMap["configOptions"], curModel, curThought, curMode)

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
	var rawParams map[string]json.RawMessage
	if prevBackendSID != "" {
		delete(p.backendToProxy, backendSessionKey{profileName: profileName, backendSessionID: prevBackendSID})
	}
	if cur, ok := p.sessions[proxySID]; ok {
		curModel = cur.activeModel
		curThought = cur.activeThoughtLevel
		curMode = cur.activeMode
		rawParams = cur.newParams
	}
	p.mu.Unlock()

	newParamsCopy := normalizeSessionNewParams(rawParams)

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

	newBackendSID, newResMap, openErr := p.finishOpenOrNewSession(ctx, newBackend, profileName, diskSID, usedResume, newResRaw, rpcErr, callErr, newParamsCopy)
	if openErr != nil {
		p.releaseBackend(profileName)
		return nil, "", openErr
	}

	p.mu.Lock()
	p.backendToProxy[backendSessionKey{profileName: profileName, backendSessionID: newBackendSID}] = proxySID
	p.mu.Unlock()

	newBackendCfgOpts, finalModel, finalThought, finalMode := p.syncSessionSettings(ctx, newBackend, newBackendSID, newResMap["configOptions"], curModel, curThought, curMode)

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

func (p *Proxy) finishOpenOrNewSession(
	ctx context.Context,
	backend Backend,
	targetProfile, fallbackSID string,
	usedResume bool,
	newResRaw json.RawMessage,
	rpcErr *RPCError,
	callErr error,
	newParamsCopy map[string]json.RawMessage,
) (string, map[string]json.RawMessage, error) {
	if !usedResume {
		newParamsBytes, _ := json.Marshal(newParamsCopy)
		newResRaw, rpcErr, callErr = backend.Call(ctx, "session/new", newParamsBytes)
	}
	if callErr != nil {
		return "", nil, callErr
	}
	if rpcErr != nil {
		return "", nil, fmt.Errorf("%s", rpcErr.Message)
	}

	newResMap, parseErr := decodeObjectMap(newResRaw)
	if parseErr != nil {
		return "", nil, parseErr
	}
	newBackendSID := decodeStringField(newResMap["sessionId"])
	if newBackendSID == "" && usedResume {
		newBackendSID = fallbackSID
	}
	if newBackendSID == "" {
		return "", nil, fmt.Errorf("profile %q session response missing sessionId", targetProfile)
	}
	return newBackendSID, newResMap, nil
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
