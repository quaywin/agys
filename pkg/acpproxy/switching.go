package acpproxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/quaywin/agys/pkg/profile"
)

var errUnknownSession = errors.New("unknown sessionId")

func normalizeSessionNewParams(params map[string]json.RawMessage) map[string]json.RawMessage {
	out := make(map[string]json.RawMessage, len(params)+2)
	for k, v := range params {
		out[k] = v
	}
	if _, hasCwd := out["cwd"]; !hasCwd {
		out["cwd"], _ = json.Marshal(".")
	}
	if _, hasMcp := out["mcpServers"]; !hasMcp {
		out["mcpServers"] = json.RawMessage("[]")
	}
	return out
}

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
	newParamsCopy := normalizeSessionNewParams(sess.newParams)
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

	newBackendCfgOpts, finalModel, finalThought, finalMode := p.syncSessionSettings(ctx, newBackend, newBackendSID, newResMap["configOptions"], curModel, curThought, curMode)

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

	newBackendCfgOpts, finalModel, finalThought, finalMode := p.syncSessionSettings(swCtx, newBackend, newBackendSID, newResMap["configOptions"], curModel, curThought, curMode)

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
	p.mu.Unlock()

	if !usedResume && prevDiskProfile != "" && prevDiskSID != "" && (prevDiskProfile != targetProfile || prevDiskSID != newBackendSID) {
		p.pruneEmptySession(prevDiskProfile, prevDiskSID, "superseded empty fallback")
	}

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

func (p *Proxy) syncSessionSettings(
	ctx context.Context,
	backend Backend,
	backendSID string,
	rawOpts json.RawMessage,
	desiredModel, desiredThought, desiredMode string,
) (updatedOpts json.RawMessage, finalModel, finalThought, finalMode string) {
	newModel, newThought, newMode := extractModelAndSettings(rawOpts)
	updatedOpts = p.syncSettingIfDifferent(ctx, backend, backendSID, "model", desiredModel, newModel, rawOpts)
	updatedOpts = p.syncSettingIfDifferent(ctx, backend, backendSID, "thought_level", desiredThought, newThought, updatedOpts)
	updatedOpts = p.syncSettingIfDifferent(ctx, backend, backendSID, "mode", desiredMode, newMode, updatedOpts)
	finalModel, finalThought, finalMode = extractModelAndSettings(updatedOpts)
	return updatedOpts, finalModel, finalThought, finalMode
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
