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

	var backendSID string
	var profileName string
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
		sess, ok := p.sessions[proxySID]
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
		if sess.lastSwitchErr != nil && !sess.hibernated && sess.backendSessionID == "" {
			errMsg := sess.lastSwitchErr.Error()
			p.mu.Unlock()
			promptCancel()
			p.sendError(msg.ID, -32000, errMsg)
			return
		}
		sess.inFlightPrompts++
		sess.hasHistory = true
		if sess.promptCancels == nil {
			sess.promptCancels = make(map[uint64]context.CancelFunc)
		}
		sess.promptCancels[promptID] = promptCancel
		backendSID = sess.backendSessionID
		profileName = sess.profileName
		var live Backend
		if backendSID != "" && sess.boundBackend != nil {
			if entry, exists := p.backends[profileName]; exists {
				select {
				case <-entry.backend.Done():
					delete(p.backends, profileName)
				default:
					if entry.backend == sess.boundBackend {
						entry.lastActivityAt = time.Now()
						live = entry.backend
					}
				}
			}
		}
		backend = live
		p.mu.Unlock()
		break
	}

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
			if entry, exists := p.backends[cur.profileName]; exists {
				entry.lastActivityAt = time.Now()
			}
		}
		p.mu.Unlock()
		promptCancel()
	}
	defer releasePrompt()

	if backend == nil || backendSID == "" {
		wokenBackend, wokenSID, wakeErr := p.ensureSessionAwake(promptCtx, proxySID)
		if wakeErr != nil {
			releasePrompt()
			p.sendError(msg.ID, -32000, wakeErr.Error())
			return
		}
		backend = wokenBackend
		backendSID = wokenSID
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
			ok = f5 > profile.QuotaThresholdUsableMin && (fw < 0 || fw > profile.QuotaThresholdUsableMin)
		} else if fw >= 0 {
			ok = fw > profile.QuotaThresholdUsableMin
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

	// Skip candidates with weekly quota < 20% unless all viable candidates are below 20%.
	var healthyWeekly []rankedCandidate
	for _, c := range viable {
		if c.fracWk < 0 || c.fracWk >= profile.QuotaThresholdWeeklyMin-1e-6 {
			healthyWeekly = append(healthyWeekly, c)
		}
	}
	if len(healthyWeekly) > 0 {
		viable = healthyWeekly
	}

	// Prefer unactivated candidates (weekly quota == 100% with 5h >= 50%) so their 7-day window starts early.
	var unactivated []rankedCandidate
	for _, c := range viable {
		if profile.IsWeeklyUnactivated(c.frac5h, c.fracWk) {
			unactivated = append(unactivated, c)
		}
	}
	if len(unactivated) > 0 {
		viable = unactivated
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

	newBackend, err := p.ensureBackendWithOptions(ctx, nextProfile, true, true)
	if err != nil {
		return nil, "", err
	}
	defer p.endBackendCall(nextProfile, newBackend)

	p.closeBackendSession(ctx, oldBackend, oldBackendSID)
	p.mu.Lock()
	delete(p.backendToProxy, backendSessionKey{profileName: oldProfile, backendSessionID: oldBackendSID})
	p.mu.Unlock()
	p.releaseBackendInstance(oldProfile, oldBackend)

	markFailedAfterOldClosed := func(failErr error) {
		var sel, prof, model string
		var autoApprove, quotaFallback bool
		var rawBackendOpts json.RawMessage
		p.mu.Lock()
		if cur, exists := p.sessions[proxySID]; exists {
			cur.backendSessionID = ""
			cur.boundBackend = nil
			cur.hibernated = false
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
		p.releaseBackendInstance(nextProfile, newBackend)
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
		cur.boundBackend = newBackend
		cur.diskProfile = nextProfile
		cur.diskSessionID = newBackendSID
		cur.hibernated = false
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

type hibernateTarget struct {
	profileName string
	backend     Backend
	sessions    []hibernateSessionTarget
}

type hibernateSessionTarget struct {
	proxySID    string
	backendSID  string
	diskProfile string
	diskSID     string
	hasHistory  bool
}

func (p *Proxy) hibernateIdleBackends() {
	idleTimeout := p.cfg.IdleTimeout
	if idleTimeout <= 0 {
		return
	}

	now := time.Now()
	var targets []hibernateTarget
	var hibChannels []chan struct{}

	p.mu.Lock()
	for profName, entry := range p.backends {
		select {
		case <-entry.backend.Done():
			delete(p.backends, profName)
			continue
		default:
		}
		if p.pendingCreateCount[profName] > 0 || entry.inFlightCalls > 0 {
			continue
		}
		if entry.lastActivityAt.IsZero() || now.Sub(entry.lastActivityAt) < idleTimeout {
			continue
		}

		busy := false
		var sessTargets []hibernateSessionTarget
		for _, sess := range p.sessions {
			if sess == nil || sess.profileName != profName {
				continue
			}
			if sess.lastSwitchErr != nil && sess.backendSessionID == "" {
				continue
			}
			if sess.inFlightPrompts > 0 || sess.switching || sess.pending != nil || sess.wakeDone != nil {
				busy = true
				break
			}
			sessTargets = append(sessTargets, hibernateSessionTarget{
				proxySID:    sess.proxySessionID,
				backendSID:  sess.backendSessionID,
				diskProfile: sess.diskProfile,
				diskSID:     sess.diskSessionID,
				hasHistory:  sess.hasHistory,
			})
		}
		if busy {
			continue
		}

		delete(p.backends, profName)
		hibDone := make(chan struct{})
		hibChannels = append(hibChannels, hibDone)
		for _, st := range sessTargets {
			if sess, ok := p.sessions[st.proxySID]; ok {
				if st.backendSID != "" {
					delete(p.backendToProxy, backendSessionKey{profileName: profName, backendSessionID: st.backendSID})
				}
				sess.backendSessionID = ""
				sess.boundBackend = nil
				sess.hibernated = true
				sess.wakeDone = hibDone
				if !st.hasHistory {
					sess.diskSessionID = ""
				}
			}
		}
		targets = append(targets, hibernateTarget{
			profileName: profName,
			backend:     entry.backend,
			sessions:    sessTargets,
		})
	}
	p.mu.Unlock()

	if len(targets) == 0 {
		return
	}

	runCtx := p.getRunCtx()
	for idx, t := range targets {
		for _, st := range t.sessions {
			if st.backendSID != "" && t.backend != nil {
				p.closeBackendSession(runCtx, t.backend, st.backendSID)
			}
			if !st.hasHistory {
				delProfile := st.diskProfile
				delSID := st.diskSID
				if delProfile == "" {
					delProfile = t.profileName
				}
				if delSID == "" {
					delSID = st.backendSID
				}
				p.pruneEmptySession(delProfile, delSID, "idle hibernate")
			}
		}
		if t.backend != nil {
			_ = t.backend.Close()
		}
		p.logf("hibernated idle ACP backend for profile %q after %s", t.profileName, idleTimeout)

		hibDone := hibChannels[idx]
		p.mu.Lock()
		for _, st := range t.sessions {
			if cur, ok := p.sessions[st.proxySID]; ok && cur.wakeDone == hibDone {
				cur.wakeDone = nil
			}
		}
		p.mu.Unlock()
		close(hibDone)
	}
}

func (p *Proxy) waitForSessionWake(ctx context.Context, proxySID string) error {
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
		ch := sess.wakeDone
		p.mu.Unlock()
		if ch == nil {
			return nil
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (p *Proxy) acquireSessionBackendCall(ctx context.Context, proxySID string) (*sessionState, Backend, string, func(), error) {
	for {
		snap, backend, backendSID, err := p.resolveSessionBackend(ctx, proxySID)
		if err != nil {
			return nil, nil, "", nil, err
		}
		if p.beginBackendCall(snap.profileName, backend) {
			prof := snap.profileName
			return snap, backend, backendSID, func() { p.endBackendCall(prof, backend) }, nil
		}
		if ctx != nil && ctx.Err() != nil {
			return nil, nil, "", nil, ctx.Err()
		}
	}
}

func (p *Proxy) resolveSessionBackend(ctx context.Context, proxySID string) (*sessionState, Backend, string, error) {
	if err := p.waitForPendingSwitch(ctx, proxySID); err != nil {
		return nil, nil, "", err
	}
	snap := p.getSessionSnapshot(proxySID)
	if snap == nil {
		return nil, nil, "", fmt.Errorf("%w %q", errUnknownSession, proxySID)
	}
	if snap.backendSessionID != "" && snap.boundBackend != nil {
		if b := p.getLiveBoundBackend(snap.profileName, snap.boundBackend); b != nil {
			return snap, b, snap.backendSessionID, nil
		}
	}
	backend, backendSID, err := p.ensureSessionAwake(ctx, proxySID)
	if err != nil {
		return nil, nil, "", err
	}
	if refreshed := p.getSessionSnapshot(proxySID); refreshed != nil {
		snap = refreshed
	}
	return snap, backend, backendSID, nil
}

func (p *Proxy) ensureSessionAwake(ctx context.Context, proxySID string) (Backend, string, error) {
	for {
		if err := p.waitForPendingSwitch(ctx, proxySID); err != nil {
			return nil, "", err
		}

		p.mu.Lock()
		sess, ok := p.sessions[proxySID]
		if !ok {
			p.mu.Unlock()
			return nil, "", fmt.Errorf("%w %q", errUnknownSession, proxySID)
		}
		if sess.pending != nil {
			p.mu.Unlock()
			continue
		}
		if sess.switching {
			p.mu.Unlock()
			return nil, "", errors.New("profile switch in progress")
		}
		if sess.wakeDone != nil {
			waitCh := sess.wakeDone
			p.mu.Unlock()
			select {
			case <-waitCh:
				continue
			case <-ctx.Done():
				return nil, "", ctx.Err()
			}
		}
		if sess.lastSwitchErr != nil && !sess.hibernated && sess.backendSessionID == "" {
			err := sess.lastSwitchErr
			p.mu.Unlock()
			return nil, "", err
		}

		profileName := sess.profileName
		backendSID := sess.backendSessionID
		var live Backend
		if backendSID != "" && sess.boundBackend != nil {
			if entry, exists := p.backends[profileName]; exists {
				select {
				case <-entry.backend.Done():
					delete(p.backends, profileName)
				default:
					if entry.backend == sess.boundBackend {
						entry.lastActivityAt = time.Now()
						live = entry.backend
					}
				}
			}
		}
		if live != nil {
			p.mu.Unlock()
			return live, backendSID, nil
		}

		wakeCh := make(chan struct{})
		sess.wakeDone = wakeCh
		diskSID := sess.diskSessionID
		wasHibernated := sess.hibernated
		p.mu.Unlock()

		backend, newSID, err := p.wakeOrRecoverSessionBackend(ctx, proxySID, profileName, backendSID, diskSID, wasHibernated)

		p.mu.Lock()
		if cur, exists := p.sessions[proxySID]; exists && cur.wakeDone == wakeCh {
			cur.wakeDone = nil
		}
		p.mu.Unlock()
		close(wakeCh)

		if err != nil {
			if wasHibernated {
				return nil, "", fmt.Errorf("failed to resume hibernated session for profile %q: %w", profileName, err)
			}
			return nil, "", fmt.Errorf("backend for profile %q exited and recovery failed: %w", profileName, err)
		}
		return backend, newSID, nil
	}
}

func (p *Proxy) wakeOrRecoverSessionBackend(
	ctx context.Context,
	proxySID, profileName, prevBackendSID, diskSID string,
	wasHibernated bool,
) (Backend, string, error) {
	newBackend, err := p.ensureBackendWithOptions(ctx, profileName, true, true)
	if err != nil {
		return nil, "", err
	}
	defer p.endBackendCall(profileName, newBackend)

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
		p.releaseBackendInstance(profileName, newBackend)
		return nil, "", openErr
	}

	p.mu.Lock()
	p.backendToProxy[backendSessionKey{profileName: profileName, backendSessionID: newBackendSID}] = proxySID
	p.mu.Unlock()

	newBackendCfgOpts, finalModel, finalThought, finalMode := p.syncSessionSettings(ctx, newBackend, newBackendSID, newResMap["configOptions"], curModel, curThought, curMode)

	var sel, effectiveModel string
	var autoApprove, quotaFallback bool
	p.mu.Lock()
	cur, exists := p.sessions[proxySID]
	if !exists {
		delete(p.backendToProxy, backendSessionKey{profileName: profileName, backendSessionID: newBackendSID})
		p.mu.Unlock()
		p.closeAndReleaseBackendSession(newBackend, profileName, newBackendSID)
		return nil, "", fmt.Errorf("%w %q", errUnknownSession, proxySID)
	}
	cur.backendSessionID = newBackendSID
	cur.boundBackend = newBackend
	cur.diskProfile = profileName
	cur.diskSessionID = newBackendSID
	cur.hibernated = false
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
	p.mu.Unlock()

	if !wasHibernated {
		p.emitAgentTextNotice(proxySID, fmt.Sprintf("\n> 🔄 Backend for profile %q restarted — resumed session.\n\n", profileName))
	}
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
		if ctx != nil && ctx.Err() != nil {
			return "", nil, ctx.Err()
		}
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
