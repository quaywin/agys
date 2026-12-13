package acpproxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"
)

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
	p.touchBackend(profileName)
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

func hasValidQuota(snap *QuotaSnapshot) bool {
	return snap != nil && (snap.Fraction5H >= 0 || snap.FractionWeekly >= 0)
}

func quotaSnapshotsEqual(a, b *QuotaSnapshot) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.Fraction5H == b.Fraction5H &&
		a.CompactReset5H == b.CompactReset5H &&
		a.FractionWeekly == b.FractionWeekly &&
		a.CompactResetWeekly == b.CompactResetWeekly &&
		a.Tier == b.Tier &&
		a.Email == b.Email
}

func shouldPreferDiskSnapshot(memSnap, diskSnap *QuotaSnapshot) bool {
	if diskSnap == nil {
		return false
	}
	if memSnap == nil {
		return true
	}
	if !hasValidQuota(memSnap) && hasValidQuota(diskSnap) {
		return true
	}
	if !diskSnap.UpdatedAt.IsZero() && (memSnap.UpdatedAt.IsZero() || diskSnap.UpdatedAt.After(memSnap.UpdatedAt)) {
		return hasValidQuota(diskSnap) || !hasValidQuota(memSnap)
	}
	return false
}

func (p *Proxy) buildProfileOptionFast(selection, resolvedProfile, modelName string) ConfigOption {
	if p.cfg.LockProfile {
		return ConfigOption{}
	}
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
		if hasValidQuota(memCache[name]) {
			return memCache[name]
		}
		var diskSnap *QuotaSnapshot
		if !memOnly {
			diskSnap = p.cfg.Catalog.GetFastQuota(name, modelName)
			if hasValidQuota(diskSnap) {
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
			if existing := p.quotaCache[modelName][k]; existing == nil || !hasValidQuota(existing) {
				p.quotaCache[modelName][k] = v
			}
		}
		p.mu.Unlock()
	}

	return BuildProfileConfigOption(selection, resolvedProfile, modelName, profiles, quotas), stale
}

func (p *Proxy) mergeProxyConfigOptions(rawBackendOpts json.RawMessage, profOpt ConfigOption, autoApprove, quotaFallback bool) json.RawMessage {
	if p.cfg.LockProfile {
		return injectManagedConfigOptions(
			rawBackendOpts,
			false,
			BuildAutoApproveConfigOption(autoApprove),
		)
	}
	return injectProxyConfigOptions(
		rawBackendOpts,
		profOpt,
		BuildAutoApproveConfigOption(autoApprove),
		BuildQuotaFallbackConfigOption(quotaFallback),
	)
}

func (p *Proxy) spawnQuotaRefresh(proxySID string, forceActive bool) {
	if p.cfg.LockProfile {
		return
	}
	parentCtx := p.getRunCtx()
	p.bgWg.Add(1)
	go func() {
		defer p.bgWg.Done()
		ctx, cancel := context.WithTimeout(parentCtx, quotaFetchTimeout)
		defer cancel()
		p.refreshSessionQuotas(ctx, proxySID, forceActive)
	}()
}

type quotaFetchTarget struct {
	profile string
	fresh   bool
}

type sessionQuotaEmitTarget struct {
	proxySID       string
	selection      string
	profile        string
	model          string
	isPending      bool
	lastErr        error
	hasActiveSID   bool
	autoApprove    bool
	quotaFallback  bool
	rawBackendOpts json.RawMessage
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
	var toFetch []quotaFetchTarget

	p.mu.Lock()
	p.cachedProfiles = append([]string(nil), profiles...)
	p.cachedProfilesAt = now
	for _, name := range profiles {
		force := forceActive && name == snap.profileName
		if !force && p.inFlightRefresh[name] > 0 {
			continue
		}
		last, ok := p.lastRefreshAt[name]
		if force || !ok || now.Sub(last) >= quotaRefreshCooldown {
			toFetch = append(toFetch, quotaFetchTarget{profile: name, fresh: force})
			p.inFlightRefresh[name]++
		}
	}
	p.mu.Unlock()

	fetched := make(map[string]*QuotaSnapshot, len(toFetch))
	if len(toFetch) > 0 {
		var fetchMu sync.Mutex
		var wg sync.WaitGroup
		freshCatalog, supportsFresh := p.cfg.Catalog.(FreshQuotaCatalog)

		for _, target := range toFetch {
			wg.Add(1)
			go func(t quotaFetchTarget) {
				defer wg.Done()
				var q *QuotaSnapshot
				if t.fresh && supportsFresh {
					q = freshCatalog.RefreshQuotaFresh(ctx, t.profile, snap.activeModel)
				} else {
					q = p.cfg.Catalog.RefreshQuota(ctx, t.profile, snap.activeModel)
				}
				if q != nil {
					fetchMu.Lock()
					fetched[t.profile] = q
					fetchMu.Unlock()
				}
			}(target)
		}
		wg.Wait()

		finishNow := time.Now()
		p.mu.Lock()
		for _, target := range toFetch {
			if p.inFlightRefresh[target.profile] > 1 {
				p.inFlightRefresh[target.profile]--
			} else {
				delete(p.inFlightRefresh, target.profile)
			}
			if hasValidQuota(fetched[target.profile]) {
				p.lastRefreshAt[target.profile] = finishNow
			} else {
				p.lastRefreshAt[target.profile] = finishNow.Add(-(quotaRefreshCooldown - quotaErrorRetryCooldown))
			}
		}
		p.mu.Unlock()
	}

	if p.getRunCtx().Err() != nil {
		return
	}

	changedModels := make(map[string]bool)
	openModels := map[string]struct{}{snap.activeModel: {}}
	memByModel := make(map[string]map[string]*QuotaSnapshot)

	p.mu.Lock()
	if len(fetched) > 0 {
		if p.quotaCache[snap.activeModel] == nil {
			p.quotaCache[snap.activeModel] = make(map[string]*QuotaSnapshot, len(fetched))
		}
		for k, v := range fetched {
			if !quotaSnapshotsEqual(p.quotaCache[snap.activeModel][k], v) {
				changedModels[snap.activeModel] = true
			}
			p.quotaCache[snap.activeModel][k] = v
		}
	}
	for _, s := range p.sessions {
		if s != nil {
			openModels[s.activeModel] = struct{}{}
		}
	}
	for model := range openModels {
		if src := p.quotaCache[model]; len(src) > 0 {
			cp := make(map[string]*QuotaSnapshot, len(src))
			for k, v := range src {
				cp[k] = v
			}
			memByModel[model] = cp
		}
	}
	p.mu.Unlock()

	// Check local disk cache (0ms) for any profile/model not freshly fetched in this cycle
	// (e.g. model switches within cooldown or disk updates written by CLI/Herdr).
	diskUpdates := make(map[string]map[string]*QuotaSnapshot)
	for model := range openModels {
		memCache := memByModel[model]
		for _, name := range profiles {
			if model == snap.activeModel && fetched[name] != nil {
				continue
			}
			var memSnap *QuotaSnapshot
			if memCache != nil {
				memSnap = memCache[name]
			}
			diskSnap := p.cfg.Catalog.GetFastQuota(name, model)
			if shouldPreferDiskSnapshot(memSnap, diskSnap) {
				if diskUpdates[model] == nil {
					diskUpdates[model] = make(map[string]*QuotaSnapshot)
				}
				diskUpdates[model][name] = diskSnap
				if !quotaSnapshotsEqual(memSnap, diskSnap) {
					changedModels[model] = true
				}
			}
		}
	}

	p.mu.Lock()
	for model, updates := range diskUpdates {
		if p.quotaCache[model] == nil {
			p.quotaCache[model] = make(map[string]*QuotaSnapshot, len(updates))
		}
		for k, v := range updates {
			if shouldPreferDiskSnapshot(p.quotaCache[model][k], v) {
				p.quotaCache[model][k] = v
			}
		}
	}

	var emitTargets []sessionQuotaEmitTarget
	quotasByModel := make(map[string]map[string]*QuotaSnapshot, len(openModels))
	for _, cur := range p.sessions {
		if cur == nil {
			continue
		}
		if !changedModels[cur.activeModel] && !(cur.proxySessionID == proxySID && len(fetched) > 0) {
			continue
		}
		if quotasByModel[cur.activeModel] == nil {
			qMap := make(map[string]*QuotaSnapshot, len(profiles))
			memCache := p.quotaCache[cur.activeModel]
			for _, name := range profiles {
				if memCache != nil && memCache[name] != nil {
					qMap[name] = memCache[name]
				}
			}
			quotasByModel[cur.activeModel] = qMap
		}
		emitTargets = append(emitTargets, sessionQuotaEmitTarget{
			proxySID:       cur.proxySessionID,
			selection:      cur.selection,
			profile:        cur.profileName,
			model:          cur.activeModel,
			isPending:      cur.pending != nil,
			lastErr:        cur.lastSwitchErr,
			hasActiveSID:   cur.backendSessionID != "",
			autoApprove:    cur.autoApprove,
			quotaFallback:  cur.quotaFallback,
			rawBackendOpts: append(json.RawMessage(nil), cur.lastBackendConfigOptions...),
		})
	}
	p.mu.Unlock()

	for _, target := range emitTargets {
		if p.getRunCtx().Err() != nil {
			return
		}
		profOpt := BuildProfileConfigOption(target.selection, target.profile, target.model, profiles, quotasByModel[target.model])
		baseOpts := target.rawBackendOpts
		if target.isPending {
			profOpt = markProfileOptionSwitching(profOpt, target.profile)
			baseOpts = markModelOptionSwitching(baseOpts)
		} else if target.lastErr != nil && !target.hasActiveSID {
			profOpt = markProfileOptionFailed(profOpt, target.profile, target.lastErr)
		}
		merged := p.mergeProxyConfigOptions(baseOpts, profOpt, target.autoApprove, target.quotaFallback)
		p.emitConfigOptionUpdate(target.proxySID, merged)
	}
}
