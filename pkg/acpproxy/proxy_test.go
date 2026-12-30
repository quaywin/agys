package acpproxy

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quaywin/agys/pkg/profile"
	"github.com/quaywin/agys/pkg/session"
)

type migrateCall struct {
	convID string
	src    string
	dest   string
}

type deleteCall struct {
	profileName string
	sessionID   string
}

type fakeCatalog struct {
	mu              sync.Mutex
	profiles        []string
	autoTarget      string
	fastQuotas      map[string]map[string]*QuotaSnapshot // model -> profile -> snap
	freshQuotas     map[string]map[string]*QuotaSnapshot // model -> profile -> snap
	sessionHome     map[string]string
	diskSessions    []SessionListItem
	migrateCalls    []migrateCall
	deletedCalls    []deleteCall
	migrateErr      error
	onMigrate       func(convID, src, dest string)
	onRefresh       func(ctx context.Context, profileName, modelName string) *QuotaSnapshot
	refreshCnt      atomic.Int32
	listProfilesCnt atomic.Int32
	fastQuotaCnt    atomic.Int32
}

func (c *fakeCatalog) ListEnabledProfiles() ([]string, error) {
	c.listProfilesCnt.Add(1)
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, len(c.profiles))
	copy(out, c.profiles)
	return out, nil
}

func (c *fakeCatalog) ResolveAutoProfile(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.autoTarget == "" {
		return "", fmt.Errorf("no profiles")
	}
	return c.autoTarget, nil
}

func (c *fakeCatalog) GetFastQuota(profileName, modelName string) *QuotaSnapshot {
	c.fastQuotaCnt.Add(1)
	c.mu.Lock()
	defer c.mu.Unlock()
	if m, ok := c.fastQuotas[modelName]; ok {
		if q, ok := m[profileName]; ok {
			cp := *q
			return &cp
		}
	}
	if m, ok := c.fastQuotas[""]; ok {
		if q, ok := m[profileName]; ok {
			cp := *q
			return &cp
		}
	}
	return nil
}

func (c *fakeCatalog) RefreshQuota(ctx context.Context, profileName, modelName string) *QuotaSnapshot {
	c.refreshCnt.Add(1)
	c.mu.Lock()
	hook := c.onRefresh
	c.mu.Unlock()
	if hook != nil {
		return hook(ctx, profileName, modelName)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if m, ok := c.freshQuotas[modelName]; ok {
		if q, ok := m[profileName]; ok {
			cp := *q
			return &cp
		}
	}
	if m, ok := c.freshQuotas[""]; ok {
		if q, ok := m[profileName]; ok {
			cp := *q
			return &cp
		}
	}
	return nil
}

func (c *fakeCatalog) ExistsAndEnabled(profileName string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, p := range c.profiles {
		if p == profileName {
			return nil
		}
	}
	return fmt.Errorf("profile %q does not exist", profileName)
}

func (c *fakeCatalog) FindProfileForSession(sessionID string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sessionHome[sessionID]
}

func (c *fakeCatalog) MigrateConversation(convID, srcProfile, destProfile string) error {
	c.mu.Lock()
	c.migrateCalls = append(c.migrateCalls, migrateCall{convID: convID, src: srcProfile, dest: destProfile})
	err := c.migrateErr
	hook := c.onMigrate
	c.mu.Unlock()
	if hook != nil {
		hook(convID, srcProfile, destProfile)
	}
	return err
}

func (c *fakeCatalog) ListAllSessions(ctx context.Context, cwd string, limit int) ([]SessionListItem, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []SessionListItem
	for _, s := range c.diskSessions {
		if cwd != "" && s.Cwd != "" && s.Cwd != cwd {
			continue
		}
		out = append(out, s)
	}
	return out, nil
}

func (c *fakeCatalog) DeleteEmptySession(profileName, sessionID string) error {
	c.mu.Lock()
	c.deletedCalls = append(c.deletedCalls, deleteCall{profileName: profileName, sessionID: sessionID})
	c.mu.Unlock()
	return nil
}

func (c *fakeCatalog) getDeletedCalls() []deleteCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]deleteCall, len(c.deletedCalls))
	copy(out, c.deletedCalls)
	return out
}

type fakeBackendCall struct {
	method string
	params json.RawMessage
}

type fakeBackend struct {
	profileName string
	onServerMsg func(string, *RPCMessage)

	mu        sync.Mutex
	calls     []fakeBackendCall
	notifies  []fakeBackendCall
	responses map[string]*RPCMessage
	closed    bool
	done      chan struct{}
	sessSeq   atomic.Int32

	// Optional custom handler per method
	handler func(b *fakeBackend, ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *RPCError, error)
}

func newFakeBackend(profileName string, onServerMsg func(string, *RPCMessage), handler func(*fakeBackend, context.Context, string, json.RawMessage) (json.RawMessage, *RPCError, error)) *fakeBackend {
	return &fakeBackend{
		profileName: profileName,
		onServerMsg: onServerMsg,
		responses:   make(map[string]*RPCMessage),
		done:        make(chan struct{}),
		handler:     handler,
	}
}

func (b *fakeBackend) Profile() string { return b.profileName }
func (b *fakeBackend) Done() <-chan struct{} {
	return b.done
}

func (b *fakeBackend) Call(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *RPCError, error) {
	b.mu.Lock()
	b.calls = append(b.calls, fakeBackendCall{method: method, params: append(json.RawMessage(nil), params...)})
	b.mu.Unlock()

	if b.handler != nil {
		return b.handler(b, ctx, method, params)
	}
	return b.defaultHandle(method, params)
}

func (b *fakeBackend) defaultHandle(method string, params json.RawMessage) (json.RawMessage, *RPCError, error) {
	switch method {
	case "initialize":
		return json.RawMessage(`{"protocolVersion":1,"agentInfo":{"name":"fake","version":"1.0"}}`), nil, nil
	case "session/new":
		sid := fmt.Sprintf("%s-sess-%d", b.profileName, b.sessSeq.Add(1))
		res, _ := json.Marshal(map[string]any{
			"sessionId": sid,
			"configOptions": []ConfigOption{
				{
					ID:           "model",
					Name:         "Model",
					Category:     "model",
					Type:         "select",
					CurrentValue: "gemini-4-neon",
					Options: []ConfigSelectOption{
						{Value: "gemini-4-neon", Name: "Gemini 4 Neon"},
						{Value: "claude-opus-5-5", Name: "Claude Opus 5.5"},
					},
				},
				{
					ID:           "thought_level",
					Name:         "Thinking Level",
					Category:     "thought_level",
					Type:         "select",
					CurrentValue: "high",
					Options: []ConfigSelectOption{
						{Value: "low", Name: "Low"},
						{Value: "high", Name: "High"},
					},
				},
				{
					ID:           "mode",
					Name:         "Mode",
					Category:     "mode",
					Type:         "select",
					CurrentValue: "default",
					Options: []ConfigSelectOption{
						{Value: "default", Name: "Default"},
						{Value: "auto", Name: "Auto"},
					},
				},
			},
		})
		return res, nil, nil
	case "session/set_config_option":
		var req struct {
			ConfigID string `json:"configId"`
			Value    string `json:"value"`
		}
		_ = json.Unmarshal(params, &req)
		model := "gemini-4-neon"
		if req.ConfigID == "model" {
			model = req.Value
		}
		thought := "high"
		if req.ConfigID == "thought_level" {
			thought = req.Value
		}
		mode := "default"
		if req.ConfigID == "mode" {
			mode = req.Value
		}
		res, _ := json.Marshal(map[string]any{
			"configOptions": []ConfigOption{
				{ID: "model", Name: "Model", Category: "model", Type: "select", CurrentValue: model, Options: []ConfigSelectOption{{Value: model, Name: model}}},
				{ID: "thought_level", Name: "Thinking Level", Category: "thought_level", Type: "select", CurrentValue: thought, Options: []ConfigSelectOption{{Value: thought, Name: thought}}},
				{ID: "mode", Name: "Mode", Category: "mode", Type: "select", CurrentValue: mode, Options: []ConfigSelectOption{{Value: mode, Name: mode}}},
			},
		})
		return res, nil, nil
	case "session/resume":
		sid := extractSessionID(params)
		res, _ := json.Marshal(map[string]any{
			"sessionId": sid,
			"configOptions": []ConfigOption{
				{ID: "model", Name: "Model", Category: "model", Type: "select", CurrentValue: "gemini-4-neon", Options: []ConfigSelectOption{{Value: "gemini-4-neon", Name: "Gemini 4 Neon"}, {Value: "claude-opus-5-5", Name: "Claude Opus 5.5"}}},
				{ID: "thought_level", Name: "Thinking Level", Category: "thought_level", Type: "select", CurrentValue: "high", Options: []ConfigSelectOption{{Value: "low", Name: "Low"}, {Value: "high", Name: "High"}}},
				{ID: "mode", Name: "Mode", Category: "mode", Type: "select", CurrentValue: "default", Options: []ConfigSelectOption{{Value: "default", Name: "Default"}, {Value: "auto", Name: "Auto"}}},
			},
		})
		return res, nil, nil
	case "session/close":
		return json.RawMessage(`{}`), nil, nil
	default:
		return json.RawMessage(`{}`), nil, nil
	}
}

func (b *fakeBackend) Notify(method string, params json.RawMessage) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.notifies = append(b.notifies, fakeBackendCall{method: method, params: append(json.RawMessage(nil), params...)})
	return nil
}

func (b *fakeBackend) Respond(id json.RawMessage, result json.RawMessage, rpcErr *RPCError) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.responses[canonicalIDKey(id)] = &RPCMessage{
		JSONRPC: "2.0",
		ID:      id,
		Result:  result,
		Error:   rpcErr,
	}
	return nil
}

func (b *fakeBackend) Close() error {
	b.mu.Lock()
	already := b.closed
	b.closed = true
	b.mu.Unlock()
	if !already {
		close(b.done)
	}
	return nil
}

func (b *fakeBackend) isClosed() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.closed
}

func (b *fakeBackend) callCount(method string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for _, c := range b.calls {
		if c.method == method {
			n++
		}
	}
	return n
}

type proxyTestHarness struct {
	proxy      *Proxy
	clientIn   io.WriteCloser
	messages   chan *RPCMessage
	runDone    chan error
	stopOnce   sync.Once
	backendsMu sync.Mutex
	backends   map[string][]*fakeBackend
}

func (h *proxyTestHarness) stop() {
	h.stopOnce.Do(func() {
		_ = h.clientIn.Close()
		select {
		case <-h.runDone:
		case <-time.After(3 * time.Second):
		}
	})
}

func startProxyHarnessWithCache(t *testing.T, initialSel, initialResolved string, cat ProfileCatalog, initCache InitResultCache, handler func(*fakeBackend, context.Context, string, json.RawMessage) (json.RawMessage, *RPCError, error)) *proxyTestHarness {
	return startProxyHarnessWithConfig(t, Config{
		InitialSelection: initialSel,
		InitialResolved:  initialResolved,
		Catalog:          cat,
		InitCache:        initCache,
	}, handler)
}

func startProxyHarnessWithConfig(t *testing.T, cfg Config, handler func(*fakeBackend, context.Context, string, json.RawMessage) (json.RawMessage, *RPCError, error)) *proxyTestHarness {
	t.Helper()
	clientInR, clientInW := io.Pipe()
	clientOutR, clientOutW := io.Pipe()

	h := &proxyTestHarness{
		clientIn: clientInW,
		messages: make(chan *RPCMessage, 64),
		runDone:  make(chan error, 1),
		backends: make(map[string][]*fakeBackend),
	}

	cfg.Stdin = clientInR
	cfg.Stdout = clientOutW
	if cfg.Stderr == nil {
		cfg.Stderr = io.Discard
	}
	if cfg.Factory == nil {
		cfg.Factory = func(ctx context.Context, profileName string, args []string, onServerMsg func(string, *RPCMessage)) (Backend, error) {
			fb := newFakeBackend(profileName, onServerMsg, handler)
			h.backendsMu.Lock()
			h.backends[profileName] = append(h.backends[profileName], fb)
			h.backendsMu.Unlock()
			return fb, nil
		}
	}

	p := New(cfg)
	h.proxy = p

	go func() {
		defer close(h.messages)
		r := bufio.NewReader(clientOutR)
		for {
			line, err := readLine(r)
			if len(line) > 0 {
				var msg RPCMessage
				if json.Unmarshal(line, &msg) == nil {
					h.messages <- &msg
				}
			}
			if err != nil {
				return
			}
		}
	}()

	go func() {
		err := p.Run(context.Background())
		_ = clientOutW.Close()
		h.runDone <- err
	}()

	t.Cleanup(func() {
		h.stop()
	})

	return h
}

func startProxyHarness(t *testing.T, initialSel, initialResolved string, cat ProfileCatalog, handler func(*fakeBackend, context.Context, string, json.RawMessage) (json.RawMessage, *RPCError, error)) *proxyTestHarness {
	return startProxyHarnessWithCache(t, initialSel, initialResolved, cat, nil, handler)
}

func (h *proxyTestHarness) send(t *testing.T, msg any) {
	t.Helper()
	data, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("marshal error: %v", err)
	}
	data = append(data, '\n')
	if _, err := h.clientIn.Write(data); err != nil {
		t.Fatalf("write error: %v", err)
	}
}

func (h *proxyTestHarness) waitForID(t *testing.T, idKey string) *RPCMessage {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case msg, ok := <-h.messages:
			if !ok {
				t.Fatalf("output stream closed waiting for id %s", idKey)
			}
			if canonicalIDKey(msg.ID) == idKey {
				return msg
			}
		case <-deadline:
			t.Fatalf("timeout waiting for response id %s", idKey)
		}
	}
}

func (h *proxyTestHarness) waitFor(t *testing.T, desc string, pred func(*RPCMessage) bool) *RPCMessage {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case msg, ok := <-h.messages:
			if !ok {
				t.Fatalf("output stream closed waiting for %s", desc)
			}
			if pred(msg) {
				return msg
			}
		case <-deadline:
			t.Fatalf("timeout waiting for %s", desc)
		}
	}
}

func (h *proxyTestHarness) latestBackend(profileName string) *fakeBackend {
	h.backendsMu.Lock()
	defer h.backendsMu.Unlock()
	list := h.backends[profileName]
	if len(list) == 0 {
		return nil
	}
	return list[len(list)-1]
}

func findConfigOption(t *testing.T, raw json.RawMessage, id string) ConfigOption {
	t.Helper()
	var opts []ConfigOption
	if err := json.Unmarshal(raw, &opts); err != nil {
		t.Fatalf("unmarshal configOptions: %v", err)
	}
	for _, o := range opts {
		if o.ID == id {
			return o
		}
	}
	t.Fatalf("configOption %q not found in %s", id, string(raw))
	return ConfigOption{}
}

func TestProxy_SessionNewInjectsProfileAndQuota(t *testing.T) {
	cat := &fakeCatalog{
		profiles:   []string{"work", "personal"},
		autoTarget: "work",
		fastQuotas: map[string]map[string]*QuotaSnapshot{
			"gemini-4-neon": {
				"work":     {Fraction5H: 0.92, CompactReset5H: "2h15m", FractionWeekly: 0.84, CompactResetWeekly: "4d", Tier: "Pro", Email: "work@co.com"},
				"personal": {Fraction5H: 0.50, CompactReset5H: "1h05m", FractionWeekly: 0.95, CompactResetWeekly: "6d", Tier: "Free", Email: "me@gmail.com"},
			},
			"claude-opus-5-5": {
				"work":     {Fraction5H: 0.30, CompactReset5H: "40m", FractionWeekly: 0.70, CompactResetWeekly: "3d", Tier: "Pro", Email: "work@co.com"},
				"personal": {Fraction5H: 0.88, CompactReset5H: "3h", FractionWeekly: 0.90, CompactResetWeekly: "5d", Tier: "Free", Email: "me@gmail.com"},
			},
		},
	}

	h := startProxyHarness(t, "auto", "work", cat, nil)
	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	initResp := h.waitForID(t, "1")
	if initResp.Error != nil {
		t.Fatalf("initialize error: %+v", initResp.Error)
	}

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": "/tmp", "mcpServers": []any{}}})
	sessResp := h.waitForID(t, "2")
	var res struct {
		SessionID     string          `json:"sessionId"`
		ConfigOptions json.RawMessage `json:"configOptions"`
	}
	if err := json.Unmarshal(sessResp.Result, &res); err != nil {
		t.Fatalf("unmarshal session/new: %v", err)
	}

	profOpt := findConfigOption(t, res.ConfigOptions, ProfileConfigOptionID)
	if profOpt.Category != ProfileConfigCategory || profOpt.Type != "select" || profOpt.CurrentValue != "auto" {
		t.Fatalf("unexpected profile option: %+v", profOpt)
	}
	if len(profOpt.Options) != 3 {
		t.Fatalf("expected 3 options (auto, work, personal), got %d", len(profOpt.Options))
	}
	if profOpt.Options[0].Name != "auto → work · 92%(2h15m)/84%(4d)" {
		t.Errorf("unexpected auto label: %q", profOpt.Options[0].Name)
	}
	if profOpt.Options[1].Name != "work · 92%(2h15m)/84%(4d)" || !strings.Contains(profOpt.Options[1].Description, "5h: 92% (2h15m)") || !strings.Contains(profOpt.Options[1].Description, "Wk: 84% (4d)") {
		t.Errorf("unexpected work option: %+v", profOpt.Options[1])
	}

	// Changing model must preserve agys_profile and recompute quota percentages for Claude.
	h.send(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "session/set_config_option",
		"params":  map[string]any{"sessionId": res.SessionID, "configId": "model", "value": "claude-opus-5-5"},
	})
	modelResp := h.waitForID(t, "3")
	var modelRes struct {
		ConfigOptions json.RawMessage `json:"configOptions"`
	}
	_ = json.Unmarshal(modelResp.Result, &modelRes)
	profAfterModel := findConfigOption(t, modelRes.ConfigOptions, ProfileConfigOptionID)
	if profAfterModel.Options[1].Name != "work · 30%(40m)/70%(3d)" || profAfterModel.Options[2].Name != "personal · 88%(3h)/90%(5d)" {
		t.Errorf("expected recalculated model quotas, got: %+v", profAfterModel.Options)
	}
}

func TestProxy_SwitchProfileClosesIdleBackendAndRewritesSessionID(t *testing.T) {
	cat := &fakeCatalog{
		profiles:   []string{"work", "personal"},
		autoTarget: "work",
		fastQuotas: map[string]map[string]*QuotaSnapshot{
			"": {
				"work":     {Fraction5H: 0.90},
				"personal": {Fraction5H: 0.75},
			},
		},
	}

	var workPromptSID, personalPromptSID string
	h := startProxyHarness(t, "work", "work", cat, func(b *fakeBackend, ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *RPCError, error) {
		if method == "session/prompt" {
			sid := extractSessionID(params)
			if b.profileName == "work" {
				workPromptSID = sid
			} else {
				personalPromptSID = sid
			}
			// Emit a backend session/update notification
			notif, _ := json.Marshal(map[string]any{
				"sessionId": sid,
				"update":    map[string]any{"sessionUpdate": "agent_message_chunk", "text": "from-" + b.profileName},
			})
			b.onServerMsg(b.profileName, &RPCMessage{JSONRPC: "2.0", Method: "session/update", Params: notif})
			return json.RawMessage(`{"stopReason":"end_turn"}`), nil, nil
		}
		return b.defaultHandle(method, params)
	})

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	h.waitForID(t, "1")

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": "/repo", "mcpServers": []any{}}})
	r2 := h.waitForID(t, "2")
	var s2 struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(r2.Result, &s2)
	proxySID := s2.SessionID

	// Select a non-default mode to verify it carries over to the switched profile.
	h.send(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "session/set_config_option",
		"params":  map[string]any{"sessionId": proxySID, "configId": "mode", "value": "auto"},
	})
	h.waitForID(t, "3")

	workBackend := h.latestBackend("work")

	// Switch profile from work -> personal
	h.send(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      4,
		"method":  "session/set_config_option",
		"params":  map[string]any{"sessionId": proxySID, "configId": ProfileConfigOptionID, "value": "personal"},
	})
	r4 := h.waitForID(t, "4")
	if r4.Error != nil {
		t.Fatalf("switch profile failed: %+v", r4.Error)
	}
	var s4 struct {
		ConfigOptions json.RawMessage `json:"configOptions"`
	}
	_ = json.Unmarshal(r4.Result, &s4)
	if got := findConfigOption(t, s4.ConfigOptions, ProfileConfigOptionID).CurrentValue; got != "personal" {
		t.Errorf("expected currentValue=personal, got %q", got)
	}
	if gotMode := findConfigOption(t, s4.ConfigOptions, "mode").CurrentValue; gotMode != "auto" {
		t.Errorf("expected mode=auto preserved across profile switch, got %q", gotMode)
	}

	// Wait for config_option_update notification emitted immediately on switch
	h.waitFor(t, "config_option_update", func(m *RPCMessage) bool {
		if m.Method != "session/update" {
			return false
		}
		return strings.Contains(string(m.Params), `"config_option_update"`) && strings.Contains(string(m.Params), `"personal"`)
	})

	if err := h.proxy.waitForPendingSwitch(context.Background(), proxySID); err != nil {
		t.Fatalf("waitForPendingSwitch failed: %v", err)
	}

	if !workBackend.isClosed() {
		t.Errorf("expected idle work backend to be closed after switching away")
	}
	cat.mu.Lock()
	migCount := len(cat.migrateCalls)
	cat.mu.Unlock()
	if migCount != 1 {
		t.Errorf("expected single MigrateConversation call to keep canonical sessionId, got %d", migCount)
	}

	personalBackend := h.latestBackend("personal")
	if personalBackend == nil || personalBackend.callCount("initialize") != 1 {
		t.Fatalf("expected personal backend to replay initialize once")
	}
	if personalBackend.callCount("session/resume") != 1 {
		t.Errorf("expected personal backend to call session/resume once, got %d", personalBackend.callCount("session/resume"))
	}

	// Send prompt on same proxySID -> must route cleanly to personalBackend with canonical sessionId
	h.send(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      5,
		"method":  "session/prompt",
		"params":  map[string]any{"sessionId": proxySID, "prompt": []any{map[string]any{"type": "text", "text": "hi"}}},
	})
	chunkMsg := h.waitFor(t, "prompt chunk", func(m *RPCMessage) bool {
		return m.Method == "session/update" && strings.Contains(string(m.Params), "from-personal")
	})
	if extractSessionID(chunkMsg.Params) != proxySID {
		t.Errorf("expected proxySID %q in notification, got %q", proxySID, extractSessionID(chunkMsg.Params))
	}
	r5 := h.waitForID(t, "5")
	if r5.Error != nil {
		t.Fatalf("follow-up prompt failed: %+v", r5.Error)
	}

	if workPromptSID != "" {
		t.Errorf("work backend should not receive prompt after switch, got %q", workPromptSID)
	}
	if personalPromptSID != proxySID {
		t.Errorf("expected personal backend to receive canonical sessionId %q, got %q", proxySID, personalPromptSID)
	}
}

func TestProxy_MultiTabConcurrentDifferentProfilesAndBidirectionalRequests(t *testing.T) {
	cat := &fakeCatalog{
		profiles:   []string{"work", "personal"},
		autoTarget: "work",
	}

	h := startProxyHarness(t, "work", "work", cat, func(b *fakeBackend, ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *RPCError, error) {
		if method == "session/prompt" {
			sid := extractSessionID(params)
			// Backend sends a server-initiated permission request to client while prompt is running
			permParams, _ := json.Marshal(map[string]any{
				"sessionId": sid,
				"toolCall":  map[string]any{"title": "edit-" + b.profileName},
			})
			b.onServerMsg(b.profileName, &RPCMessage{
				JSONRPC: "2.0",
				ID:      json.RawMessage(`99`), // Intentionally identical backend ID across both profiles!
				Method:  "session/request_permission",
				Params:  permParams,
			})
			// Wait until fakeBackend receives response to ID 99
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				b.mu.Lock()
				resp := b.responses["99"]
				b.mu.Unlock()
				if resp != nil {
					return json.RawMessage(`{"stopReason":"end_turn","profile":"` + b.profileName + `"}`), nil, nil
				}
				time.Sleep(10 * time.Millisecond)
			}
			return nil, &RPCError{Code: -32000, Message: "permission timeout"}, nil
		}
		return b.defaultHandle(method, params)
	})

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	h.waitForID(t, "1")

	// Tab 1: work
	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": "/repo", "mcpServers": []any{}}})
	r2 := h.waitForID(t, "2")
	var tab1 struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(r2.Result, &tab1)

	// Tab 2: starts as work then switches to personal while Tab 1 remains open on work
	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 3, "method": "session/new", "params": map[string]any{"cwd": "/repo", "mcpServers": []any{}}})
	r3 := h.waitForID(t, "3")
	var tab2 struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(r3.Result, &tab2)

	h.send(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      4,
		"method":  "session/set_config_option",
		"params":  map[string]any{"sessionId": tab2.SessionID, "configId": ProfileConfigOptionID, "value": "personal"},
	})
	h.waitForID(t, "4")
	if err := h.proxy.waitForPendingSwitch(context.Background(), tab2.SessionID); err != nil {
		t.Fatalf("waitForPendingSwitch tab2 failed: %v", err)
	}

	workB := h.latestBackend("work")
	personalB := h.latestBackend("personal")
	if workB.isClosed() || personalB.isClosed() {
		t.Fatalf("both work and personal backends must remain alive concurrently")
	}

	// Start prompts concurrently on both Tab 1 (work) and Tab 2 (personal)
	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 10, "method": "session/prompt", "params": map[string]any{"sessionId": tab1.SessionID}})
	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 11, "method": "session/prompt", "params": map[string]any{"sessionId": tab2.SessionID}})

	// Answer both server-initiated permission requests regardless of arrival order
	answered := 0
	var gotResp10, gotResp11 bool
	deadline := time.After(3 * time.Second)
	for !(gotResp10 && gotResp11) {
		select {
		case msg := <-h.messages:
			if msg.Method == "session/request_permission" {
				answered++
				sid := extractSessionID(msg.Params)
				outcome := "allow-unknown"
				if sid == tab1.SessionID && strings.Contains(string(msg.Params), "edit-work") {
					outcome = "allow-work"
				} else if sid == tab2.SessionID && strings.Contains(string(msg.Params), "edit-personal") {
					outcome = "allow-personal"
				} else {
					t.Errorf("mismatched session/toolCall routing: sid=%s params=%s", sid, string(msg.Params))
				}
				h.send(t, map[string]any{
					"jsonrpc": "2.0",
					"id":      msg.ID,
					"result":  map[string]any{"outcome": outcome},
				})
			} else if canonicalIDKey(msg.ID) == "10" {
				if msg.Error != nil {
					t.Fatalf("prompt 10 error: %+v", msg.Error)
				}
				gotResp10 = true
			} else if canonicalIDKey(msg.ID) == "11" {
				if msg.Error != nil {
					t.Fatalf("prompt 11 error: %+v", msg.Error)
				}
				gotResp11 = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for concurrent prompt completion (answered=%d, r10=%v, r11=%v)", answered, gotResp10, gotResp11)
		}
	}

	workB.mu.Lock()
	wResp := workB.responses["99"]
	workB.mu.Unlock()
	personalB.mu.Lock()
	pResp := personalB.responses["99"]
	personalB.mu.Unlock()

	if wResp == nil || !strings.Contains(string(wResp.Result), "allow-work") {
		t.Errorf("expected work backend to get allow-work, got %+v", wResp)
	}
	if pResp == nil || !strings.Contains(string(pResp.Result), "allow-personal") {
		t.Errorf("expected personal backend to get allow-personal, got %+v", pResp)
	}
}

func TestProxy_MultiTabSameProfileSharesBackendAndTracksRefCount(t *testing.T) {
	cat := &fakeCatalog{
		profiles:   []string{"work"},
		autoTarget: "work",
	}
	h := startProxyHarness(t, "work", "work", cat, nil)

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	h.waitForID(t, "1")

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": "/repo", "mcpServers": []any{}}})
	r2 := h.waitForID(t, "2")
	var s2 struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(r2.Result, &s2)

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 3, "method": "session/new", "params": map[string]any{"cwd": "/repo", "mcpServers": []any{}}})
	r3 := h.waitForID(t, "3")
	var s3 struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(r3.Result, &s3)

	if s2.SessionID == "" || s3.SessionID == "" || s2.SessionID == s3.SessionID {
		t.Fatalf("expected two distinct sessionIds, got %q and %q", s2.SessionID, s3.SessionID)
	}
	if len(h.backends["work"]) != 1 {
		t.Fatalf("expected 1 shared backend for work, got %d", len(h.backends["work"]))
	}
	workB := h.latestBackend("work")

	// Closing Tab 1 must keep backend alive for Tab 2
	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 4, "method": "session/close", "params": map[string]any{"sessionId": s2.SessionID}})
	h.waitForID(t, "4")
	if workB.isClosed() {
		t.Fatalf("backend should stay alive while Tab 2 is open")
	}

	// Closing Tab 2 drops refCount to 0 -> backend closes
	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 5, "method": "session/close", "params": map[string]any{"sessionId": s3.SessionID}})
	r5 := h.waitForID(t, "5")
	if r5.Error != nil {
		t.Fatalf("follow-up prompt failed: %+v", r5.Error)
	}
	if !workB.isClosed() {
		t.Fatalf("expected backend to close once all sessions closed")
	}
}

func TestProxy_RejectsSwitchWhilePromptInFlight(t *testing.T) {
	cat := &fakeCatalog{
		profiles:   []string{"work", "personal"},
		autoTarget: "work",
	}

	promptEntered := make(chan struct{})
	releasePrompt := make(chan struct{})
	h := startProxyHarness(t, "work", "work", cat, func(b *fakeBackend, ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *RPCError, error) {
		if method == "session/prompt" {
			close(promptEntered)
			<-releasePrompt
			return json.RawMessage(`{"stopReason":"end_turn"}`), nil, nil
		}
		return b.defaultHandle(method, params)
	})

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	h.waitForID(t, "1")
	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": "/repo", "mcpServers": []any{}}})
	r2 := h.waitForID(t, "2")
	var s2 struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(r2.Result, &s2)

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 3, "method": "session/prompt", "params": map[string]any{"sessionId": s2.SessionID}})
	<-promptEntered

	h.send(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      4,
		"method":  "session/set_config_option",
		"params":  map[string]any{"sessionId": s2.SessionID, "configId": ProfileConfigOptionID, "value": "personal"},
	})
	r4 := h.waitForID(t, "4")
	if r4.Error == nil || !strings.Contains(r4.Error.Message, "prompt is in progress") {
		t.Fatalf("expected rejection during in-flight prompt, got %+v", r4)
	}

	close(releasePrompt)
	h.waitForID(t, "3")
}

func TestProxy_BackgroundQuotaRefreshAndBackendConfigOptionUpdate(t *testing.T) {
	cat := &fakeCatalog{
		profiles:   []string{"work", "personal"},
		autoTarget: "work",
		fastQuotas: map[string]map[string]*QuotaSnapshot{
			"gemini-4-neon": {
				"work": {Fraction5H: 0.90},
			},
		},
		freshQuotas: map[string]map[string]*QuotaSnapshot{
			"gemini-4-neon": {
				"work":     {Fraction5H: 0.85, CompactReset5H: "2h"},
				"personal": {Fraction5H: 0.99, CompactReset5H: "4h50m"},
			},
		},
	}

	h := startProxyHarness(t, "work", "work", cat, nil)
	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	h.waitForID(t, "1")
	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": "/repo", "mcpServers": []any{}}})
	r2 := h.waitForID(t, "2")
	var s2 struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(r2.Result, &s2)

	// Background refresh should push config_option_update with fresh quotas
	updMsg := h.waitFor(t, "background quota config_option_update", func(m *RPCMessage) bool {
		return m.Method == "session/update" && strings.Contains(string(m.Params), "personal · 99%(4h50m)")
	})
	if !strings.Contains(string(updMsg.Params), "work · 85%(2h)") {
		t.Errorf("expected refreshed work 85%%(2h) in update: %s", string(updMsg.Params))
	}

	// Backend-initiated config_option_update must still retain agys_profile
	workB := h.latestBackend("work")
	backendUpd, _ := json.Marshal(map[string]any{
		"sessionId": s2.SessionID,
		"update": map[string]any{
			"sessionUpdate": "config_option_update",
			"configOptions": []ConfigOption{
				{ID: "model", Name: "Model", Category: "model", Type: "select", CurrentValue: "gemini-4-neon", Options: []ConfigSelectOption{{Value: "gemini-4-neon", Name: "Gemini 4 Neon"}}},
			},
		},
	})
	workB.onServerMsg("work", &RPCMessage{JSONRPC: "2.0", Method: "session/update", Params: backendUpd})

	msg := h.waitFor(t, "backend config_option_update with injected profile", func(m *RPCMessage) bool {
		return m.Method == "session/update" && strings.Contains(string(m.Params), `"config_option_update"`) && strings.Contains(string(m.Params), ProfileConfigOptionID)
	})
	if !strings.Contains(string(msg.Params), `"model"`) {
		t.Errorf("expected model option preserved alongside agys_profile: %s", string(msg.Params))
	}
}

func TestProxy_SwitchProfileMigratesAndResumesAfterPrompt(t *testing.T) {
	cat := &fakeCatalog{
		profiles:   []string{"work", "personal"},
		autoTarget: "work",
	}

	var mu sync.Mutex
	var events []string
	h := startProxyHarness(t, "work", "work", cat, func(b *fakeBackend, ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *RPCError, error) {
		mu.Lock()
		events = append(events, b.profileName+":"+method+":"+extractSessionID(params))
		mu.Unlock()
		return b.defaultHandle(method, params)
	})

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	h.waitForID(t, "1")

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": "/repo", "mcpServers": []any{}}})
	r2 := h.waitForID(t, "2")
	var s2 struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(r2.Result, &s2)
	proxySID := s2.SessionID

	// Send first prompt on work so the session has conversation history.
	h.send(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "session/prompt",
		"params":  map[string]any{"sessionId": proxySID, "prompt": []any{map[string]any{"type": "text", "text": "hello"}}},
	})
	h.waitForID(t, "3")

	workB := h.latestBackend("work")

	// Switch profile mid-conversation: work -> personal
	h.send(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      4,
		"method":  "session/set_config_option",
		"params":  map[string]any{"sessionId": proxySID, "configId": ProfileConfigOptionID, "value": "personal"},
	})
	r4 := h.waitForID(t, "4")
	if r4.Error != nil {
		t.Fatalf("switch profile failed: %+v", r4.Error)
	}

	cat.mu.Lock()
	migs := append([]migrateCall(nil), cat.migrateCalls...)
	cat.mu.Unlock()
	if len(migs) != 1 || migs[0].convID != proxySID || migs[0].src != "work" || migs[0].dest != "personal" {
		t.Fatalf("expected single MigrateConversation(%q, work, personal), got %+v", proxySID, migs)
	}

	personalB := h.latestBackend("personal")
	if personalB == nil {
		t.Fatalf("expected personal backend to be spawned")
	}
	if personalB.callCount("session/resume") != 1 {
		t.Errorf("expected session/resume called once on personal backend, got %d", personalB.callCount("session/resume"))
	}
	if personalB.callCount("session/new") != 0 {
		t.Errorf("expected session/new NOT called when session/resume succeeded, got %d", personalB.callCount("session/new"))
	}
	if !workB.isClosed() {
		t.Errorf("expected idle work backend to be closed after migration")
	}

	// Verify work closed its session before personal resumed it.
	mu.Lock()
	evSnapshot := append([]string(nil), events...)
	mu.Unlock()
	closeIdx, resumeIdx := -1, -1
	for i, ev := range evSnapshot {
		if ev == "work:session/close:"+proxySID && closeIdx == -1 {
			closeIdx = i
		}
		if ev == "personal:session/resume:"+proxySID && resumeIdx == -1 {
			resumeIdx = i
		}
	}
	if closeIdx == -1 || resumeIdx == -1 || closeIdx >= resumeIdx {
		t.Errorf("expected work:session/close before personal:session/resume, events=%v", evSnapshot)
	}

	// Follow-up prompt must route to personal with the migrated conversation ID.
	h.send(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      5,
		"method":  "session/prompt",
		"params":  map[string]any{"sessionId": proxySID, "prompt": []any{map[string]any{"type": "text", "text": "continue"}}},
	})
	r5 := h.waitForID(t, "5")
	if r5.Error != nil {
		t.Fatalf("follow-up prompt failed: %+v", r5.Error)
	}

	mu.Lock()
	lastEv := events[len(events)-1]
	mu.Unlock()
	if lastEv != "personal:session/prompt:"+proxySID {
		t.Errorf("expected follow-up prompt on personal with %q, got %q", proxySID, lastEv)
	}
}

func TestProxy_SwitchProfileFallsBackToNewIfMigrationOrResumeFails(t *testing.T) {
	// Case 1: MigrateConversation returns error -> falls back to session/new
	cat := &fakeCatalog{
		profiles:   []string{"work", "personal"},
		autoTarget: "work",
		migrateErr: fmt.Errorf("disk busy"),
	}
	h := startProxyHarness(t, "work", "work", cat, nil)
	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	h.waitForID(t, "1")
	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": "/repo", "mcpServers": []any{}}})
	r2 := h.waitForID(t, "2")
	var s2 struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(r2.Result, &s2)

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 3, "method": "session/prompt", "params": map[string]any{"sessionId": s2.SessionID}})
	h.waitForID(t, "3")

	h.send(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      4,
		"method":  "session/set_config_option",
		"params":  map[string]any{"sessionId": s2.SessionID, "configId": ProfileConfigOptionID, "value": "personal"},
	})
	r4 := h.waitForID(t, "4")
	if r4.Error != nil {
		t.Fatalf("expected clean fallback when migration fails, got error: %+v", r4.Error)
	}
	personalB := h.latestBackend("personal")
	if personalB.callCount("session/new") != 1 || personalB.callCount("session/resume") != 0 {
		t.Errorf("expected fallback to session/new on migration failure (new=%d, resume=%d)", personalB.callCount("session/new"), personalB.callCount("session/resume"))
	}

	// Case 2: MigrateConversation succeeds, session/resume returns RPC error -> falls back to session/new
	// and preserves bidirectional sessionId rewriting between proxySID and backendSID.
	cat2 := &fakeCatalog{
		profiles:   []string{"work", "personal"},
		autoTarget: "work",
	}
	var personalPromptBackendSID string
	h2 := startProxyHarness(t, "work", "work", cat2, func(b *fakeBackend, ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *RPCError, error) {
		if method == "session/resume" {
			return nil, &RPCError{Code: -32000, Message: "corrupt db"}, nil
		}
		if b.profileName == "personal" && method == "session/prompt" {
			personalPromptBackendSID = extractSessionID(params)
			notif, _ := json.Marshal(map[string]any{
				"sessionId": personalPromptBackendSID,
				"update":    map[string]any{"sessionUpdate": "agent_message_chunk", "text": "fallback-reply"},
			})
			b.onServerMsg("personal", &RPCMessage{JSONRPC: "2.0", Method: "session/update", Params: notif})
			return json.RawMessage(`{"stopReason":"end_turn"}`), nil, nil
		}
		return b.defaultHandle(method, params)
	})
	h2.send(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	h2.waitForID(t, "1")
	h2.send(t, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": "/repo", "mcpServers": []any{}}})
	r22 := h2.waitForID(t, "2")
	var s22 struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(r22.Result, &s22)

	h2.send(t, map[string]any{"jsonrpc": "2.0", "id": 3, "method": "session/prompt", "params": map[string]any{"sessionId": s22.SessionID}})
	h2.waitForID(t, "3")

	h2.send(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      4,
		"method":  "session/set_config_option",
		"params":  map[string]any{"sessionId": s22.SessionID, "configId": ProfileConfigOptionID, "value": "personal"},
	})
	r24 := h2.waitForID(t, "4")
	if r24.Error != nil {
		t.Fatalf("expected clean fallback when session/resume fails, got error: %+v", r24.Error)
	}
	personalB2 := h2.latestBackend("personal")
	if personalB2.callCount("session/resume") != 1 || personalB2.callCount("session/new") != 1 {
		t.Errorf("expected session/resume attempt followed by session/new fallback (resume=%d, new=%d)", personalB2.callCount("session/resume"), personalB2.callCount("session/new"))
	}

	h2.send(t, map[string]any{"jsonrpc": "2.0", "id": 5, "method": "session/prompt", "params": map[string]any{"sessionId": s22.SessionID}})
	chunk := h2.waitFor(t, "fallback prompt chunk", func(m *RPCMessage) bool {
		return m.Method == "session/update" && strings.Contains(string(m.Params), "fallback-reply")
	})
	if extractSessionID(chunk.Params) != s22.SessionID {
		t.Errorf("expected rewritten proxy sessionId %q on fallback update, got %q", s22.SessionID, extractSessionID(chunk.Params))
	}
	r25 := h2.waitForID(t, "5")
	if r25.Error != nil {
		t.Fatalf("follow-up prompt after fallback failed: %+v", r25.Error)
	}
	if personalPromptBackendSID == "" || personalPromptBackendSID == s22.SessionID {
		t.Errorf("expected fallback personal backend to receive its own new backendSessionId != %q, got %q", s22.SessionID, personalPromptBackendSID)
	}
}

func TestProxy_ConcurrentQuotaCacheAccessNoRace(t *testing.T) {
	cat := &fakeCatalog{
		profiles:   []string{"work", "personal"},
		autoTarget: "work",
		freshQuotas: map[string]map[string]*QuotaSnapshot{
			"gemini-4-neon": {
				"work":     {Fraction5H: 0.85, FractionWeekly: 0.90},
				"personal": {Fraction5H: 0.95, FractionWeekly: 0.98},
			},
		},
	}

	h := startProxyHarness(t, "work", "work", cat, nil)
	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	h.waitForID(t, "1")
	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": "/repo", "mcpServers": []any{}}})
	r2 := h.waitForID(t, "2")
	var s2 struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(r2.Result, &s2)

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			opt := h.proxy.buildProfileOptionFast("work", "work", "gemini-4-neon")
			if opt.ID != ProfileConfigOptionID {
				t.Errorf("unexpected opt ID: %s", opt.ID)
			}
		}()
		go func() {
			defer wg.Done()
			h.proxy.refreshSessionQuotas(context.Background(), s2.SessionID, true)
		}()
	}
	wg.Wait()
}

func TestProxy_SwitchProfilePreservesUsageUpdateDuringSyncAndClosesBeforeMigrate(t *testing.T) {
	cat := &fakeCatalog{
		profiles:   []string{"work", "personal"},
		autoTarget: "work",
	}

	var workClosedBeforeMigrate atomic.Bool
	var h *proxyTestHarness
	cat.onMigrate = func(convID, src, dest string) {
		if wb := h.latestBackend("work"); wb != nil && wb.isClosed() {
			workClosedBeforeMigrate.Store(true)
		}
	}

	h = startProxyHarness(t, "work", "work", cat, func(b *fakeBackend, ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *RPCError, error) {
		if b.profileName == "personal" && method == "session/set_config_option" {
			// Emit usage_update while syncSettingIfDifferent is still running during profile switch.
			sid := extractSessionID(params)
			upd, _ := json.Marshal(map[string]any{
				"sessionId": sid,
				"update": map[string]any{
					"sessionUpdate": "usage_update",
					"used":          42,
					"size":          1000,
				},
			})
			b.onServerMsg("personal", &RPCMessage{JSONRPC: "2.0", Method: "session/update", Params: upd})
		}
		return b.defaultHandle(method, params)
	})

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	h.waitForID(t, "1")
	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": "/repo", "mcpServers": []any{}}})
	r2 := h.waitForID(t, "2")
	var s2 struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(r2.Result, &s2)

	// Select non-default mode so handleSwitchProfile triggers syncSettingIfDifferent on personal.
	h.send(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "session/set_config_option",
		"params":  map[string]any{"sessionId": s2.SessionID, "configId": "mode", "value": "auto"},
	})
	h.waitForID(t, "3")

	// Send a prompt so mid-conversation migration triggers.
	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 4, "method": "session/prompt", "params": map[string]any{"sessionId": s2.SessionID}})
	h.waitForID(t, "4")

	// Switch work -> personal.
	h.send(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      5,
		"method":  "session/set_config_option",
		"params":  map[string]any{"sessionId": s2.SessionID, "configId": ProfileConfigOptionID, "value": "personal"},
	})

	usageMsg := h.waitFor(t, "usage_update emitted during syncSettingIfDifferent", func(m *RPCMessage) bool {
		return m.Method == "session/update" && strings.Contains(string(m.Params), `"usage_update"`)
	})
	if extractSessionID(usageMsg.Params) != s2.SessionID {
		t.Errorf("expected usage_update rewritten to %q, got %q", s2.SessionID, extractSessionID(usageMsg.Params))
	}

	r5 := h.waitForID(t, "5")
	if r5.Error != nil {
		t.Fatalf("switch failed: %+v", r5.Error)
	}
	if !workClosedBeforeMigrate.Load() {
		t.Errorf("expected idle work backend to be closed before MigrateConversation runs")
	}
}

func TestProxy_LazySwitchRepliesImmediatelyAndPromptWaitsForReady(t *testing.T) {
	cat := &fakeCatalog{
		profiles:   []string{"work", "personal"},
		autoTarget: "work",
	}

	personalNewStarted := make(chan struct{})
	releasePersonalNew := make(chan struct{})
	var personalPromptCount atomic.Int32

	h := startProxyHarness(t, "work", "work", cat, func(b *fakeBackend, ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *RPCError, error) {
		if b.profileName == "personal" && (method == "session/resume" || method == "session/new") {
			close(personalNewStarted)
			select {
			case <-releasePersonalNew:
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			}
		}
		if b.profileName == "personal" && method == "session/prompt" {
			personalPromptCount.Add(1)
			return json.RawMessage(`{"stopReason":"end_turn"}`), nil, nil
		}
		return b.defaultHandle(method, params)
	})

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	h.waitForID(t, "1")
	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": "/repo", "mcpServers": []any{}}})
	r2 := h.waitForID(t, "2")
	var s2 struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(r2.Result, &s2)
	workB := h.latestBackend("work")

	// Switching work -> personal must reply immediately even while personal's session/new is blocked.
	tStart := time.Now()
	h.send(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "session/set_config_option",
		"params":  map[string]any{"sessionId": s2.SessionID, "configId": ProfileConfigOptionID, "value": "personal"},
	})
	r3 := h.waitForID(t, "3")
	if r3.Error != nil {
		t.Fatalf("lazy switch failed: %+v", r3.Error)
	}
	if elapsed := time.Since(tStart); elapsed > 200*time.Millisecond {
		t.Errorf("expected immediate lazy switch response (<200ms), took %v", elapsed)
	}
	var s3 struct {
		ConfigOptions json.RawMessage `json:"configOptions"`
	}
	_ = json.Unmarshal(r3.Result, &s3)
	profSwitching := findConfigOption(t, s3.ConfigOptions, ProfileConfigOptionID)
	var switchingLabel string
	for _, o := range profSwitching.Options {
		if o.Value == "personal" {
			switchingLabel = o.Name
		}
	}
	if switchingLabel != "personal · ⏳" {
		t.Errorf("expected immediate switching label 'personal · ⏳', got %q", switchingLabel)
	}
	modelSwitching := findConfigOption(t, s3.ConfigOptions, "model")
	var modelSwitchingLabel string
	for _, o := range modelSwitching.Options {
		if o.Value == modelSwitching.CurrentValue {
			modelSwitchingLabel = o.Name
		}
	}
	if modelSwitchingLabel != "Gemini 4 Neon · ⏳" {
		t.Errorf("expected immediate model switching label 'Gemini 4 Neon · ⏳', got %q", modelSwitchingLabel)
	}

	<-personalNewStarted

	// Prompt sent before personal finishes session/new must wait cleanly and run on personal.
	h.send(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      4,
		"method":  "session/prompt",
		"params":  map[string]any{"sessionId": s2.SessionID, "prompt": []any{map[string]any{"type": "text", "text": "hello"}}},
	})
	close(releasePersonalNew)

	var r4 *RPCMessage
	var gotReadyUpdate bool
	deadline := time.After(3 * time.Second)
	for r4 == nil || !gotReadyUpdate {
		select {
		case msg, ok := <-h.messages:
			if !ok {
				t.Fatalf("output closed waiting for ready update & prompt")
			}
			if canonicalIDKey(msg.ID) == "4" {
				r4 = msg
			} else if msg.Method == "session/update" && strings.Contains(string(msg.Params), `"config_option_update"`) && !strings.Contains(string(msg.Params), "⏳") {
				var p struct {
					Update struct {
						ConfigOptions json.RawMessage `json:"configOptions"`
					} `json:"update"`
				}
				if json.Unmarshal(msg.Params, &p) == nil {
					opt := findConfigOption(t, p.Update.ConfigOptions, ProfileConfigOptionID)
					mOpt := findConfigOption(t, p.Update.ConfigOptions, "model")
					if opt.CurrentValue == "personal" && mOpt.Options[0].Name == "Gemini 4 Neon" {
						gotReadyUpdate = true
					}
				}
			}
		case <-deadline:
			t.Fatalf("timed out waiting for ready update (%v) and prompt resp (%v)", gotReadyUpdate, r4 != nil)
		}
	}
	if r4.Error != nil {
		t.Fatalf("prompt after lazy switch failed: %+v", r4.Error)
	}
	if personalPromptCount.Load() != 1 {
		t.Errorf("expected prompt routed to personal once, got %d", personalPromptCount.Load())
	}
	if !workB.isClosed() {
		t.Errorf("expected old work backend closed after lazy switch")
	}
}

func TestProxy_LazySwitchSupersedesRapidSwitchesWithoutLeakingBackends(t *testing.T) {
	cat := &fakeCatalog{
		profiles:   []string{"work", "personal", "khoi"},
		autoTarget: "work",
	}

	personalStarted := make(chan struct{})
	var khoiPrompts atomic.Int32
	var khoiResumeSID string

	h := startProxyHarness(t, "work", "work", cat, func(b *fakeBackend, ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *RPCError, error) {
		if b.profileName == "personal" && (method == "session/resume" || method == "session/new") {
			close(personalStarted)
			<-ctx.Done()
			return nil, nil, ctx.Err()
		}
		if b.profileName == "khoi" && method == "session/resume" {
			khoiResumeSID = extractSessionID(params)
		}
		if b.profileName == "khoi" && method == "session/prompt" {
			khoiPrompts.Add(1)
			return json.RawMessage(`{"stopReason":"end_turn"}`), nil, nil
		}
		return b.defaultHandle(method, params)
	})

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	h.waitForID(t, "1")
	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": "/repo", "mcpServers": []any{}}})
	r2 := h.waitForID(t, "2")
	var s2 struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(r2.Result, &s2)
	workB := h.latestBackend("work")

	// Switch 1: work -> personal (blocks in session/new until superseded)
	h.send(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "session/set_config_option",
		"params":  map[string]any{"sessionId": s2.SessionID, "configId": ProfileConfigOptionID, "value": "personal"},
	})
	h.waitForID(t, "3")
	<-personalStarted
	personalB := h.latestBackend("personal")

	// Switch 2: personal -> khoi (supersedes Switch 1)
	h.send(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      4,
		"method":  "session/set_config_option",
		"params":  map[string]any{"sessionId": s2.SessionID, "configId": ProfileConfigOptionID, "value": "khoi"},
	})
	h.waitForID(t, "4")

	// Prompt must wait for khoi and run on khoi
	h.send(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      5,
		"method":  "session/prompt",
		"params":  map[string]any{"sessionId": s2.SessionID},
	})
	r5 := h.waitForID(t, "5")
	if r5.Error != nil {
		t.Fatalf("prompt on khoi failed: %+v", r5.Error)
	}
	if khoiPrompts.Load() != 1 {
		t.Errorf("expected prompt on khoi, got %d", khoiPrompts.Load())
	}
	if khoiResumeSID != s2.SessionID {
		t.Errorf("expected khoi to resume canonical sessionId %q, got %q", s2.SessionID, khoiResumeSID)
	}

	// Wait briefly for superseded Switch 1 cleanup goroutine to finish releasing personal & work
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if workB.isClosed() && personalB.isClosed() {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !workB.isClosed() {
		t.Errorf("expected work backend to be closed")
	}
	if !personalB.isClosed() {
		t.Errorf("expected superseded personal backend to be closed")
	}
}

func TestProxy_LazySwitchFailureClearsHourglassAndSurfacesError(t *testing.T) {
	cat := &fakeCatalog{
		profiles:   []string{"work", "personal", "khoi"},
		autoTarget: "work",
	}

	var khoiPrompts atomic.Int32
	h := startProxyHarness(t, "work", "work", cat, func(b *fakeBackend, ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *RPCError, error) {
		if b.profileName == "personal" && (method == "session/resume" || method == "session/new") {
			return nil, &RPCError{Code: -32000, Message: "unauthenticated token"}, nil
		}
		if b.profileName == "khoi" && method == "session/prompt" {
			khoiPrompts.Add(1)
			return json.RawMessage(`{"stopReason":"end_turn"}`), nil, nil
		}
		return b.defaultHandle(method, params)
	})

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	h.waitForID(t, "1")
	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": "/repo", "mcpServers": []any{}}})
	r2 := h.waitForID(t, "2")
	var s2 struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(r2.Result, &s2)

	// Switch to broken personal profile: immediate reply shows ⏳, then background failure emits ⚠️.
	h.send(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "session/set_config_option",
		"params":  map[string]any{"sessionId": s2.SessionID, "configId": ProfileConfigOptionID, "value": "personal"},
	})
	h.waitForID(t, "3")

	failUpd := h.waitFor(t, "failed config_option_update with ⚠️", func(m *RPCMessage) bool {
		return m.Method == "session/update" && strings.Contains(string(m.Params), `"personal · ⚠️"`)
	})
	if strings.Contains(string(failUpd.Params), "⏳") {
		t.Errorf("expected ⏳ cleared on failure update: %s", string(failUpd.Params))
	}
	if !strings.Contains(string(failUpd.Params), "unauthenticated token") {
		t.Errorf("expected failure reason in description: %s", string(failUpd.Params))
	}

	// Subsequent prompt should surface the real switch failure reason rather than a generic inactive backend error.
	h.send(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      4,
		"method":  "session/prompt",
		"params":  map[string]any{"sessionId": s2.SessionID},
	})
	r4 := h.waitForID(t, "4")
	if r4.Error == nil || !strings.Contains(r4.Error.Message, "unauthenticated token") {
		t.Fatalf("expected prompt to surface root switch error, got %+v", r4)
	}

	// Switching afterward to a healthy profile recovers cleanly.
	h.send(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      5,
		"method":  "session/set_config_option",
		"params":  map[string]any{"sessionId": s2.SessionID, "configId": ProfileConfigOptionID, "value": "khoi"},
	})
	h.waitForID(t, "5")

	h.send(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      6,
		"method":  "session/prompt",
		"params":  map[string]any{"sessionId": s2.SessionID},
	})
	r6 := h.waitForID(t, "6")
	if r6.Error != nil {
		t.Fatalf("expected recovery switch to khoi to succeed, got %+v", r6.Error)
	}
	if khoiPrompts.Load() != 1 {
		t.Errorf("expected prompt on khoi after recovery, got %d", khoiPrompts.Load())
	}
}

func TestProxy_LazySwitchKeepsBackendAliveAfterSwitchCtxCancels(t *testing.T) {
	cat := &fakeCatalog{
		profiles:   []string{"work", "personal"},
		autoTarget: "work",
	}

	clientInR, clientInW := io.Pipe()
	clientOutR, clientOutW := io.Pipe()
	h := &proxyTestHarness{
		clientIn: clientInW,
		messages: make(chan *RPCMessage, 64),
		runDone:  make(chan error, 1),
		backends: make(map[string][]*fakeBackend),
	}

	p := New(Config{
		InitialSelection: "work",
		InitialResolved:  "work",
		Catalog:          cat,
		Stdin:            clientInR,
		Stdout:           clientOutW,
		Stderr:           io.Discard,
		Factory: func(ctx context.Context, profileName string, args []string, onServerMsg func(string, *RPCMessage)) (Backend, error) {
			fb := newFakeBackend(profileName, onServerMsg, nil)
			// Mirror ProcessBackend's exec.CommandContext behavior: close backend if Factory ctx cancels!
			go func() {
				<-ctx.Done()
				_ = fb.Close()
			}()
			h.backendsMu.Lock()
			h.backends[profileName] = append(h.backends[profileName], fb)
			h.backendsMu.Unlock()
			return fb, nil
		},
	})
	h.proxy = p

	go func() {
		defer close(h.messages)
		r := bufio.NewReader(clientOutR)
		for {
			line, err := readLine(r)
			if len(line) > 0 {
				var msg RPCMessage
				if json.Unmarshal(line, &msg) == nil {
					h.messages <- &msg
				}
			}
			if err != nil {
				return
			}
		}
	}()
	go func() {
		err := p.Run(context.Background())
		_ = clientOutW.Close()
		h.runDone <- err
	}()
	t.Cleanup(func() {
		h.stop()
	})

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	h.waitForID(t, "1")
	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": "/repo", "mcpServers": []any{}}})
	r2 := h.waitForID(t, "2")
	var s2 struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(r2.Result, &s2)

	// Lazy switch work -> personal; wait for background switch (and its defer swCancel()) to finish.
	h.send(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "session/set_config_option",
		"params":  map[string]any{"sessionId": s2.SessionID, "configId": ProfileConfigOptionID, "value": "personal"},
	})
	h.waitForID(t, "3")
	if err := h.proxy.waitForPendingSwitch(context.Background(), s2.SessionID); err != nil {
		t.Fatalf("waitForPendingSwitch failed: %v", err)
	}

	personalB := h.latestBackend("personal")
	if personalB == nil || personalB.isClosed() {
		t.Fatalf("expected personal backend to stay alive after lazy switch context cancelled")
	}

	// Changing mode and sending prompt must both succeed on the live personal backend.
	h.send(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      4,
		"method":  "session/set_config_option",
		"params":  map[string]any{"sessionId": s2.SessionID, "configId": "mode", "value": "auto"},
	})
	r4 := h.waitForID(t, "4")
	if r4.Error != nil {
		t.Fatalf("changing mode after lazy switch failed: %+v", r4.Error)
	}

	h.send(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      5,
		"method":  "session/prompt",
		"params":  map[string]any{"sessionId": s2.SessionID},
	})
	r5 := h.waitForID(t, "5")
	if r5.Error != nil {
		t.Fatalf("prompt after lazy switch failed: %+v", r5.Error)
	}
}

func TestProxy_SessionListAggregatesAcrossProfilesAndRoutesLoad(t *testing.T) {
	cat := &fakeCatalog{
		profiles:   []string{"work", "personal", "khoi"},
		autoTarget: "work",
		diskSessions: []SessionListItem{
			{SessionID: "sess-work-1", Cwd: "/repo", Title: "raw prompt work", UpdatedAt: "2026-12-12T10:00:00Z", Profile: "work"},
			{SessionID: "sess-personal-1", Cwd: "/repo", Title: "Fix auth bug", UpdatedAt: "2026-12-12T12:00:00Z", Profile: "personal"},
			{SessionID: "sess-khoi-1", Cwd: "/repo", Title: "Refactor UI", UpdatedAt: "2026-12-12T11:00:00Z", Profile: "khoi"},
			{SessionID: "sess-other-repo", Cwd: "/other", Title: "Unrelated", UpdatedAt: "2026-12-12T13:00:00Z", Profile: "personal"},
		},
	}

	var khoiLoadedSID string
	h := startProxyHarness(t, "work", "work", cat, func(b *fakeBackend, ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *RPCError, error) {
		if b.profileName == "work" && method == "session/list" {
			// Live backend supplies fresher AI-generated title for sess-work-1; internal commit checks must be filtered out.
			return json.RawMessage(`{"sessions":[{"sessionId":"sess-work-1","cwd":"/repo","title":"Live AI Title","updatedAt":"2026-12-12T12:30:00Z"},{"sessionId":"sess-internal-1","cwd":"/repo","title":"[AGYS_INTERNAL_COMMIT_CHECK] diff","updatedAt":"2026-12-12T12:45:00Z"}]}`), nil, nil
		}
		if b.profileName == "khoi" && method == "session/load" {
			khoiLoadedSID = extractSessionID(params)
			res, _ := json.Marshal(map[string]any{
				"sessionId": khoiLoadedSID,
				"configOptions": []ConfigOption{
					{ID: "model", Name: "Model", Category: "model", Type: "select", CurrentValue: "gemini-4-neon", Options: []ConfigSelectOption{{Value: "gemini-4-neon", Name: "Gemini 4 Neon"}}},
				},
			})
			return res, nil, nil
		}
		return b.defaultHandle(method, params)
	})

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	h.waitForID(t, "1")

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/list", "params": map[string]any{"cwd": "/repo"}})
	r2 := h.waitForID(t, "2")
	if r2.Error != nil {
		t.Fatalf("session/list error: %+v", r2.Error)
	}

	var listRes struct {
		Sessions []SessionListItem `json:"sessions"`
	}
	if err := json.Unmarshal(r2.Result, &listRes); err != nil {
		t.Fatalf("unmarshal session/list: %v", err)
	}
	if len(listRes.Sessions) != 3 {
		t.Fatalf("expected 3 sessions matching /repo across all profiles, got %d: %+v", len(listRes.Sessions), listRes.Sessions)
	}
	// Sorted newest first: work (12:30) -> personal (12:00) -> khoi (11:00)
	if listRes.Sessions[0].SessionID != "sess-work-1" || listRes.Sessions[0].Title != "[work] Live AI Title" {
		t.Errorf("expected live work title prioritized first, got %+v", listRes.Sessions[0])
	}
	if listRes.Sessions[1].SessionID != "sess-personal-1" || listRes.Sessions[1].Title != "[personal] Fix auth bug" {
		t.Errorf("expected personal session second, got %+v", listRes.Sessions[1])
	}
	if listRes.Sessions[2].SessionID != "sess-khoi-1" || listRes.Sessions[2].Title != "[khoi] Refactor UI" {
		t.Errorf("expected khoi session third, got %+v", listRes.Sessions[2])
	}

	// Loading sess-khoi-1 (discovered via session/list, not in FindProfileForSession) must route to khoi!
	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 3, "method": "session/load", "params": map[string]any{"sessionId": "sess-khoi-1", "cwd": "/repo"}})
	r3 := h.waitForID(t, "3")
	if r3.Error != nil {
		t.Fatalf("session/load for khoi failed: %+v", r3.Error)
	}
	if khoiLoadedSID != "sess-khoi-1" {
		t.Errorf("expected session/load routed to khoi with sess-khoi-1, got %q", khoiLoadedSID)
	}
	var loadRes struct {
		ConfigOptions json.RawMessage `json:"configOptions"`
	}
	_ = json.Unmarshal(r3.Result, &loadRes)
	profOpt := findConfigOption(t, loadRes.ConfigOptions, ProfileConfigOptionID)
	if profOpt.CurrentValue != "khoi" {
		t.Errorf("expected loaded session profile currentValue=khoi, got %q", profOpt.CurrentValue)
	}
}

func TestProxy_SessionLoadStreamsHistoricalUpdatesBeforeResponse(t *testing.T) {
	cat := &fakeCatalog{
		profiles:   []string{"work", "tammy"},
		autoTarget: "work",
		sessionHome: map[string]string{
			"hist-sess-1": "tammy",
		},
	}

	h := startProxyHarness(t, "work", "work", cat, func(b *fakeBackend, ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *RPCError, error) {
		if b.profileName == "tammy" && method == "session/load" {
			sid := extractSessionID(params)
			// Real agy acp streams historical message chunks BEFORE returning session/load result!
			for _, chunk := range []struct {
				kind string
				text string
			}{
				{kind: "user_message_chunk", text: "old user msg"},
				{kind: "agent_message_chunk", text: "old agent reply"},
			} {
				notif, _ := json.Marshal(map[string]any{
					"sessionId": sid,
					"update":    map[string]any{"sessionUpdate": chunk.kind, "text": chunk.text},
				})
				b.onServerMsg("tammy", &RPCMessage{JSONRPC: "2.0", Method: "session/update", Params: notif})
			}
			res, _ := json.Marshal(map[string]any{
				"sessionId": sid,
				"configOptions": []ConfigOption{
					{ID: "model", Name: "Model", Category: "model", Type: "select", CurrentValue: "gemini-4-neon", Options: []ConfigSelectOption{{Value: "gemini-4-neon", Name: "Gemini 4 Neon"}}},
				},
			})
			return res, nil, nil
		}
		return b.defaultHandle(method, params)
	})

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	h.waitForID(t, "1")

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/load", "params": map[string]any{"sessionId": "hist-sess-1", "cwd": "/repo", "mcpServers": []any{}}})

	var gotUserChunk, gotAgentChunk bool
	var r2 *RPCMessage
	deadline := time.After(3 * time.Second)
	for !gotUserChunk || !gotAgentChunk || r2 == nil {
		select {
		case msg, ok := <-h.messages:
			if !ok {
				t.Fatalf("output closed waiting for history stream & load response")
			}
			if canonicalIDKey(msg.ID) == "2" {
				r2 = msg
			} else if msg.Method == "session/update" {
				s := string(msg.Params)
				if strings.Contains(s, "old user msg") && extractSessionID(msg.Params) == "hist-sess-1" {
					gotUserChunk = true
				}
				if strings.Contains(s, "old agent reply") && extractSessionID(msg.Params) == "hist-sess-1" {
					gotAgentChunk = true
				}
			}
		case <-deadline:
			t.Fatalf("timed out waiting for historical chunks (user=%v, agent=%v, resp=%v)", gotUserChunk, gotAgentChunk, r2 != nil)
		}
	}
	if r2.Error != nil {
		t.Fatalf("session/load failed: %+v", r2.Error)
	}
}

func setupTestAgyBinary(t *testing.T) {
	t.Helper()
	binDir := t.TempDir()
	agyPath := filepath.Join(binDir, "agy")
	if err := os.WriteFile(agyPath, []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatalf("write fake agy binary: %v", err)
	}
	t.Setenv("PATH", binDir)
}

func TestProxy_InitCacheSkipsSpawningAutoOnSessionLoad(t *testing.T) {
	setupTestAgyBinary(t)
	cache := NewDiskInitResultCacheAt(filepath.Join(t.TempDir(), "acp_init_cache.json"))
	initParams := json.RawMessage(`{"protocolVersion":1}`)
	initKey := buildInitCacheKey(nil, initParams)
	if initKey == "" {
		t.Fatalf("expected non-empty initCacheKey")
	}
	cache.Save(initKey, json.RawMessage(`{"protocolVersion":1,"agentInfo":{"name":"cached-acp","version":"1.0"}}`))

	cat := &fakeCatalog{
		profiles:   []string{"work", "tammy"},
		autoTarget: "work",
		sessionHome: map[string]string{
			"tammy-conv-1": "tammy",
		},
		diskSessions: []SessionListItem{
			{SessionID: "tammy-conv-1", Cwd: "/repo", Title: "Old Tammy Thread", UpdatedAt: "2026-12-12T12:00:00Z", Profile: "tammy"},
		},
	}

	h := startProxyHarnessWithCache(t, "auto", "work", cat, cache, func(b *fakeBackend, ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *RPCError, error) {
		if b.profileName == "tammy" && method == "session/load" {
			sid := extractSessionID(params)
			res, _ := json.Marshal(map[string]any{
				"sessionId": sid,
				"configOptions": []ConfigOption{
					{ID: "model", Name: "Model", Category: "model", Type: "select", CurrentValue: "gemini-4-neon", Options: []ConfigSelectOption{{Value: "gemini-4-neon", Name: "Gemini 4 Neon"}}},
				},
			})
			return res, nil, nil
		}
		return b.defaultHandle(method, params)
	})

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	r1 := h.waitForID(t, "1")
	if r1.Error != nil || !strings.Contains(string(r1.Result), `"cached-acp"`) {
		t.Fatalf("expected cached initialize response, got %+v", r1)
	}
	if h.latestBackend("work") != nil {
		t.Fatalf("expected NO work/auto backend spawned on cached initialize")
	}

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/list", "params": map[string]any{"cwd": "/repo"}})
	r2 := h.waitForID(t, "2")
	if r2.Error != nil {
		t.Fatalf("session/list failed: %+v", r2.Error)
	}
	if h.latestBackend("work") != nil || h.latestBackend("tammy") != nil {
		t.Fatalf("expected 0 backends spawned during session/list on cached initialize")
	}

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 3, "method": "session/load", "params": map[string]any{"sessionId": "tammy-conv-1", "cwd": "/repo", "mcpServers": []any{}}})
	r3 := h.waitForID(t, "3")
	if r3.Error != nil {
		t.Fatalf("session/load failed: %+v", r3.Error)
	}

	if h.latestBackend("work") != nil {
		t.Errorf("expected work/auto backend NEVER spawned when only loading tammy session")
	}
	tammyB := h.latestBackend("tammy")
	if tammyB == nil {
		t.Fatalf("expected tammy backend to be spawned")
	}
	if tammyB.callCount("initialize") != 1 {
		t.Errorf("expected tammy backend to replay initialize once, got %d", tammyB.callCount("initialize"))
	}
	if tammyB.callCount("session/load") != 1 {
		t.Errorf("expected tammy backend to handle session/load once, got %d", tammyB.callCount("session/load"))
	}
}

func TestProxy_ColdInitCacheClosesUnusedInitialBackendOnSessionLoad(t *testing.T) {
	setupTestAgyBinary(t)
	cache := NewDiskInitResultCacheAt(filepath.Join(t.TempDir(), "acp_init_cache.json"))

	cat := &fakeCatalog{
		profiles:   []string{"work", "tammy"},
		autoTarget: "work",
		sessionHome: map[string]string{
			"tammy-conv-2": "tammy",
		},
	}

	h := startProxyHarnessWithCache(t, "auto", "work", cat, cache, func(b *fakeBackend, ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *RPCError, error) {
		if b.profileName == "tammy" && method == "session/load" {
			sid := extractSessionID(params)
			res, _ := json.Marshal(map[string]any{
				"sessionId": sid,
				"configOptions": []ConfigOption{
					{ID: "model", Name: "Model", Category: "model", Type: "select", CurrentValue: "gemini-4-neon", Options: []ConfigSelectOption{{Value: "gemini-4-neon", Name: "Gemini 4 Neon"}}},
				},
			})
			return res, nil, nil
		}
		return b.defaultHandle(method, params)
	})

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	h.waitForID(t, "1")

	workB := h.latestBackend("work")
	if workB == nil {
		t.Fatalf("expected work backend spawned on cold-cache initialize")
	}
	initKey := buildInitCacheKey(nil, json.RawMessage(`{"protocolVersion":1}`))
	if _, ok := cache.Load(initKey); !ok {
		t.Errorf("expected initialize result saved to cache on miss")
	}

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/load", "params": map[string]any{"sessionId": "tammy-conv-2", "cwd": "/repo", "mcpServers": []any{}}})
	r2 := h.waitForID(t, "2")
	if r2.Error != nil {
		t.Fatalf("session/load failed: %+v", r2.Error)
	}

	if !workB.isClosed() {
		t.Errorf("expected unused zero-ref work backend to be closed when session/load routes to tammy")
	}
	if tammyB := h.latestBackend("tammy"); tammyB == nil || tammyB.isClosed() {
		t.Errorf("expected active tammy backend to remain open")
	}
}

func TestProxy_LazySwitchCanonicalUUIDSurvivesReopen(t *testing.T) {
	setupTestAgyBinary(t)
	cache := NewDiskInitResultCacheAt(filepath.Join(t.TempDir(), "acp_init_cache.json"))

	cat := &fakeCatalog{
		profiles:    []string{"work", "personal"},
		autoTarget:  "work",
		sessionHome: map[string]string{},
	}
	cat.onMigrate = func(convID, src, dest string) {
		cat.mu.Lock()
		cat.sessionHome[convID] = dest
		cat.mu.Unlock()
	}

	// Proxy #1: auto resolves to work -> session/new -> lazy switch to personal before first prompt -> chat.
	var personalPromptSID string
	h1 := startProxyHarnessWithCache(t, "auto", "work", cat, cache, func(b *fakeBackend, ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *RPCError, error) {
		if b.profileName == "personal" && method == "session/prompt" {
			personalPromptSID = extractSessionID(params)
			return json.RawMessage(`{"stopReason":"end_turn"}`), nil, nil
		}
		return b.defaultHandle(method, params)
	})

	h1.send(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	h1.waitForID(t, "1")

	h1.send(t, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": "/repo", "mcpServers": []any{}}})
	r2 := h1.waitForID(t, "2")
	var s2 struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(r2.Result, &s2)
	proxySID := s2.SessionID

	cat.mu.Lock()
	cat.sessionHome[proxySID] = "work"
	cat.mu.Unlock()

	h1.send(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "session/set_config_option",
		"params":  map[string]any{"sessionId": proxySID, "configId": ProfileConfigOptionID, "value": "personal"},
	})
	h1.waitForID(t, "3")

	h1.send(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      4,
		"method":  "session/prompt",
		"params":  map[string]any{"sessionId": proxySID, "prompt": []any{map[string]any{"type": "text", "text": "hello personal"}}},
	})
	r4 := h1.waitForID(t, "4")
	if r4.Error != nil {
		t.Fatalf("prompt failed: %+v", r4.Error)
	}
	if personalPromptSID != proxySID {
		t.Fatalf("expected personal backend prompt on canonical sessionId %q, got %q", proxySID, personalPromptSID)
	}

	// Shut down Proxy #1 cleanly.
	h1.stop()

	// Proxy #2: brand-new `agys acp auto` with warm InitCache -> session/load(proxySID) must spawn ONLY personal!
	var loadedProfile, loadedSID string
	h2 := startProxyHarnessWithCache(t, "auto", "work", cat, cache, func(b *fakeBackend, ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *RPCError, error) {
		if method == "session/load" {
			loadedProfile = b.profileName
			loadedSID = extractSessionID(params)
			res, _ := json.Marshal(map[string]any{
				"sessionId": loadedSID,
				"configOptions": []ConfigOption{
					{ID: "model", Name: "Model", Category: "model", Type: "select", CurrentValue: "gemini-4-neon", Options: []ConfigSelectOption{{Value: "gemini-4-neon", Name: "Gemini 4 Neon"}}},
				},
			})
			return res, nil, nil
		}
		return b.defaultHandle(method, params)
	})

	h2.send(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	h2.waitForID(t, "1")
	h2.send(t, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/load", "params": map[string]any{"sessionId": proxySID, "cwd": "/repo", "mcpServers": []any{}}})
	r2Load := h2.waitForID(t, "2")
	if r2Load.Error != nil {
		t.Fatalf("reopen session/load failed: %+v", r2Load.Error)
	}

	if h2.latestBackend("work") != nil {
		t.Errorf("expected auto/work backend NEVER spawned when reopening session migrated to personal")
	}
	if loadedProfile != "personal" || loadedSID != proxySID {
		t.Errorf("expected session/load on personal with %q, got profile=%q sid=%q", proxySID, loadedProfile, loadedSID)
	}
}

func TestProxy_BackgroundQuotaRefreshAppliesPartialResultsOnTimeout(t *testing.T) {
	cat := &fakeCatalog{
		profiles:   []string{"work", "personal"},
		autoTarget: "work",
		freshQuotas: map[string]map[string]*QuotaSnapshot{
			"gemini-4-neon": {
				"work": {Fraction5H: 0.77, FractionWeekly: 0.88},
			},
		},
	}

	// Custom catalog wrapper where "personal" blocks until ctx expires while "work" succeeds quickly.
	partialCat := &timeoutPersonalCatalog{fakeCatalog: cat}
	h := startProxyHarness(t, "work", "work", partialCat, nil)

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	h.waitForID(t, "1")
	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": "/repo", "mcpServers": []any{}}})
	r2 := h.waitForID(t, "2")
	var s2 struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(r2.Result, &s2)

	// Reset cooldown so refreshSessionQuotas fetches immediately with a short context timeout.
	h.proxy.mu.Lock()
	h.proxy.lastRefreshAt = make(map[string]time.Time)
	h.proxy.mu.Unlock()

	shortCtx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	go h.proxy.refreshSessionQuotas(shortCtx, s2.SessionID, true)

	upd := h.waitFor(t, "partial fresh quota update", func(m *RPCMessage) bool {
		return m.Method == "session/update" && strings.Contains(string(m.Params), "work · 77%/88%")
	})
	if upd == nil {
		t.Fatalf("expected partial quota update for work despite personal timeout")
	}
}

type timeoutPersonalCatalog struct {
	*fakeCatalog
}

func (c *timeoutPersonalCatalog) RefreshQuota(ctx context.Context, profileName, modelName string) *QuotaSnapshot {
	if profileName == "personal" {
		<-ctx.Done()
		return nil
	}
	return c.fakeCatalog.RefreshQuota(ctx, profileName, modelName)
}

func TestFormatCompactQuotaBadge_IncludesResetTimes(t *testing.T) {
	cases := []struct {
		name string
		snap *QuotaSnapshot
		want string
	}{
		{
			name: "both 5h and weekly with reset times",
			snap: &QuotaSnapshot{Fraction5H: 0.80, CompactReset5H: "4h29m", FractionWeekly: 0.79, CompactResetWeekly: "6d14h"},
			want: "80%(4h29m)/79%(6d14h)",
		},
		{
			name: "100% full omits empty reset while <100% keeps reset",
			snap: &QuotaSnapshot{Fraction5H: 1.0, CompactReset5H: "", FractionWeekly: 0.33, CompactResetWeekly: "4d6h"},
			want: "100%/33%(4d6h)",
		},
		{
			name: "both 100% omits dashes",
			snap: &QuotaSnapshot{Fraction5H: 1.0, CompactReset5H: "-", FractionWeekly: 1.0, CompactResetWeekly: "-"},
			want: "100%/100%",
		},
		{
			name: "5h only with reset",
			snap: &QuotaSnapshot{Fraction5H: 0.85, CompactReset5H: "2h", FractionWeekly: -1},
			want: "85%(2h)",
		},
		{
			name: "weekly only with reset",
			snap: &QuotaSnapshot{Fraction5H: -1, FractionWeekly: 0.80, CompactResetWeekly: "3d3h"},
			want: "W80%(3d3h)",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := formatCompactQuotaBadge(tc.snap); got != tc.want {
				t.Errorf("formatCompactQuotaBadge() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestInjectProfileOption_PromotesProfileAndDemotesThoughtLevel(t *testing.T) {
	cat := &fakeCatalog{
		profiles:   []string{"work", "personal"},
		autoTarget: "work",
		fastQuotas: map[string]map[string]*QuotaSnapshot{
			"gemini-4-neon": {
				"work": {Fraction5H: 0.90, CompactReset5H: "2h", FractionWeekly: 0.80, CompactResetWeekly: "4d"},
			},
		},
	}

	var receivedThoughtVal string
	h := startProxyHarness(t, "auto", "work", cat, func(b *fakeBackend, ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *RPCError, error) {
		if method == "session/set_config_option" {
			var req struct {
				ConfigID string `json:"configId"`
				Value    string `json:"value"`
			}
			if json.Unmarshal(params, &req) == nil && req.ConfigID == "thought_level" {
				receivedThoughtVal = req.Value
			}
		}
		return b.defaultHandle(method, params)
	})

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	h.waitForID(t, "1")

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": "/repo", "mcpServers": []any{}}})
	r2 := h.waitForID(t, "2")
	var s2 struct {
		SessionID     string          `json:"sessionId"`
		ConfigOptions json.RawMessage `json:"configOptions"`
	}
	if err := json.Unmarshal(r2.Result, &s2); err != nil {
		t.Fatalf("unmarshal session/new: %v", err)
	}

	profOpt := findConfigOption(t, s2.ConfigOptions, ProfileConfigOptionID)
	if profOpt.Category != "thought_level" {
		t.Errorf("expected agys_profile category=thought_level, got %q", profOpt.Category)
	}
	thoughtOpt := findConfigOption(t, s2.ConfigOptions, "thought_level")
	if thoughtOpt.ID != "thought_level" || thoughtOpt.Category != "_thought_level" {
		t.Errorf("expected backend thought_level demoted to category=_thought_level keeping id=thought_level, got %+v", thoughtOpt)
	}

	// extractModelAndSettings on the merged array must still read real thought_level ("high"), not "auto".
	model, thought, mode := extractModelAndSettings(s2.ConfigOptions)
	if model != "gemini-4-neon" || thought != "high" || mode != "default" {
		t.Errorf("unexpected extracted settings: model=%q thought=%q mode=%q", model, thought, mode)
	}

	// Changing demoted thought_level via session/set_config_option still routes cleanly to backend.
	h.send(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "session/set_config_option",
		"params":  map[string]any{"sessionId": s2.SessionID, "configId": "thought_level", "value": "low"},
	})
	r3 := h.waitForID(t, "3")
	if r3.Error != nil {
		t.Fatalf("changing thought_level failed: %+v", r3.Error)
	}
	if receivedThoughtVal != "low" {
		t.Errorf("expected backend to receive thought_level=low, got %q", receivedThoughtVal)
	}
	var s3 struct {
		ConfigOptions json.RawMessage `json:"configOptions"`
	}
	_ = json.Unmarshal(r3.Result, &s3)
	if gotCat := findConfigOption(t, s3.ConfigOptions, "thought_level").Category; gotCat != "_thought_level" {
		t.Errorf("expected thought_level category preserved as _thought_level after update, got %q", gotCat)
	}
	if gotProfCat := findConfigOption(t, s3.ConfigOptions, ProfileConfigOptionID).Category; gotProfCat != "thought_level" {
		t.Errorf("expected agys_profile category preserved as thought_level after update, got %q", gotProfCat)
	}
}

func TestProxy_SessionListFiltersEmptyUntitledAndZeroTurnDrafts(t *testing.T) {
	cat := &fakeCatalog{
		profiles:   []string{"work"},
		autoTarget: "work",
		diskSessions: []SessionListItem{
			{SessionID: "sess-keep-disk", Cwd: "/repo", Title: "Keep disk", UpdatedAt: "2026-12-12T10:00:00Z", Profile: "work"},
			{SessionID: "sess-no-summary", Cwd: "/repo", Title: "(No prompt summary)", UpdatedAt: "2026-12-12T10:01:00Z", Profile: "work"},
			{SessionID: "sess-untitled", Cwd: "/repo", Title: "Untitled", UpdatedAt: "2026-12-12T10:02:00Z", Profile: "work"},
			{SessionID: "sess-new-thread", Cwd: "/repo", Title: "New Thread", UpdatedAt: "2026-12-12T10:03:00Z", Profile: "work"},
			{SessionID: "sess-blank", Cwd: "/repo", Title: "   ", UpdatedAt: "2026-12-12T10:04:00Z", Profile: "work"},
			{SessionID: "sess-rescue-live", Cwd: "/repo", Title: "(No prompt summary)", UpdatedAt: "2026-12-12T10:05:00Z", Profile: "work"},
			{SessionID: "sess-preserve-real", Cwd: "/repo", Title: "Keep Real Disk", UpdatedAt: "2026-12-12T10:06:00Z", Profile: "work"},
		},
	}

	var draftBackendSID string
	h := startProxyHarness(t, "work", "work", cat, func(b *fakeBackend, ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *RPCError, error) {
		switch method {
		case "session/new":
			res, err, callErr := b.defaultHandle(method, params)
			var parsed struct {
				SessionID string `json:"sessionId"`
			}
			_ = json.Unmarshal(res, &parsed)
			draftBackendSID = parsed.SessionID
			return res, err, callErr
		case "session/list":
			resObj := map[string]any{
				"sessions": []map[string]any{
					{"sessionId": "sess-rescue-live", "cwd": "/repo", "title": "Rescued Live Title", "updatedAt": "2026-12-12T11:00:00Z"},
					{"sessionId": "sess-preserve-real", "cwd": "/repo", "title": "(No prompt summary)", "updatedAt": "2026-12-12T10:50:00Z"},
					{"sessionId": "sess-live-new-session", "cwd": "/repo", "title": "New Session", "updatedAt": "2026-12-12T10:55:00Z"},
					{"sessionId": draftBackendSID, "cwd": "/repo", "title": "Transient Draft Placeholder", "updatedAt": "2026-12-12T11:10:00Z"},
				},
			}
			raw, _ := json.Marshal(resObj)
			return raw, nil, nil
		default:
			return b.defaultHandle(method, params)
		}
	})

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	h.waitForID(t, "1")

	// Open an active session with zero prompts so its backend SID must also be filtered from session/list.
	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": "/repo"}})
	r2 := h.waitForID(t, "2")
	if r2.Error != nil {
		t.Fatalf("session/new failed: %+v", r2.Error)
	}

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 3, "method": "session/list", "params": map[string]any{"cwd": "/repo"}})
	r3 := h.waitForID(t, "3")
	if r3.Error != nil {
		t.Fatalf("session/list error: %+v", r3.Error)
	}

	var listRes struct {
		Sessions []SessionListItem `json:"sessions"`
	}
	if err := json.Unmarshal(r3.Result, &listRes); err != nil {
		t.Fatalf("unmarshal session/list: %v", err)
	}
	if len(listRes.Sessions) != 3 {
		t.Fatalf("expected 3 real sessions after filtering noisy/draft entries, got %d: %+v", len(listRes.Sessions), listRes.Sessions)
	}
	if listRes.Sessions[0].SessionID != "sess-rescue-live" || listRes.Sessions[0].Title != "[work] Rescued Live Title" {
		t.Errorf("expected rescued live title first, got %+v", listRes.Sessions[0])
	}
	if listRes.Sessions[1].SessionID != "sess-preserve-real" || listRes.Sessions[1].Title != "[work] Keep Real Disk" {
		t.Errorf("expected preserved real disk title second, got %+v", listRes.Sessions[1])
	}
	if listRes.Sessions[2].SessionID != "sess-keep-disk" || listRes.Sessions[2].Title != "[work] Keep disk" {
		t.Errorf("expected keep-disk third, got %+v", listRes.Sessions[2])
	}
}

func TestProxy_AutoPrunesEmptySessionOnCloseAndShutdownPreservesRealSessions(t *testing.T) {
	cat := &fakeCatalog{
		profiles:    []string{"work"},
		autoTarget:  "work",
		sessionHome: map[string]string{"sess-real-shutdown": "work"},
	}

	var seq atomic.Int32
	h := startProxyHarness(t, "work", "work", cat, func(b *fakeBackend, ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *RPCError, error) {
		switch method {
		case "session/new":
			id := fmt.Sprintf("backend-sess-%d", seq.Add(1))
			raw, _ := json.Marshal(map[string]any{"sessionId": id, "configOptions": []ConfigOption{}})
			return raw, nil, nil
		case "session/prompt":
			return json.RawMessage(`{"stopReason":"end_turn"}`), nil, nil
		case "session/load":
			sid := extractSessionID(params)
			raw, _ := json.Marshal(map[string]any{"sessionId": sid, "configOptions": []ConfigOption{}})
			return raw, nil, nil
		default:
			return b.defaultHandle(method, params)
		}
	})

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	h.waitForID(t, "1")

	newSess := func(id int) string {
		h.send(t, map[string]any{"jsonrpc": "2.0", "id": id, "method": "session/new", "params": map[string]any{"cwd": "/repo"}})
		res := h.waitForID(t, fmt.Sprintf("%d", id))
		if res.Error != nil {
			t.Fatalf("session/new %d error: %+v", id, res.Error)
		}
		var out struct {
			SessionID string `json:"sessionId"`
		}
		_ = json.Unmarshal(res.Result, &out)
		return out.SessionID
	}

	// 1. Unused session closed explicitly -> must prune.
	emptyCloseSID := newSess(2)
	// 2. Real session with a completed prompt closed explicitly -> must preserve.
	realCloseSID := newSess(3)
	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 4, "method": "session/prompt", "params": map[string]any{"sessionId": realCloseSID, "prompt": []any{}}})
	if r := h.waitForID(t, "4"); r.Error != nil {
		t.Fatalf("session/prompt error: %+v", r.Error)
	}
	// 3. Unused session left open until shutdown -> must prune on shutdown.
	emptyShutdownSID := newSess(5)
	// 4. Loaded historical session left open until shutdown -> must preserve.
	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 6, "method": "session/load", "params": map[string]any{"sessionId": "sess-real-shutdown", "cwd": "/repo"}})
	if r := h.waitForID(t, "6"); r.Error != nil {
		t.Fatalf("session/load error: %+v", r.Error)
	}

	// Close #1 and #2.
	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 7, "method": "session/close", "params": map[string]any{"sessionId": emptyCloseSID}})
	if r := h.waitForID(t, "7"); r.Error != nil {
		t.Fatalf("session/close empty failed: %+v", r.Error)
	}
	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 8, "method": "session/close", "params": map[string]any{"sessionId": realCloseSID}})
	if r := h.waitForID(t, "8"); r.Error != nil {
		t.Fatalf("session/close real failed: %+v", r.Error)
	}

	deleted := cat.getDeletedCalls()
	if len(deleted) != 1 || deleted[0] != (deleteCall{profileName: "work", sessionID: "backend-sess-1"}) {
		t.Fatalf("expected only empty closed session backend-sess-1 deleted before shutdown, got %+v", deleted)
	}

	// Shut down proxy and verify shutdown prunes backend-sess-3 but not loaded/real sessions.
	h.stop()

	deleted = cat.getDeletedCalls()
	if len(deleted) != 2 {
		t.Fatalf("expected 2 total deleted empty sessions after shutdown (%s, %s), got %+v", emptyCloseSID, emptyShutdownSID, deleted)
	}
	seen := map[string]bool{}
	for _, call := range deleted {
		seen[call.profileName+":"+call.sessionID] = true
	}
	if !seen["work:backend-sess-1"] || !seen["work:backend-sess-3"] {
		t.Errorf("unexpected deleted set: %+v", deleted)
	}
	if seen["work:backend-sess-2"] || seen["work:sess-real-shutdown"] {
		t.Errorf("real session was erroneously pruned: %+v", deleted)
	}
}

func TestDefaultProfileCatalog_DeleteEmptySession(t *testing.T) {
	t.Setenv("AGYS_DIR", filepath.Join(t.TempDir(), ".agys"))

	profDir, err := profile.GetProfileDir("work")
	if err != nil {
		t.Fatalf("GetProfileDir failed: %v", err)
	}

	const draftID = "draft-0001"
	const realID = "real-0002"
	for _, root := range []string{
		filepath.Join(profDir, ".gemini", "antigravity-cli"),
		filepath.Join(profDir, ".gemini", "antigravity"),
	} {
		convDir := filepath.Join(root, "conversations")
		if err := os.MkdirAll(convDir, 0755); err != nil {
			t.Fatalf("mkdir conversations: %v", err)
		}
		for _, suffix := range []string{".db", ".db-wal", ".db-shm"} {
			if err := os.WriteFile(filepath.Join(convDir, draftID+suffix), []byte("empty"), 0644); err != nil {
				t.Fatalf("write draft %s: %v", suffix, err)
			}
		}
		if err := os.WriteFile(filepath.Join(convDir, realID+".db"), []byte("keep"), 0644); err != nil {
			t.Fatalf("write real db: %v", err)
		}
		draftBrain := filepath.Join(root, "brain", draftID, "logs")
		realBrain := filepath.Join(root, "brain", realID, "logs")
		if err := os.MkdirAll(draftBrain, 0755); err != nil {
			t.Fatalf("mkdir draft brain: %v", err)
		}
		if err := os.MkdirAll(realBrain, 0755); err != nil {
			t.Fatalf("mkdir real brain: %v", err)
		}
		if err := os.WriteFile(filepath.Join(draftBrain, "note.txt"), []byte("trash"), 0644); err != nil {
			t.Fatalf("write draft note: %v", err)
		}
		if err := os.WriteFile(filepath.Join(realBrain, "note.txt"), []byte("keep"), 0644); err != nil {
			t.Fatalf("write real note: %v", err)
		}
		for _, sub := range []struct{ dir, ext string }{
			{"annotations", ".pbtxt"},
			{"presence", ".lock"},
		} {
			subDir := filepath.Join(root, sub.dir)
			if err := os.MkdirAll(subDir, 0755); err != nil {
				t.Fatalf("mkdir %s: %v", sub.dir, err)
			}
			if err := os.WriteFile(filepath.Join(subDir, draftID+sub.ext), []byte("trash"), 0644); err != nil {
				t.Fatalf("write draft %s: %v", sub.dir, err)
			}
			if err := os.WriteFile(filepath.Join(subDir, realID+sub.ext), []byte("keep"), 0644); err != nil {
				t.Fatalf("write real %s: %v", sub.dir, err)
			}
		}
	}

	if err := session.SaveSessionCache(session.SessionCache{
		"work:" + draftID: {Profile: "work", ConvID: draftID, UserPrompt: "(No prompt summary)"},
		"work:" + realID:  {Profile: "work", ConvID: realID, UserPrompt: "Keep this thread"},
	}); err != nil {
		t.Fatalf("SaveSessionCache: %v", err)
	}

	var cat DefaultProfileCatalog
	if err := cat.DeleteEmptySession("work", draftID); err != nil {
		t.Fatalf("DeleteEmptySession failed: %v", err)
	}

	for _, root := range []string{
		filepath.Join(profDir, ".gemini", "antigravity-cli"),
		filepath.Join(profDir, ".gemini", "antigravity"),
	} {
		for _, suffix := range []string{".db", ".db-wal", ".db-shm"} {
			if _, err := os.Stat(filepath.Join(root, "conversations", draftID+suffix)); !os.IsNotExist(err) {
				t.Errorf("expected draft %s deleted under %s", suffix, root)
			}
		}
		if _, err := os.Stat(filepath.Join(root, "brain", draftID)); !os.IsNotExist(err) {
			t.Errorf("expected draft brain deleted under %s", root)
		}
		for _, sub := range []struct{ dir, ext string }{
			{"annotations", ".pbtxt"},
			{"presence", ".lock"},
		} {
			if _, err := os.Stat(filepath.Join(root, sub.dir, draftID+sub.ext)); !os.IsNotExist(err) {
				t.Errorf("expected draft %s/%s deleted under %s", sub.dir, draftID+sub.ext, root)
			}
			if _, err := os.Stat(filepath.Join(root, sub.dir, realID+sub.ext)); err != nil {
				t.Errorf("expected real %s/%s kept under %s: %v", sub.dir, realID+sub.ext, root, err)
			}
		}
		if _, err := os.Stat(filepath.Join(root, "conversations", realID+".db")); err != nil {
			t.Errorf("expected real db kept under %s: %v", root, err)
		}
		if _, err := os.Stat(filepath.Join(root, "brain", realID, "logs", "note.txt")); err != nil {
			t.Errorf("expected real brain kept under %s: %v", root, err)
		}
	}

	cache, err := session.LoadSessionCache()
	if err != nil {
		t.Fatalf("LoadSessionCache: %v", err)
	}
	if _, exists := cache["work:"+draftID]; exists {
		t.Errorf("expected draft cache entry deleted")
	}
	if _, exists := cache["work:"+realID]; !exists {
		t.Errorf("expected real cache entry preserved")
	}

	for _, bad := range []struct{ prof, sid string }{
		{"", draftID},
		{"../bad", draftID},
		{"work", ""},
		{"work", "../escape"},
		{"work", "a/b"},
		{"work", "bad\x00id"},
	} {
		if err := cat.DeleteEmptySession(bad.prof, bad.sid); err == nil {
			t.Errorf("expected validation error for (%q, %q)", bad.prof, bad.sid)
		}
	}
}

func TestProxy_LazySwitchFallbackAndSupersedePruneOrphanedEmptyDrafts(t *testing.T) {
	t.Run("FallbackPrunesPreFallbackDraft", func(t *testing.T) {
		cat := &fakeCatalog{
			profiles:   []string{"work", "personal"},
			autoTarget: "work",
		}
		var newSeq atomic.Int32
		h := startProxyHarness(t, "work", "work", cat, func(b *fakeBackend, ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *RPCError, error) {
			switch method {
			case "session/new":
				id := fmt.Sprintf("backend-sess-%d", newSeq.Add(1))
				raw, _ := json.Marshal(map[string]any{"sessionId": id, "configOptions": []ConfigOption{}})
				return raw, nil, nil
			case "session/resume":
				return nil, &RPCError{Code: -32000, Message: "resume unsupported for empty draft"}, nil
			default:
				return b.defaultHandle(method, params)
			}
		})

		h.send(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
		h.waitForID(t, "1")

		h.send(t, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": "/repo"}})
		r2 := h.waitForID(t, "2")
		var s2 struct {
			SessionID string `json:"sessionId"`
		}
		_ = json.Unmarshal(r2.Result, &s2)

		h.send(t, map[string]any{
			"jsonrpc": "2.0",
			"id":      3,
			"method":  "session/set_config_option",
			"params":  map[string]any{"sessionId": s2.SessionID, "configId": ProfileConfigOptionID, "value": "personal"},
		})
		h.waitForID(t, "3")

		// Wait for lazy switch completion notification (non-switching personal).
		h.waitFor(t, "lazy switch fallback completion", func(msg *RPCMessage) bool {
			if msg.Method != "session/update" {
				return false
			}
			var p struct {
				Update struct {
					SessionUpdate string          `json:"sessionUpdate"`
					ConfigOptions json.RawMessage `json:"configOptions"`
				} `json:"update"`
			}
			if json.Unmarshal(msg.Params, &p) != nil || p.Update.SessionUpdate != "config_option_update" {
				return false
			}
			opt := findConfigOption(t, p.Update.ConfigOptions, ProfileConfigOptionID)
			return opt.CurrentValue == "personal" && !strings.Contains(opt.Name, "⏳")
		})

		deleted := cat.getDeletedCalls()
		if len(deleted) != 1 || deleted[0] != (deleteCall{profileName: "personal", sessionID: "backend-sess-1"}) {
			t.Fatalf("expected migrated pre-fallback draft personal/backend-sess-1 pruned, got %+v", deleted)
		}
	})

	t.Run("SupersedePrunesAbandonedNewDraft", func(t *testing.T) {
		cat := &fakeCatalog{
			profiles:   []string{"work", "khoi", "david"},
			autoTarget: "work",
		}
		khoiNewEntered := make(chan struct{})
		releaseKhoiNew := make(chan struct{})
		var khoiCloseDone atomic.Bool

		h := startProxyHarness(t, "work", "work", cat, func(b *fakeBackend, ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *RPCError, error) {
			switch method {
			case "session/new":
				switch b.profileName {
				case "work":
					raw, _ := json.Marshal(map[string]any{"sessionId": "work-sess-1", "configOptions": []ConfigOption{}})
					return raw, nil, nil
				case "khoi":
					close(khoiNewEntered)
					<-releaseKhoiNew
					raw, _ := json.Marshal(map[string]any{"sessionId": "khoi-abandoned-sess", "configOptions": []ConfigOption{}})
					return raw, nil, nil
				case "david":
					raw, _ := json.Marshal(map[string]any{"sessionId": "david-winner-sess", "configOptions": []ConfigOption{}})
					return raw, nil, nil
				}
			case "session/resume":
				if b.profileName == "khoi" {
					return nil, &RPCError{Code: -32000, Message: "resume disabled"}, nil
				}
				raw, _ := json.Marshal(map[string]any{"sessionId": extractSessionID(params), "configOptions": []ConfigOption{}})
				return raw, nil, nil
			case "session/close":
				if b.profileName == "khoi" {
					khoiCloseDone.Store(true)
				}
			}
			return b.defaultHandle(method, params)
		})

		h.send(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
		h.waitForID(t, "1")

		h.send(t, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": "/repo"}})
		r2 := h.waitForID(t, "2")
		var s2 struct {
			SessionID string `json:"sessionId"`
		}
		_ = json.Unmarshal(r2.Result, &s2)

		// First lazy switch -> khoi, wait until khoi session/new is in flight.
		h.send(t, map[string]any{
			"jsonrpc": "2.0",
			"id":      3,
			"method":  "session/set_config_option",
			"params":  map[string]any{"sessionId": s2.SessionID, "configId": ProfileConfigOptionID, "value": "khoi"},
		})
		h.waitForID(t, "3")
		<-khoiNewEntered

		// Supersede with david BEFORE khoi finishes.
		h.send(t, map[string]any{
			"jsonrpc": "2.0",
			"id":      4,
			"method":  "session/set_config_option",
			"params":  map[string]any{"sessionId": s2.SessionID, "configId": ProfileConfigOptionID, "value": "david"},
		})
		h.waitForID(t, "4")

		// Release khoi's in-flight session/new so it completes after switchGen incremented.
		close(releaseKhoiNew)

		// Wait until david completes and khoi's abandoned draft has been pruned.
		h.waitFor(t, "david switch completion", func(msg *RPCMessage) bool {
			if msg.Method != "session/update" {
				return false
			}
			var p struct {
				Update struct {
					SessionUpdate string          `json:"sessionUpdate"`
					ConfigOptions json.RawMessage `json:"configOptions"`
				} `json:"update"`
			}
			if json.Unmarshal(msg.Params, &p) != nil || p.Update.SessionUpdate != "config_option_update" {
				return false
			}
			opt := findConfigOption(t, p.Update.ConfigOptions, ProfileConfigOptionID)
			return opt.CurrentValue == "david" && !strings.Contains(opt.Name, "⏳")
		})

		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			deleted := cat.getDeletedCalls()
			found := false
			for _, d := range deleted {
				if d == (deleteCall{profileName: "khoi", sessionID: "khoi-abandoned-sess"}) {
					found = true
				}
				if d.profileName == "david" {
					t.Fatalf("winning david session must not be deleted while active: %+v", deleted)
				}
			}
			if found && khoiCloseDone.Load() {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		deleted := cat.getDeletedCalls()
		var prunedKhoi bool
		for _, d := range deleted {
			if d == (deleteCall{profileName: "khoi", sessionID: "khoi-abandoned-sess"}) {
				prunedKhoi = true
			}
		}
		if !prunedKhoi {
			t.Fatalf("expected superseded khoi/khoi-abandoned-sess pruned, got %+v", deleted)
		}
	})

	t.Run("CloseDuringMigratedLazySwitchPrunesTargetProfile", func(t *testing.T) {
		cat := &fakeCatalog{
			profiles:   []string{"work", "personal"},
			autoTarget: "work",
		}
		resumeEntered := make(chan struct{})
		releaseResume := make(chan struct{})

		h := startProxyHarness(t, "work", "work", cat, func(b *fakeBackend, ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *RPCError, error) {
			switch method {
			case "session/new":
				raw, _ := json.Marshal(map[string]any{"sessionId": "draft-1", "configOptions": []ConfigOption{}})
				return raw, nil, nil
			case "session/resume":
				close(resumeEntered)
				<-releaseResume
				return nil, &RPCError{Code: -32000, Message: "cancelled"}, nil
			default:
				return b.defaultHandle(method, params)
			}
		})

		h.send(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
		h.waitForID(t, "1")

		h.send(t, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": "/repo"}})
		r2 := h.waitForID(t, "2")
		var s2 struct {
			SessionID string `json:"sessionId"`
		}
		_ = json.Unmarshal(r2.Result, &s2)

		h.send(t, map[string]any{
			"jsonrpc": "2.0",
			"id":      3,
			"method":  "session/set_config_option",
			"params":  map[string]any{"sessionId": s2.SessionID, "configId": ProfileConfigOptionID, "value": "personal"},
		})
		h.waitForID(t, "3")
		<-resumeEntered

		// Unblock resume shortly after session/close sends cancel so <-ps.done finishes promptly.
		go func() {
			time.Sleep(15 * time.Millisecond)
			close(releaseResume)
		}()

		h.send(t, map[string]any{"jsonrpc": "2.0", "id": 4, "method": "session/close", "params": map[string]any{"sessionId": s2.SessionID}})
		if r4 := h.waitForID(t, "4"); r4.Error != nil {
			t.Fatalf("session/close failed: %+v", r4.Error)
		}

		deleted := cat.getDeletedCalls()
		if len(deleted) != 1 || deleted[0] != (deleteCall{profileName: "personal", sessionID: "draft-1"}) {
			t.Fatalf("expected migrated draft pruned on personal/draft-1, got %+v", deleted)
		}
	})
}

func TestExtractSessionIDAndRewriteFastPath(t *testing.T) {
	if got := extractSessionID(json.RawMessage(`{"sessionId":"sess-first","update":{"sessionId":"nested-ignored","content":"hello"}}`)); got != "sess-first" {
		t.Errorf("expected sess-first, got %q", got)
	}
	if got := extractSessionID(json.RawMessage(`{"update":{"sessionId":"nested-ignored","text":"a \"quoted\" } brace"},"sessionId":"sess-last"}`)); got != "sess-last" {
		t.Errorf("expected sess-last, got %q", got)
	}
	if got := extractSessionID(json.RawMessage(`{"update":{"sessionId":"nested-only"}}`)); got != "" {
		t.Errorf("expected empty when only nested sessionId exists, got %q", got)
	}
	if got := extractSessionID(json.RawMessage(`{"sessionId":"has \"quote\" inside"}`)); got != `has "quote" inside` {
		t.Errorf("expected escaped quote preserved, got %q", got)
	}
	if got := extractSessionID(nil); got != "" {
		t.Errorf("expected empty for nil, got %q", got)
	}
	if got := extractSessionID(json.RawMessage(`not json`)); got != "" {
		t.Errorf("expected empty for invalid json, got %q", got)
	}

	orig := json.RawMessage(`{"sessionId":"same-id","update":{"chunk":"big payload"}}`)
	unchanged := rewriteSessionID(orig, "same-id", "same-id")
	if len(unchanged) == 0 || &unchanged[0] != &orig[0] {
		t.Errorf("expected zero-alloc fast-path returning exact slice when from == to")
	}

	rewritten := rewriteSessionID(orig, "same-id", "new-id")
	if extractSessionID(rewritten) != "new-id" {
		t.Errorf("expected rewritten sessionId=new-id, got %s", string(rewritten))
	}
}

func TestProxy_ConfigOptionUpdateOnReadLoopUsesMemoryCacheWithoutLockOrDisk(t *testing.T) {
	cat := &fakeCatalog{
		profiles:   []string{"work", "personal"},
		autoTarget: "work",
		fastQuotas: map[string]map[string]*QuotaSnapshot{
			"gemini-4-neon": {
				"work":     {Fraction5H: 0.80, FractionWeekly: 0.90},
				"personal": {Fraction5H: 0.95, FractionWeekly: 0.98},
			},
		},
		freshQuotas: map[string]map[string]*QuotaSnapshot{
			"gemini-4-neon": {
				"work":     {Fraction5H: 0.81, FractionWeekly: 0.90},
				"personal": {Fraction5H: 0.95, FractionWeekly: 0.98},
			},
		},
	}

	h := startProxyHarness(t, "work", "work", cat, nil)
	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	h.waitForID(t, "1")

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": "/repo"}})
	r2 := h.waitForID(t, "2")
	var s2 struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(r2.Result, &s2)

	// Wait until initial background quota refresh finishes updating cached profiles & quotas.
	h.waitFor(t, "initial quota refresh notification", func(m *RPCMessage) bool {
		return m.Method == "session/update" && strings.Contains(string(m.Params), "work · 81%")
	})
	// Wait briefly for refresh goroutine to finish recording everything.
	h.proxy.bgWg.Wait()

	beforeList := cat.listProfilesCnt.Load()
	beforeFast := cat.fastQuotaCnt.Load()

	// Backend emits config_option_update on pb.readLoop -> must read profile list & quota from memory only.
	workB := h.latestBackend("work")
	if workB == nil {
		t.Fatalf("expected live work backend")
	}
	snap := h.proxy.getSessionSnapshot(s2.SessionID)
	if snap == nil {
		t.Fatalf("missing session snapshot")
	}
	backendUpd, _ := json.Marshal(map[string]any{
		"sessionId": snap.backendSessionID,
		"update": map[string]any{
			"sessionUpdate": "config_option_update",
			"configOptions": []ConfigOption{
				{ID: "model", Name: "Model", Category: "model", Type: "select", CurrentValue: "gemini-4-neon"},
				{ID: "thought_level", Name: "Thinking Level", Category: "thought_level", Type: "select", CurrentValue: "xhigh"},
			},
		},
	})
	workB.onServerMsg("work", &RPCMessage{JSONRPC: "2.0", Method: "session/update", Params: backendUpd})

	forwarded := h.waitFor(t, "forwarded config_option_update", func(m *RPCMessage) bool {
		return m.Method == "session/update" && strings.Contains(string(m.Params), `"xhigh"`)
	})

	if gotList := cat.listProfilesCnt.Load(); gotList != beforeList {
		t.Errorf("expected ListEnabledProfiles not called during readLoop config_option_update (before=%d after=%d)", beforeList, gotList)
	}
	if gotFast := cat.fastQuotaCnt.Load(); gotFast != beforeFast {
		t.Errorf("expected GetFastQuota not called during readLoop config_option_update (before=%d after=%d)", beforeFast, gotFast)
	}

	var fwdParams struct {
		Update struct {
			ConfigOptions json.RawMessage `json:"configOptions"`
		} `json:"update"`
	}
	if err := json.Unmarshal(forwarded.Params, &fwdParams); err != nil {
		t.Fatalf("unmarshal forwarded params: %v", err)
	}
	if opt := findConfigOption(t, fwdParams.Update.ConfigOptions, ProfileConfigOptionID); opt.CurrentValue != "work" {
		t.Errorf("expected agys_profile=work, got %+v", opt)
	}
	if opt := findConfigOption(t, fwdParams.Update.ConfigOptions, AutoApproveConfigOptionID); opt.CurrentValue != "off" {
		t.Errorf("expected agys_auto_approve=off, got %+v", opt)
	}
	if opt := findConfigOption(t, fwdParams.Update.ConfigOptions, QuotaFallbackConfigOptionID); opt.CurrentValue != "off" {
		t.Errorf("expected agys_quota_fallback=off, got %+v", opt)
	}
}

func TestProxy_AutoApproveToggleInterceptsPermissionRequests(t *testing.T) {
	cat := &fakeCatalog{
		profiles:   []string{"work"},
		autoTarget: "work",
	}

	h := startProxyHarness(t, "work", "work", cat, nil)
	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	h.waitForID(t, "1")

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": "/repo"}})
	r2 := h.waitForID(t, "2")
	var s2 struct {
		SessionID     string          `json:"sessionId"`
		ConfigOptions json.RawMessage `json:"configOptions"`
	}
	_ = json.Unmarshal(r2.Result, &s2)

	if opt := findConfigOption(t, s2.ConfigOptions, AutoApproveConfigOptionID); opt.CurrentValue != "off" {
		t.Fatalf("expected agys_auto_approve default=off, got %+v", opt)
	}

	workB := h.latestBackend("work")
	snap := h.proxy.getSessionSnapshot(s2.SessionID)

	sendPerm := func(reqID string, options []map[string]any) {
		permParams, _ := json.Marshal(map[string]any{
			"sessionId": snap.backendSessionID,
			"options":   options,
		})
		workB.onServerMsg("work", &RPCMessage{
			JSONRPC: "2.0",
			ID:      json.RawMessage(fmt.Sprintf("%q", reqID)),
			Method:  "session/request_permission",
			Params:  permParams,
		})
	}

	// 1. When off: forwards permission request to client.
	stdOptions := []map[string]any{
		{"optionId": "allow_once", "kind": "allow_once", "name": "Allow Once"},
		{"optionId": "reject_once", "kind": "reject_once", "name": "Reject"},
	}
	sendPerm("perm-1", stdOptions)
	fwd1 := h.waitFor(t, "perm-1 forwarded to client", func(m *RPCMessage) bool {
		return m.Method == "session/request_permission"
	})
	h.send(t, map[string]any{"jsonrpc": "2.0", "id": fwd1.ID, "result": map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": "reject_once"}}})

	// 2. Toggle agys_auto_approve -> "on".
	h.send(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "session/set_config_option",
		"params":  map[string]any{"sessionId": s2.SessionID, "configId": AutoApproveConfigOptionID, "value": "on"},
	})
	r3 := h.waitForID(t, "3")
	if r3.Error != nil {
		t.Fatalf("toggle auto-approve on failed: %+v", r3.Error)
	}
	var s3 struct {
		ConfigOptions json.RawMessage `json:"configOptions"`
	}
	_ = json.Unmarshal(r3.Result, &s3)
	if opt := findConfigOption(t, s3.ConfigOptions, AutoApproveConfigOptionID); opt.CurrentValue != "on" {
		t.Fatalf("expected agys_auto_approve=on after toggle, got %+v", opt)
	}

	// 3. When on: proxy responds directly to backend with allow_once and does NOT forward to client.
	sendPerm("perm-2", stdOptions)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		workB.mu.Lock()
		resp := workB.responses[`"perm-2"`]
		workB.mu.Unlock()
		if resp != nil {
			var parsed struct {
				Outcome struct {
					Outcome  string `json:"outcome"`
					OptionID string `json:"optionId"`
				} `json:"outcome"`
			}
			if err := json.Unmarshal(resp.Result, &parsed); err != nil {
				t.Fatalf("unmarshal auto-approve response: %v", err)
			}
			if parsed.Outcome.Outcome != "selected" || parsed.Outcome.OptionID != "allow_once" {
				t.Fatalf("unexpected auto-approve outcome: %+v", parsed)
			}
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	workB.mu.Lock()
	if workB.responses[`"perm-2"`] == nil {
		workB.mu.Unlock()
		t.Fatalf("expected proxy to respond directly to perm-2")
	}
	workB.mu.Unlock()

	// 4. When options have no allow option even with auto-approve=on, safely forward to client.
	sendPerm("perm-no-allow", []map[string]any{
		{"optionId": "reject_once", "kind": "reject_once", "name": "Reject"},
	})
	fwdNoAllow := h.waitFor(t, "perm-no-allow forwarded when no allow option", func(m *RPCMessage) bool {
		return m.Method == "session/request_permission"
	})
	h.send(t, map[string]any{"jsonrpc": "2.0", "id": fwdNoAllow.ID, "result": map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}})

	// 5. Toggle back -> "off", next request forwards to client again.
	h.send(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      4,
		"method":  "session/set_config_option",
		"params":  map[string]any{"sessionId": s2.SessionID, "configId": AutoApproveConfigOptionID, "value": "off"},
	})
	h.waitForID(t, "4")

	sendPerm("perm-3", stdOptions)
	fwd3 := h.waitFor(t, "perm-3 forwarded after toggle off", func(m *RPCMessage) bool {
		return m.Method == "session/request_permission"
	})
	h.send(t, map[string]any{"jsonrpc": "2.0", "id": fwd3.ID, "result": map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": "allow_once"}}})
}

func TestProxy_QuotaFallbackMigratesAndRetriesOnQuotaError(t *testing.T) {
	t.Run("AutoSessionDefaultsToOnAndFallsBackOnQuotaError", func(t *testing.T) {
		cat := &fakeCatalog{
			profiles:   []string{"work", "personal"},
			autoTarget: "work",
			freshQuotas: map[string]map[string]*QuotaSnapshot{
				"gemini-4-neon": {
					"work":     {Fraction5H: 0.90, FractionWeekly: 0.90},
					"personal": {Fraction5H: 0.95, FractionWeekly: 0.98},
				},
			},
		}

		var workPrompts, personalPrompts atomic.Int32
		h := startProxyHarness(t, "auto", "work", cat, func(b *fakeBackend, ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *RPCError, error) {
			switch method {
			case "session/prompt":
				if b.profileName == "work" {
					workPrompts.Add(1)
					return nil, &RPCError{Code: 429, Message: "RESOURCE_EXHAUSTED: quota exceeded"}, nil
				}
				personalPrompts.Add(1)
				return json.RawMessage(`{"stopReason":"end_turn"}`), nil, nil
			case "session/resume":
				sid := extractSessionID(params)
				raw, _ := json.Marshal(map[string]any{
					"sessionId": sid,
					"configOptions": []ConfigOption{
						{ID: "model", Name: "Model", Category: "model", Type: "select", CurrentValue: "gemini-4-neon"},
					},
				})
				return raw, nil, nil
			default:
				return b.defaultHandle(method, params)
			}
		})

		h.send(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
		h.waitForID(t, "1")

		h.send(t, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": "/repo"}})
		r2 := h.waitForID(t, "2")
		var s2 struct {
			SessionID     string          `json:"sessionId"`
			ConfigOptions json.RawMessage `json:"configOptions"`
		}
		_ = json.Unmarshal(r2.Result, &s2)

		if opt := findConfigOption(t, s2.ConfigOptions, QuotaFallbackConfigOptionID); opt.CurrentValue != "on" {
			t.Fatalf("expected auto session agys_quota_fallback default=on, got %+v", opt)
		}

		// Prompt hits 429 on work -> proxy must migrate to personal and succeed!
		h.send(t, map[string]any{"jsonrpc": "2.0", "id": 3, "method": "session/prompt", "params": map[string]any{"sessionId": s2.SessionID, "prompt": []any{map[string]any{"type": "text", "text": "hello"}}}})

		var sawNotice, sawProfileSwitch bool
		deadline := time.After(3 * time.Second)
		var promptResp *RPCMessage
		for promptResp == nil {
			select {
			case m, ok := <-h.messages:
				if !ok {
					t.Fatalf("stream closed waiting for fallback prompt")
				}
				if canonicalIDKey(m.ID) == "3" {
					promptResp = m
				} else if m.Method == "session/update" {
					body := string(m.Params)
					if strings.Contains(body, "hit quota limit") && strings.Contains(body, "personal") {
						sawNotice = true
					}
					if strings.Contains(body, `"config_option_update"`) && strings.Contains(body, `"personal"`) {
						var upd struct {
							Update struct {
								ConfigOptions json.RawMessage `json:"configOptions"`
							} `json:"update"`
						}
						if json.Unmarshal(m.Params, &upd) == nil {
							opt := findConfigOption(t, upd.Update.ConfigOptions, ProfileConfigOptionID)
							if strings.Contains(opt.Description, "personal") || strings.Contains(opt.Options[0].Name, "personal") {
								sawProfileSwitch = true
							}
						}
					}
				}
			case <-deadline:
				t.Fatalf("timeout waiting for fallback prompt completion")
			}
		}

		if promptResp.Error != nil {
			t.Fatalf("expected fallback prompt retry to succeed, got error %+v", promptResp.Error)
		}
		if workPrompts.Load() != 1 || personalPrompts.Load() != 1 {
			t.Errorf("expected 1 attempt on work and 1 retry on personal, got work=%d personal=%d", workPrompts.Load(), personalPrompts.Load())
		}
		if !sawNotice {
			t.Errorf("expected agent_message_chunk fallback notice before retry")
		}
		if !sawProfileSwitch {
			t.Errorf("expected config_option_update reflecting switched profile personal")
		}

		cat.mu.Lock()
		migs := append([]migrateCall(nil), cat.migrateCalls...)
		cat.mu.Unlock()
		if len(migs) != 1 || migs[0].src != "work" || migs[0].dest != "personal" {
			t.Errorf("expected MigrateConversation work->personal, got %+v", migs)
		}
	})

	t.Run("PinnedDefaultsOffAndNonQuotaErrorDoesNotFallback", func(t *testing.T) {
		cat := &fakeCatalog{
			profiles:   []string{"work", "personal"},
			autoTarget: "work",
			freshQuotas: map[string]map[string]*QuotaSnapshot{
				"gemini-4-neon": {
					"work":     {Fraction5H: 0.90, FractionWeekly: 0.90},
					"personal": {Fraction5H: 0.95, FractionWeekly: 0.98},
				},
			},
		}

		var promptCount atomic.Int32
		h := startProxyHarness(t, "work", "work", cat, func(b *fakeBackend, ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *RPCError, error) {
			if method == "session/prompt" {
				n := promptCount.Add(1)
				if n == 1 {
					return nil, &RPCError{Code: 429, Message: "RESOURCE_EXHAUSTED"}, nil
				}
				return nil, &RPCError{Code: -32000, Message: "syntax error in tool"}, nil
			}
			return b.defaultHandle(method, params)
		})

		h.send(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
		h.waitForID(t, "1")

		h.send(t, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": "/repo"}})
		r2 := h.waitForID(t, "2")
		var s2 struct {
			SessionID     string          `json:"sessionId"`
			ConfigOptions json.RawMessage `json:"configOptions"`
		}
		_ = json.Unmarshal(r2.Result, &s2)

		if opt := findConfigOption(t, s2.ConfigOptions, QuotaFallbackConfigOptionID); opt.CurrentValue != "off" {
			t.Fatalf("expected pinned profile agys_quota_fallback default=off, got %+v", opt)
		}

		// With fallback off, 429 must return directly without migration.
		h.send(t, map[string]any{"jsonrpc": "2.0", "id": 3, "method": "session/prompt", "params": map[string]any{"sessionId": s2.SessionID}})
		r3 := h.waitForID(t, "3")
		if r3.Error == nil || r3.Error.Code != 429 {
			t.Fatalf("expected raw 429 when fallback=off, got %+v", r3)
		}

		// Turn fallback on, non-quota error must NOT trigger migration.
		h.send(t, map[string]any{"jsonrpc": "2.0", "id": 4, "method": "session/set_config_option", "params": map[string]any{"sessionId": s2.SessionID, "configId": QuotaFallbackConfigOptionID, "value": "on"}})
		h.waitForID(t, "4")

		h.send(t, map[string]any{"jsonrpc": "2.0", "id": 5, "method": "session/prompt", "params": map[string]any{"sessionId": s2.SessionID}})
		r5 := h.waitForID(t, "5")
		if r5.Error == nil || !strings.Contains(r5.Error.Message, "syntax error") {
			t.Fatalf("expected syntax error directly, got %+v", r5)
		}

		cat.mu.Lock()
		migs := len(cat.migrateCalls)
		cat.mu.Unlock()
		if migs != 0 {
			t.Errorf("expected zero migrations, got %d", migs)
		}
	})

	t.Run("AllProfilesExhaustedReturnsOriginalErrorWithoutLoop", func(t *testing.T) {
		cat := &fakeCatalog{
			profiles:   []string{"work", "personal"},
			autoTarget: "work",
			freshQuotas: map[string]map[string]*QuotaSnapshot{
				"gemini-4-neon": {
					"work":     {Fraction5H: 0.0, FractionWeekly: 0.0},
					"personal": {Fraction5H: 0.0, FractionWeekly: 0.0},
				},
			},
		}

		var workCalls atomic.Int32
		h := startProxyHarness(t, "auto", "work", cat, func(b *fakeBackend, ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *RPCError, error) {
			if method == "session/prompt" {
				workCalls.Add(1)
				return nil, &RPCError{Code: 429, Message: "quota exceeded"}, nil
			}
			return b.defaultHandle(method, params)
		})

		h.send(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
		h.waitForID(t, "1")
		h.send(t, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": "/repo"}})
		r2 := h.waitForID(t, "2")
		var s2 struct {
			SessionID string `json:"sessionId"`
		}
		_ = json.Unmarshal(r2.Result, &s2)

		h.send(t, map[string]any{"jsonrpc": "2.0", "id": 3, "method": "session/prompt", "params": map[string]any{"sessionId": s2.SessionID}})
		r3 := h.waitForID(t, "3")
		if r3.Error == nil || r3.Error.Code != 429 {
			t.Fatalf("expected original 429 returned when no candidate has quota, got %+v", r3)
		}
		if workCalls.Load() != 1 {
			t.Errorf("expected single prompt attempt without infinite loop, got %d", workCalls.Load())
		}
	})

	t.Run("RankingPrefersHigh5HOverLow5HHighWeekly", func(t *testing.T) {
		cat1 := &fakeCatalog{
			profiles: []string{"work", "profA", "profB"},
			freshQuotas: map[string]map[string]*QuotaSnapshot{
				"gemini-4-neon": {
					"profA": {Fraction5H: 0.95, FractionWeekly: 0.80},
					"profB": {Fraction5H: 0.05, FractionWeekly: 0.99},
				},
			},
		}
		p1 := New(Config{Catalog: cat1})
		if got := p1.selectFallbackProfile(context.Background(), "gemini-4-neon", map[string]bool{"work": true}); got != "profA" {
			t.Errorf("expected profA (5h=95%%) over profB (5h=5%%, wk=99%%), got %q", got)
		}

		cat2 := &fakeCatalog{
			profiles: []string{"work", "profA", "profB", "profC"},
			freshQuotas: map[string]map[string]*QuotaSnapshot{
				"gemini-4-neon": {
					"profA": {Fraction5H: 0.95, FractionWeekly: 0.80},
					"profB": {Fraction5H: 0.05, FractionWeekly: 0.99},
					"profC": {Fraction5H: 0.92, FractionWeekly: 0.96},
				},
			},
		}
		p2 := New(Config{Catalog: cat2})
		if got := p2.selectFallbackProfile(context.Background(), "gemini-4-neon", map[string]bool{"work": true}); got != "profC" {
			t.Errorf("expected profC (5h=92%% >=90%% and wk=96%%), got %q", got)
		}

		// Skip candidate with weekly < 20% when a healthy >= 20% weekly candidate exists.
		cat3 := &fakeCatalog{
			profiles: []string{"work", "lowWk", "healthyWk"},
			freshQuotas: map[string]map[string]*QuotaSnapshot{
				"gemini-4-neon": {
					"lowWk":     {Fraction5H: 0.95, FractionWeekly: 0.15},
					"healthyWk": {Fraction5H: 0.80, FractionWeekly: 0.80},
				},
			},
		}
		p3 := New(Config{Catalog: cat3})
		if got := p3.selectFallbackProfile(context.Background(), "gemini-4-neon", map[string]bool{"work": true}); got != "healthyWk" {
			t.Errorf("expected healthyWk (wk=80%%) over lowWk (wk=15%%), got %q", got)
		}

		// Fall back to < 20% weekly candidates when all viable candidates are < 20%,
		// while still rejecting exhausted 0% weekly candidates.
		cat4 := &fakeCatalog{
			profiles: []string{"work", "exhaustedWk", "lowWkA", "lowWkB"},
			freshQuotas: map[string]map[string]*QuotaSnapshot{
				"gemini-4-neon": {
					"exhaustedWk": {Fraction5H: 0.99, FractionWeekly: 0.00},
					"lowWkA":      {Fraction5H: 0.95, FractionWeekly: 0.10},
					"lowWkB":      {Fraction5H: 0.92, FractionWeekly: 0.18},
				},
			},
		}
		p4 := New(Config{Catalog: cat4})
		if got := p4.selectFallbackProfile(context.Background(), "gemini-4-neon", map[string]bool{"work": true}); got != "lowWkB" {
			t.Errorf("expected lowWkB (wk=18%%) in <20%% fallback while skipping exhaustedWk, got %q", got)
		}

		// Prefer unactivated candidate (weekly=100% with 5h>=50%) over active candidate with higher 5h.
		cat5 := &fakeCatalog{
			profiles: []string{"work", "activeHigh5H", "unactivated", "unactLow5H"},
			freshQuotas: map[string]map[string]*QuotaSnapshot{
				"gemini-4-neon": {
					"activeHigh5H": {Fraction5H: 0.95, FractionWeekly: 0.90},
					"unactivated":  {Fraction5H: 0.85, FractionWeekly: 1.0},
					"unactLow5H":   {Fraction5H: 0.40, FractionWeekly: 1.0},
				},
			},
		}
		p5 := New(Config{Catalog: cat5})
		if got := p5.selectFallbackProfile(context.Background(), "gemini-4-neon", map[string]bool{"work": true}); got != "unactivated" {
			t.Errorf("expected unactivated (wk=100%%, 5h=85%%) over activeHigh5H and unactLow5H, got %q", got)
		}
	})

	t.Run("PartialFailureClearsStaleBackendSessionIDAndOmitsRetryNotice", func(t *testing.T) {
		cat := &fakeCatalog{
			profiles:   []string{"work", "personal"},
			autoTarget: "work",
			freshQuotas: map[string]map[string]*QuotaSnapshot{
				"gemini-4-neon": {
					"work":     {Fraction5H: 0.90, FractionWeekly: 0.90},
					"personal": {Fraction5H: 0.95, FractionWeekly: 0.98},
				},
			},
		}

		h := startProxyHarness(t, "auto", "work", cat, func(b *fakeBackend, ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *RPCError, error) {
			if b.profileName == "work" && method == "session/prompt" {
				return nil, &RPCError{Code: 429, Message: "RESOURCE_EXHAUSTED"}, nil
			}
			if b.profileName == "personal" && (method == "session/resume" || method == "session/new") {
				return nil, &RPCError{Code: -32000, Message: "personal backend unavailable"}, nil
			}
			return b.defaultHandle(method, params)
		})

		h.send(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
		h.waitForID(t, "1")
		h.send(t, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": "/repo"}})
		r2 := h.waitForID(t, "2")
		var s2 struct {
			SessionID string `json:"sessionId"`
		}
		_ = json.Unmarshal(r2.Result, &s2)

		h.send(t, map[string]any{"jsonrpc": "2.0", "id": 3, "method": "session/prompt", "params": map[string]any{"sessionId": s2.SessionID}})

		var sawRetryNotice, sawFailedOption bool
		var promptResp *RPCMessage
		deadline := time.After(3 * time.Second)
		for promptResp == nil {
			select {
			case m, ok := <-h.messages:
				if !ok {
					t.Fatalf("stream closed waiting for prompt response")
				}
				if canonicalIDKey(m.ID) == "3" {
					promptResp = m
				} else if m.Method == "session/update" {
					body := string(m.Params)
					if strings.Contains(body, "switching to") && strings.Contains(body, "retrying") {
						sawRetryNotice = true
					}
					if strings.Contains(body, `"config_option_update"`) && strings.Contains(body, "⚠️") {
						sawFailedOption = true
					}
				}
			case <-deadline:
				t.Fatalf("timeout waiting for prompt failure response")
			}
		}

		if promptResp.Error == nil || promptResp.Error.Code != 429 {
			t.Fatalf("expected original 429 error returned, got %+v", promptResp)
		}
		if sawRetryNotice {
			t.Errorf("expected NO switching/retrying agent_message_chunk notice when fallback migration fails")
		}
		if !sawFailedOption {
			t.Errorf("expected config_option_update warning badge after partial migration failure")
		}

		snap := h.proxy.getSessionSnapshot(s2.SessionID)
		if snap == nil {
			t.Fatalf("expected session snapshot to still exist")
		}
		if snap.backendSessionID != "" {
			t.Errorf("expected stale backendSessionID cleared after partial fallback failure, got %q", snap.backendSessionID)
		}
		if snap.lastSwitchErr == nil {
			t.Errorf("expected lastSwitchErr recorded after partial fallback failure")
		}
	})
}

func TestBuildProfileOption_CallsGetFastQuotaAtMostOncePerProfile(t *testing.T) {
	cat := &fakeCatalog{
		profiles: []string{"work"},
		fastQuotas: map[string]map[string]*QuotaSnapshot{
			"gemini-4-neon": {
				"work": {Fraction5H: -1, FractionWeekly: -1, Email: "a@b.com"},
			},
		},
	}
	p := New(Config{Catalog: cat})
	_ = p.buildProfileOptionFast("work", "work", "gemini-4-neon")
	if got := cat.fastQuotaCnt.Load(); got != 1 {
		t.Errorf("expected GetFastQuota called once when fractions < 0, got %d", got)
	}
}

func TestProxy_SessionNewAndForkBufferEarlyNotificationsUntilAfterResponse(t *testing.T) {
	cat := &fakeCatalog{
		profiles:   []string{"work"},
		autoTarget: "work",
	}

	h := startProxyHarness(t, "work", "work", cat, func(b *fakeBackend, ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *RPCError, error) {
		switch method {
		case "session/new":
			resRaw, rpcErr, callErr := b.defaultHandle(method, params)
			var out struct {
				SessionID string `json:"sessionId"`
			}
			_ = json.Unmarshal(resRaw, &out)
			cmdUpd, _ := json.Marshal(map[string]any{
				"sessionId": out.SessionID,
				"update":    map[string]any{"sessionUpdate": "available_commands_update", "availableCommands": []any{map[string]any{"name": "/help"}}},
			})
			usageUpd, _ := json.Marshal(map[string]any{
				"sessionId": out.SessionID,
				"update":    map[string]any{"sessionUpdate": "usage_update", "used": 1, "size": 100},
			})
			b.onServerMsg(b.profileName, &RPCMessage{JSONRPC: "2.0", Method: "session/update", Params: cmdUpd})
			b.onServerMsg(b.profileName, &RPCMessage{JSONRPC: "2.0", Method: "session/update", Params: usageUpd})
			return resRaw, rpcErr, callErr
		case "session/fork":
			forkSID := "work-fork-1"
			cmdUpd, _ := json.Marshal(map[string]any{
				"sessionId": forkSID,
				"update":    map[string]any{"sessionUpdate": "available_commands_update", "availableCommands": []any{map[string]any{"name": "/forked"}}},
			})
			usageUpd, _ := json.Marshal(map[string]any{
				"sessionId": forkSID,
				"update":    map[string]any{"sessionUpdate": "usage_update", "used": 2, "size": 100},
			})
			b.onServerMsg(b.profileName, &RPCMessage{JSONRPC: "2.0", Method: "session/update", Params: cmdUpd})
			b.onServerMsg(b.profileName, &RPCMessage{JSONRPC: "2.0", Method: "session/update", Params: usageUpd})
			raw, _ := json.Marshal(map[string]any{"sessionId": forkSID, "configOptions": []ConfigOption{}})
			return raw, nil, nil
		default:
			return b.defaultHandle(method, params)
		}
	})

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	h.waitForID(t, "1")

	collectThreeOrdered := func(reqIDKey, label string) (resp *RPCMessage, sid string) {
		var order []string
		deadline := time.After(3 * time.Second)
		for len(order) < 3 {
			select {
			case m, ok := <-h.messages:
				if !ok {
					t.Fatalf("%s: stream closed waiting for ordered events (got %v)", label, order)
				}
				if canonicalIDKey(m.ID) == reqIDKey {
					resp = m
					var out struct {
						SessionID string `json:"sessionId"`
					}
					_ = json.Unmarshal(m.Result, &out)
					sid = out.SessionID
					order = append(order, "resp")
				} else if m.Method == "session/update" {
					var upd struct {
						SessionID string `json:"sessionId"`
						Update    struct {
							SessionUpdate string `json:"sessionUpdate"`
						} `json:"update"`
					}
					if json.Unmarshal(m.Params, &upd) == nil &&
						(upd.Update.SessionUpdate == "available_commands_update" || upd.Update.SessionUpdate == "usage_update") {
						order = append(order, upd.Update.SessionUpdate)
					}
				}
			case <-deadline:
				t.Fatalf("%s: timeout waiting for ordered events (got %v)", label, order)
			}
		}
		expected := []string{"resp", "available_commands_update", "usage_update"}
		for i := range expected {
			if order[i] != expected[i] {
				t.Fatalf("%s: expected order %v, got %v", label, expected, order)
			}
		}
		return resp, sid
	}

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": "/repo"}})
	r2, newSID := collectThreeOrdered("2", "session/new")
	if r2.Error != nil || newSID == "" {
		t.Fatalf("session/new failed: %+v", r2)
	}

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 3, "method": "session/fork", "params": map[string]any{"sessionId": newSID, "cwd": "/repo"}})
	r3, forkSID := collectThreeOrdered("3", "session/fork")
	if r3.Error != nil || forkSID == "" {
		t.Fatalf("session/fork failed: %+v", r3)
	}
}

func TestProxy_SessionCancelAbortsInFlightQuotaFallback(t *testing.T) {
	var promptStarted atomic.Bool
	var refreshCanceled atomic.Bool
	var refreshOnce sync.Once
	refreshEntered := make(chan struct{})

	cat := &fakeCatalog{
		profiles:   []string{"work", "personal"},
		autoTarget: "work",
		onRefresh: func(ctx context.Context, profileName, modelName string) *QuotaSnapshot {
			if promptStarted.Load() && profileName == "personal" {
				refreshOnce.Do(func() { close(refreshEntered) })
				<-ctx.Done()
				refreshCanceled.Store(true)
				return nil
			}
			return &QuotaSnapshot{Fraction5H: 0.90, FractionWeekly: 0.90}
		},
	}

	var personalPrompts atomic.Int32
	h := startProxyHarness(t, "auto", "work", cat, func(b *fakeBackend, ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *RPCError, error) {
		if method == "session/prompt" {
			if b.profileName == "work" {
				return nil, &RPCError{Code: 429, Message: "RESOURCE_EXHAUSTED"}, nil
			}
			personalPrompts.Add(1)
			return json.RawMessage(`{"stopReason":"end_turn"}`), nil, nil
		}
		return b.defaultHandle(method, params)
	})

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	h.waitForID(t, "1")

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": "/repo"}})
	r2 := h.waitForID(t, "2")
	var s2 struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(r2.Result, &s2)

	// Wait for initial background quota refresh notification before triggering prompt fallback.
	h.waitFor(t, "initial quota refresh before prompt", func(m *RPCMessage) bool {
		return m.Method == "session/update" && strings.Contains(string(m.Params), "work · 90%")
	})
	promptStarted.Store(true)

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 3, "method": "session/prompt", "params": map[string]any{"sessionId": s2.SessionID}})
	<-refreshEntered

	// User clicks Stop -> proxy must immediately abort quota fallback without migrating or retrying.
	h.send(t, map[string]any{"jsonrpc": "2.0", "method": "session/cancel", "params": map[string]any{"sessionId": s2.SessionID}})

	r3 := h.waitForID(t, "3")
	if r3.Error == nil || r3.Error.Code != 429 {
		t.Fatalf("expected original 429 after fallback aborted by cancel, got %+v", r3)
	}
	if !refreshCanceled.Load() {
		t.Errorf("expected RefreshQuota context to cancel promptly on session/cancel")
	}
	if personalPrompts.Load() != 0 {
		t.Errorf("expected 0 prompt retries on personal after cancel, got %d", personalPrompts.Load())
	}
	cat.mu.Lock()
	migs := len(cat.migrateCalls)
	cat.mu.Unlock()
	if migs != 0 {
		t.Errorf("expected 0 migrations after cancel, got %d", migs)
	}
}

func TestProxy_AutoRecoversCrashedBackendOnNextPrompt(t *testing.T) {
	cat := &fakeCatalog{
		profiles:   []string{"work"},
		autoTarget: "work",
	}

	var resumeSID atomic.Value
	var promptCount atomic.Int32
	h := startProxyHarness(t, "work", "work", cat, func(b *fakeBackend, ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *RPCError, error) {
		switch method {
		case "session/prompt":
			n := promptCount.Add(1)
			raw, _ := json.Marshal(map[string]any{"stopReason": "end_turn", "turn": n})
			return raw, nil, nil
		case "session/resume":
			sid := extractSessionID(params)
			resumeSID.Store(sid)
			raw, _ := json.Marshal(map[string]any{
				"sessionId": sid,
				"configOptions": []ConfigOption{
					{ID: "model", Name: "Model", Category: "model", Type: "select", CurrentValue: "gemini-4-neon"},
				},
			})
			return raw, nil, nil
		default:
			return b.defaultHandle(method, params)
		}
	})

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	h.waitForID(t, "1")

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": "/repo"}})
	r2 := h.waitForID(t, "2")
	var s2 struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(r2.Result, &s2)

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 3, "method": "session/prompt", "params": map[string]any{"sessionId": s2.SessionID}})
	if r3 := h.waitForID(t, "3"); r3.Error != nil {
		t.Fatalf("prompt #1 failed: %+v", r3.Error)
	}

	// Simulate backend process crashing unexpectedly between turns.
	workB1 := h.latestBackend("work")
	if workB1 == nil {
		t.Fatalf("expected initial work backend")
	}
	_ = workB1.Close()

	// Next prompt on the same proxy session must respawn backend, call session/resume, and succeed.
	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 4, "method": "session/prompt", "params": map[string]any{"sessionId": s2.SessionID}})

	var sawRestartNotice bool
	var r4 *RPCMessage
	deadline := time.After(3 * time.Second)
	for r4 == nil {
		select {
		case m, ok := <-h.messages:
			if !ok {
				t.Fatalf("stream closed waiting for recovered prompt #2")
			}
			if canonicalIDKey(m.ID) == "4" {
				r4 = m
			} else if m.Method == "session/update" && strings.Contains(string(m.Params), "restarted") && strings.Contains(string(m.Params), "resumed") {
				sawRestartNotice = true
			}
		case <-deadline:
			t.Fatalf("timeout waiting for recovered prompt #2")
		}
	}

	if r4.Error != nil {
		t.Fatalf("expected prompt #2 to succeed after auto-recovery, got %+v", r4.Error)
	}
	if !sawRestartNotice {
		t.Errorf("expected agent_message_chunk restart/resumed notice during recovery")
	}
	if gotResume, _ := resumeSID.Load().(string); gotResume != s2.SessionID {
		t.Errorf("expected session/resume called with original sid %q, got %q", s2.SessionID, gotResume)
	}
	h.backendsMu.Lock()
	backendCount := len(h.backends["work"])
	h.backendsMu.Unlock()
	if backendCount != 2 {
		t.Errorf("expected 2 work backend instances (crashed + recovered), got %d", backendCount)
	}
}

type freshCatalogWrapper struct {
	*fakeCatalog
	onRefreshFresh func(ctx context.Context, profileName, modelName string) *QuotaSnapshot
	freshCnt       atomic.Int32
}

func (c *freshCatalogWrapper) RefreshQuotaFresh(ctx context.Context, profileName, modelName string) *QuotaSnapshot {
	c.freshCnt.Add(1)
	if c.onRefreshFresh != nil {
		return c.onRefreshFresh(ctx, profileName, modelName)
	}
	return c.fakeCatalog.RefreshQuota(ctx, profileName, modelName)
}

func TestProxy_PostPromptUsesFreshQuotaAndPicksUpExternalDiskUpdatesForOtherProfiles(t *testing.T) {
	baseCat := &fakeCatalog{
		profiles:   []string{"work", "personal"},
		autoTarget: "work",
		fastQuotas: map[string]map[string]*QuotaSnapshot{
			"gemini-4-neon": {
				"work":     {Fraction5H: 0.90, UpdatedAt: time.Now().Add(-time.Minute)},
				"personal": {Fraction5H: 0.95, UpdatedAt: time.Now().Add(-time.Minute)},
			},
		},
		freshQuotas: map[string]map[string]*QuotaSnapshot{
			"gemini-4-neon": {
				"work":     {Fraction5H: 0.85, UpdatedAt: time.Now()},
				"personal": {Fraction5H: 0.95, UpdatedAt: time.Now()},
			},
		},
	}

	var freshCalls []string
	var callsMu sync.Mutex
	cat := &freshCatalogWrapper{
		fakeCatalog: baseCat,
		onRefreshFresh: func(ctx context.Context, profileName, modelName string) *QuotaSnapshot {
			callsMu.Lock()
			freshCalls = append(freshCalls, profileName)
			callsMu.Unlock()
			return &QuotaSnapshot{Fraction5H: 0.72, CompactReset5H: "3h", UpdatedAt: time.Now()}
		},
	}

	h := startProxyHarness(t, "work", "work", cat, nil)
	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	h.waitForID(t, "1")
	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": "/repo"}})
	r2 := h.waitForID(t, "2")
	var s2 struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(r2.Result, &s2)

	h.waitFor(t, "initial quota refresh", func(m *RPCMessage) bool {
		return m.Method == "session/update" && strings.Contains(string(m.Params), "work · 85%")
	})
	h.proxy.bgWg.Wait()

	// Simulate CLI/Herdr writing a newer disk quota cache for "personal" while within cooldown.
	baseCat.mu.Lock()
	baseCat.fastQuotas["gemini-4-neon"]["personal"] = &QuotaSnapshot{
		Fraction5H:     0.88,
		CompactReset5H: "4h",
		UpdatedAt:      time.Now().Add(time.Second),
	}
	refreshBeforePrompt := baseCat.refreshCnt.Load()
	baseCat.mu.Unlock()

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 3, "method": "session/prompt", "params": map[string]any{"sessionId": s2.SessionID}})
	if r3 := h.waitForID(t, "3"); r3.Error != nil {
		t.Fatalf("prompt failed: %+v", r3.Error)
	}

	upd := h.waitFor(t, "post-prompt fresh active + external disk update", func(m *RPCMessage) bool {
		return m.Method == "session/update" && strings.Contains(string(m.Params), "work · 72%(3h)")
	})
	h.proxy.bgWg.Wait()

	if !strings.Contains(string(upd.Params), "personal · 88%(4h)") {
		t.Errorf("expected personal quota updated from newer disk cache without network call, got: %s", string(upd.Params))
	}
	if got := baseCat.refreshCnt.Load(); got != refreshBeforePrompt {
		t.Errorf("expected personal RefreshQuota not called during cooldown, before=%d after=%d", refreshBeforePrompt, got)
	}
	callsMu.Lock()
	defer callsMu.Unlock()
	if len(freshCalls) != 1 || freshCalls[0] != "work" {
		t.Errorf("expected RefreshQuotaFresh called once for active profile 'work', got %v", freshCalls)
	}
}

func TestProxy_QuotaRefreshBroadcastsToAllOpenSessionsAndShortRetriesOnError(t *testing.T) {
	var workAttempt atomic.Int32
	cat := &fakeCatalog{
		profiles:   []string{"work", "personal"},
		autoTarget: "work",
		fastQuotas: map[string]map[string]*QuotaSnapshot{
			"gemini-4-neon": {
				"work":     {Fraction5H: 0.90, UpdatedAt: time.Now().Add(-time.Minute)},
				"personal": {Fraction5H: 0.95, UpdatedAt: time.Now().Add(-time.Minute)},
			},
			"claude-sonnet-4-6": {
				"work":     {Fraction5H: 0.50, UpdatedAt: time.Now().Add(-time.Minute)},
				"personal": {Fraction5H: 0.90, UpdatedAt: time.Now().Add(-time.Minute)},
			},
		},
		onRefresh: func(ctx context.Context, profileName, modelName string) *QuotaSnapshot {
			if profileName == "work" {
				if workAttempt.Add(1) == 1 {
					// Simulate transient failure on first attempt
					return &QuotaSnapshot{Fraction5H: -1, FractionWeekly: -1}
				}
				if modelName == "claude-sonnet-4-6" {
					return &QuotaSnapshot{Fraction5H: 0.41, UpdatedAt: time.Now()}
				}
				return &QuotaSnapshot{Fraction5H: 0.77, UpdatedAt: time.Now()}
			}
			return &QuotaSnapshot{Fraction5H: 0.94, UpdatedAt: time.Now()}
		},
	}

	var sessionSeq atomic.Int32
	h := startProxyHarness(t, "work", "work", cat, func(b *fakeBackend, ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *RPCError, error) {
		if method == "session/new" {
			n := sessionSeq.Add(1)
			model := "gemini-4-neon"
			if n == 2 {
				model = "claude-sonnet-4-6"
			}
			sid := fmt.Sprintf("sess-%d", n)
			raw, _ := json.Marshal(map[string]any{
				"sessionId": sid,
				"configOptions": []ConfigOption{
					{ID: "model", Name: "Model", Category: "model", Type: "select", CurrentValue: model},
				},
			})
			return raw, nil, nil
		}
		return b.defaultHandle(method, params)
	})

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	h.waitForID(t, "1")

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": "/repo"}})
	r2 := h.waitForID(t, "2")
	var s1 struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(r2.Result, &s1)

	h.waitFor(t, "initial s1 update", func(m *RPCMessage) bool {
		return m.Method == "session/update" && strings.Contains(string(m.Params), `"sessionId":"`+s1.SessionID+`"`) && strings.Contains(string(m.Params), "personal · 94%")
	})
	h.proxy.bgWg.Wait()

	// Failed "work" attempt must use short retry cooldown (not full 45s lockout).
	h.proxy.mu.Lock()
	workLast := h.proxy.lastRefreshAt["work"]
	h.proxy.mu.Unlock()
	if age := time.Since(workLast); age < quotaRefreshCooldown-quotaErrorRetryCooldown-2*time.Second {
		t.Errorf("expected failed profile to get short retry backdated timestamp, got age=%v", age)
	}

	// Simulate short retry window elapsed and unified disk cache updated for gemini-4-neon too,
	// then open s2 on claude-sonnet-4-6. Its refresh must broadcast updates to both s2 and s1.
	cat.mu.Lock()
	cat.fastQuotas["gemini-4-neon"]["work"] = &QuotaSnapshot{Fraction5H: 0.77, UpdatedAt: time.Now().Add(time.Second)}
	cat.mu.Unlock()
	h.proxy.mu.Lock()
	h.proxy.lastRefreshAt["work"] = time.Now().Add(-quotaRefreshCooldown - time.Second)
	h.proxy.mu.Unlock()

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 3, "method": "session/new", "params": map[string]any{"cwd": "/repo"}})
	r3 := h.waitForID(t, "3")
	var s2 struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(r3.Result, &s2)

	// Both s1 (gemini-4-neon: 77%) and s2 (claude-sonnet-4-6: 41%) must receive config_option_update.
	var sawS1, sawS2 bool
	deadline := time.After(3 * time.Second)
	for !(sawS1 && sawS2) {
		select {
		case m, ok := <-h.messages:
			if !ok {
				t.Fatalf("stream closed waiting for broadcast updates")
			}
			if m.Method == "session/update" {
				ps := string(m.Params)
				if strings.Contains(ps, `"sessionId":"`+s1.SessionID+`"`) && strings.Contains(ps, "work · 77%") {
					sawS1 = true
				}
				if strings.Contains(ps, `"sessionId":"`+s2.SessionID+`"`) && strings.Contains(ps, "work · 41%") {
					sawS2 = true
				}
			}
		case <-deadline:
			t.Fatalf("timeout waiting for broadcast updates (sawS1=%v, sawS2=%v)", sawS1, sawS2)
		}
	}
	h.proxy.bgWg.Wait()
}

func TestProxy_ModelChangeWithinCooldownUpdatesQuotaFromFastCache(t *testing.T) {
	cat := &fakeCatalog{
		profiles:   []string{"work", "personal"},
		autoTarget: "work",
		fastQuotas: map[string]map[string]*QuotaSnapshot{
			"gemini-4-neon": {
				"work":     {Fraction5H: 0.85},
				"personal": {Fraction5H: 0.90},
			},
			"claude-sonnet-4-6": {
				"work":     {Fraction5H: 0.42},
				"personal": {Fraction5H: 0.61},
			},
		},
		freshQuotas: map[string]map[string]*QuotaSnapshot{
			"gemini-4-neon": {
				"work":     {Fraction5H: 0.85},
				"personal": {Fraction5H: 0.90},
			},
		},
	}

	h := startProxyHarness(t, "work", "work", cat, nil)
	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	h.waitForID(t, "1")
	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": "/repo"}})
	r2 := h.waitForID(t, "2")
	var s2 struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(r2.Result, &s2)

	h.waitFor(t, "initial refresh", func(m *RPCMessage) bool {
		return m.Method == "session/update" && strings.Contains(string(m.Params), "work · 85%")
	})
	h.proxy.bgWg.Wait()

	refreshBefore := cat.refreshCnt.Load()

	// Switch session model to claude-sonnet-4-6 directly in state and run refreshSessionQuotas within cooldown.
	h.proxy.mu.Lock()
	h.proxy.sessions[s2.SessionID].activeModel = "claude-sonnet-4-6"
	h.proxy.mu.Unlock()

	h.proxy.refreshSessionQuotas(context.Background(), s2.SessionID, false)

	upd := h.waitFor(t, "model change fast-cache update", func(m *RPCMessage) bool {
		return m.Method == "session/update" && strings.Contains(string(m.Params), "work · 42%") && strings.Contains(string(m.Params), "personal · 61%")
	})
	if upd == nil {
		t.Fatalf("expected config_option_update with claude-sonnet-4-6 fast cache")
	}
	if got := cat.refreshCnt.Load(); got != refreshBefore {
		t.Errorf("expected no network RefreshQuota during cooldown, before=%d after=%d", refreshBefore, got)
	}
}

func TestProxy_LockProfileHidesSelectorRejectsSwitchesAndScopesSessions(t *testing.T) {
	cat := &fakeCatalog{
		profiles:   []string{"quaywin", "khoinguyen"},
		autoTarget: "khoinguyen",
		sessionHome: map[string]string{
			"other-sid": "khoinguyen",
		},
		diskSessions: []SessionListItem{
			{SessionID: "q-1", Cwd: "/repo", Title: "Quaywin thread", UpdatedAt: "2026-12-13T10:00:00Z", Profile: "quaywin"},
			{SessionID: "k-1", Cwd: "/repo", Title: "Khoinguyen thread", UpdatedAt: "2026-12-13T11:00:00Z", Profile: "khoinguyen"},
		},
	}

	h := startProxyHarnessWithConfig(t, Config{
		InitialSelection: "quaywin",
		InitialResolved:  "quaywin",
		LockProfile:      true,
		Catalog:          cat,
	}, nil)

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	h.waitForID(t, "1")

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": "/repo"}})
	r2 := h.waitForID(t, "2")
	if r2.Error != nil {
		t.Fatalf("session/new failed: %+v", r2.Error)
	}

	var newRes struct {
		SessionID     string         `json:"sessionId"`
		ConfigOptions []ConfigOption `json:"configOptions"`
	}
	if err := json.Unmarshal(r2.Result, &newRes); err != nil {
		t.Fatalf("unmarshal session/new failed: %v", err)
	}

	var sawThought, sawAutoApprove bool
	for _, opt := range newRes.ConfigOptions {
		switch opt.ID {
		case ProfileConfigOptionID, QuotaFallbackConfigOptionID:
			t.Fatalf("locked proxy must not expose %q in configOptions", opt.ID)
		case "thought_level":
			sawThought = true
			if opt.Category != "thought_level" {
				t.Errorf("locked proxy must not demote thought_level category, got %q", opt.Category)
			}
		case AutoApproveConfigOptionID:
			sawAutoApprove = true
		}
	}
	if !sawThought || !sawAutoApprove {
		t.Fatalf("expected thought_level (%v) and agys_auto_approve (%v) preserved", sawThought, sawAutoApprove)
	}

	// Switching profile or quota fallback must be rejected cleanly.
	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 3, "method": "session/set_config_option", "params": map[string]any{
		"sessionId": newRes.SessionID,
		"configId":  ProfileConfigOptionID,
		"value":     "khoinguyen",
	}})
	r3 := h.waitForID(t, "3")
	if r3.Error == nil || !strings.Contains(r3.Error.Message, "locked") {
		t.Fatalf("expected locked error for agys_profile switch, got %+v", r3)
	}

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 4, "method": "session/set_config_option", "params": map[string]any{
		"sessionId": newRes.SessionID,
		"configId":  QuotaFallbackConfigOptionID,
		"value":     "on",
	}})
	r4 := h.waitForID(t, "4")
	if r4.Error == nil || !strings.Contains(r4.Error.Message, "locked") {
		t.Fatalf("expected locked error for agys_quota_fallback switch, got %+v", r4)
	}

	// session/list must only return quaywin threads without [quaywin] prefix.
	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 5, "method": "session/list", "params": map[string]any{"cwd": "/repo"}})
	r5 := h.waitForID(t, "5")
	var listRes struct {
		Sessions []SessionListItem `json:"sessions"`
	}
	if err := json.Unmarshal(r5.Result, &listRes); err != nil {
		t.Fatalf("unmarshal session/list failed: %v", err)
	}
	if len(listRes.Sessions) != 1 || listRes.Sessions[0].SessionID != "q-1" || listRes.Sessions[0].Title != "Quaywin thread" {
		t.Fatalf("expected only quaywin session q-1 without prefix, got %+v", listRes.Sessions)
	}

	// session/load for an ID belonging to khoinguyen must stay on locked quaywin.
	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 6, "method": "session/load", "params": map[string]any{"sessionId": "other-sid", "cwd": "/repo"}})
	r6 := h.waitForID(t, "6")
	if r6.Error != nil {
		t.Fatalf("session/load failed: %+v", r6.Error)
	}

	h.backendsMu.Lock()
	khoiCount := len(h.backends["khoinguyen"])
	quayCount := len(h.backends["quaywin"])
	h.backendsMu.Unlock()
	if khoiCount != 0 || quayCount != 1 {
		t.Fatalf("expected only quaywin backend spawned (quaywin=%d, khoinguyen=%d)", quayCount, khoiCount)
	}
	if got := cat.refreshCnt.Load(); got != 0 {
		t.Errorf("expected zero quota refreshes in locked mode, got %d", got)
	}
}

func TestProxy_IdleHibernationAndSeamlessResume(t *testing.T) {
	cat := &fakeCatalog{
		profiles:   []string{"quaywin"},
		autoTarget: "quaywin",
	}

	var resumes []string
	var mu sync.Mutex
	h := startProxyHarnessWithConfig(t, Config{
		InitialSelection: "quaywin",
		InitialResolved:  "quaywin",
		LockProfile:      true,
		IdleTimeout:      45 * time.Millisecond,
		Catalog:          cat,
	}, func(b *fakeBackend, ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *RPCError, error) {
		switch method {
		case "session/resume":
			var req struct {
				SessionID string `json:"sessionId"`
			}
			_ = json.Unmarshal(params, &req)
			mu.Lock()
			resumes = append(resumes, req.SessionID)
			mu.Unlock()
			raw, _ := json.Marshal(map[string]any{
				"sessionId": req.SessionID,
				"configOptions": []ConfigOption{
					{ID: "model", Category: "model", Type: "select", CurrentValue: "gemini-4-neon"},
					{ID: "thought_level", Category: "thought_level", Type: "select", CurrentValue: "high"},
					{ID: "mode", Category: "mode", Type: "select", CurrentValue: "auto"},
				},
			})
			return raw, nil, nil
		default:
			return b.defaultHandle(method, params)
		}
	})

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	h.waitForID(t, "1")

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": "/repo"}})
	r2 := h.waitForID(t, "2")
	var s2 struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(r2.Result, &s2)

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 3, "method": "session/prompt", "params": map[string]any{"sessionId": s2.SessionID, "prompt": []any{}}})
	r3 := h.waitForID(t, "3")
	if r3.Error != nil {
		t.Fatalf("first prompt failed: %+v", r3.Error)
	}

	waitClosed := func(idx int) *fakeBackend {
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			h.backendsMu.Lock()
			var b *fakeBackend
			if len(h.backends["quaywin"]) > idx {
				b = h.backends["quaywin"][idx]
			}
			h.backendsMu.Unlock()
			if b != nil && b.isClosed() {
				return b
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for backend[%d] to hibernate and close", idx)
		return nil
	}

	b0 := waitClosed(0)
	if b0.callCount("session/close") != 1 {
		t.Errorf("expected session/close called before hibernation, got %d", b0.callCount("session/close"))
	}

	snap := h.proxy.getSessionSnapshot(s2.SessionID)
	if snap == nil || !snap.hibernated || snap.backendSessionID != "" {
		t.Fatalf("expected hibernated session state, got %+v", snap)
	}

	// Changing model while hibernated must wake backend #2 via session/resume and apply set_config_option.
	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 4, "method": "session/set_config_option", "params": map[string]any{
		"sessionId": s2.SessionID,
		"configId":  "model",
		"value":     "claude-sonnet-4-6",
	}})
	r4 := h.waitForID(t, "4")
	if r4.Error != nil {
		t.Fatalf("set_config_option while hibernated failed: %+v", r4.Error)
	}

	// Let backend #2 hibernate too, then send a prompt; backend #3 must resume and sync claude-sonnet-4-6.
	_ = waitClosed(1)

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 5, "method": "session/prompt", "params": map[string]any{"sessionId": s2.SessionID, "prompt": []any{}}})
	r5 := h.waitForID(t, "5")
	if r5.Error != nil {
		t.Fatalf("prompt after second hibernation failed: %+v", r5.Error)
	}

	// Drain buffered notifications briefly and verify no crash-restart notice was emitted.
	drainDeadline := time.After(50 * time.Millisecond)
drainLoop:
	for {
		select {
		case m, ok := <-h.messages:
			if !ok {
				break drainLoop
			}
			if m.Method == "session/update" && strings.Contains(string(m.Params), "restarted") {
				t.Fatalf("hibernation wake-up must not emit crash restart notice: %s", string(m.Params))
			}
		case <-drainDeadline:
			break drainLoop
		}
	}

	mu.Lock()
	resumeCount := len(resumes)
	mu.Unlock()
	if resumeCount < 2 {
		t.Errorf("expected at least 2 session/resume calls across two hibernations, got %d (%v)", resumeCount, resumes)
	}

	h.backendsMu.Lock()
	b2 := h.backends["quaywin"][2]
	h.backendsMu.Unlock()
	if b2.callCount("session/set_config_option") == 0 {
		t.Errorf("expected activeModel claude-sonnet-4-6 synced on wake")
	}
}

func TestProxy_IdleHibernationSkipsInFlightPromptAndPrunesEmptyDraft(t *testing.T) {
	cat := &fakeCatalog{
		profiles:   []string{"quaywin"},
		autoTarget: "quaywin",
	}

	promptGate := make(chan struct{})
	h := startProxyHarnessWithConfig(t, Config{
		InitialSelection: "quaywin",
		InitialResolved:  "quaywin",
		LockProfile:      true,
		IdleTimeout:      30 * time.Millisecond,
		Catalog:          cat,
	}, func(b *fakeBackend, ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *RPCError, error) {
		if method == "session/prompt" {
			<-promptGate
			return json.RawMessage(`{"stopReason":"end_turn"}`), nil, nil
		}
		return b.defaultHandle(method, params)
	})

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	h.waitForID(t, "1")

	// 1. Empty draft (!hasHistory) should hibernate and prune without crashing, then close cleanly without spawning.
	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": "/repo"}})
	r2 := h.waitForID(t, "2")
	var sEmpty struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(r2.Result, &sEmpty)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		h.backendsMu.Lock()
		closed := len(h.backends["quaywin"]) > 0 && h.backends["quaywin"][0].isClosed()
		h.backendsMu.Unlock()
		if closed {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cat.mu.Lock()
	deleted := append([]deleteCall(nil), cat.deletedCalls...)
	cat.mu.Unlock()
	if len(deleted) != 1 {
		t.Fatalf("expected empty draft pruned on hibernate, deleted=%v", deleted)
	}

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 3, "method": "session/close", "params": map[string]any{"sessionId": sEmpty.SessionID}})
	r3 := h.waitForID(t, "3")
	if r3.Error != nil {
		t.Fatalf("session/close on hibernated session failed: %+v", r3.Error)
	}
	h.backendsMu.Lock()
	if len(h.backends["quaywin"]) != 1 {
		h.backendsMu.Unlock()
		t.Fatalf("session/close on hibernated session must not spawn a new backend, got %d", len(h.backends["quaywin"]))
	}
	h.backendsMu.Unlock()

	// 2. Active session with in-flight prompt must NOT be hibernated while prompt is running.
	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 4, "method": "session/new", "params": map[string]any{"cwd": "/repo"}})
	r4 := h.waitForID(t, "4")
	var sBusy struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(r4.Result, &sBusy)

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 5, "method": "session/prompt", "params": map[string]any{"sessionId": sBusy.SessionID, "prompt": []any{}}})
	time.Sleep(90 * time.Millisecond) // > 3x IdleTimeout

	h.backendsMu.Lock()
	bBusy := h.backends["quaywin"][1]
	h.backendsMu.Unlock()
	if bBusy.isClosed() {
		close(promptGate)
		t.Fatalf("active backend with in-flight prompt must not hibernate")
	}

	close(promptGate)
	r5 := h.waitForID(t, "5")
	if r5.Error != nil {
		t.Fatalf("in-flight prompt failed: %+v", r5.Error)
	}
}

func TestProxy_MultiSessionCrashRecoveryPreservesRefCountAndResumesSiblings(t *testing.T) {
	cat := &fakeCatalog{
		profiles:   []string{"work"},
		autoTarget: "work",
	}

	var resumes []string
	var mu sync.Mutex
	h := startProxyHarness(t, "work", "work", cat, func(b *fakeBackend, ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *RPCError, error) {
		if method == "session/resume" {
			var req struct {
				SessionID string `json:"sessionId"`
			}
			_ = json.Unmarshal(params, &req)
			mu.Lock()
			resumes = append(resumes, req.SessionID)
			mu.Unlock()
			raw, _ := json.Marshal(map[string]any{"sessionId": req.SessionID, "configOptions": []ConfigOption{}})
			return raw, nil, nil
		}
		return b.defaultHandle(method, params)
	})

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	h.waitForID(t, "1")

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": "/repo"}})
	r2 := h.waitForID(t, "2")
	var s1 struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(r2.Result, &s1)

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 3, "method": "session/new", "params": map[string]any{"cwd": "/repo"}})
	r3 := h.waitForID(t, "3")
	var s2 struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(r3.Result, &s2)

	// Crash backend #1 shared by s1 and s2.
	h.backendsMu.Lock()
	b0 := h.backends["work"][0]
	h.backendsMu.Unlock()
	_ = b0.Close()

	// Prompt s1 -> spawns backend #2 and resumes s1.
	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 4, "method": "session/prompt", "params": map[string]any{"sessionId": s1.SessionID, "prompt": []any{}}})
	if r4 := h.waitForID(t, "4"); r4.Error != nil {
		t.Fatalf("s1 prompt recovery failed: %+v", r4.Error)
	}

	// Prompt s2 -> MUST resume s2 on backend #2 and increment refCount to 2.
	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 5, "method": "session/prompt", "params": map[string]any{"sessionId": s2.SessionID, "prompt": []any{}}})
	if r5 := h.waitForID(t, "5"); r5.Error != nil {
		t.Fatalf("s2 prompt recovery failed: %+v", r5.Error)
	}

	// Closing s2 must leave backend #2 alive (refCount=1) for s1.
	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 6, "method": "session/close", "params": map[string]any{"sessionId": s2.SessionID}})
	if r6 := h.waitForID(t, "6"); r6.Error != nil {
		t.Fatalf("s2 close failed: %+v", r6.Error)
	}

	h.backendsMu.Lock()
	b1 := h.backends["work"][1]
	backendCnt := len(h.backends["work"])
	h.backendsMu.Unlock()
	if backendCnt != 2 || b1.isClosed() {
		t.Fatalf("expected backend #2 alive after closing s2 (backendCnt=%d, closed=%v)", backendCnt, b1.isClosed())
	}

	// s1 can still prompt on backend #2.
	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 7, "method": "session/prompt", "params": map[string]any{"sessionId": s1.SessionID, "prompt": []any{}}})
	if r7 := h.waitForID(t, "7"); r7.Error != nil {
		t.Fatalf("s1 prompt after s2 close failed: %+v", r7.Error)
	}

	mu.Lock()
	resumeCnt := len(resumes)
	mu.Unlock()
	if resumeCnt != 2 {
		t.Errorf("expected both s1 and s2 resumed onto backend #2 (got %d resumes: %v)", resumeCnt, resumes)
	}
}

func TestProxy_ConcurrentWakeAndCloseOnHibernatedSession(t *testing.T) {
	cat := &fakeCatalog{
		profiles:   []string{"quaywin"},
		autoTarget: "quaywin",
	}

	resumeGate := make(chan struct{})
	var resumeStarted atomic.Bool
	h := startProxyHarnessWithConfig(t, Config{
		InitialSelection: "quaywin",
		InitialResolved:  "quaywin",
		LockProfile:      true,
		IdleTimeout:      35 * time.Millisecond,
		Catalog:          cat,
	}, func(b *fakeBackend, ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *RPCError, error) {
		switch method {
		case "session/resume":
			if resumeStarted.CompareAndSwap(false, true) {
				<-resumeGate
			}
			var req struct {
				SessionID string `json:"sessionId"`
			}
			_ = json.Unmarshal(params, &req)
			raw, _ := json.Marshal(map[string]any{
				"sessionId": req.SessionID,
				"configOptions": []ConfigOption{
					{ID: "model", Category: "model", Type: "select", CurrentValue: "gemini-4-neon"},
					{ID: "thought_level", Category: "thought_level", Type: "select", CurrentValue: "high"},
					{ID: "mode", Category: "mode", Type: "select", CurrentValue: "default"},
				},
			})
			return raw, nil, nil
		case "session/fork":
			raw, _ := json.Marshal(map[string]any{
				"sessionId":     "quaywin-fork-1",
				"configOptions": []ConfigOption{},
			})
			return raw, nil, nil
		default:
			return b.defaultHandle(method, params)
		}
	})

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	h.waitForID(t, "1")
	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": "/repo"}})
	r2 := h.waitForID(t, "2")
	var s1 struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(r2.Result, &s1)

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 3, "method": "session/prompt", "params": map[string]any{"sessionId": s1.SessionID, "prompt": []any{}}})
	h.waitForID(t, "3")

	// Wait for backend #1 to hibernate.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		h.backendsMu.Lock()
		closed := len(h.backends["quaywin"]) > 0 && h.backends["quaywin"][0].isClosed()
		h.backendsMu.Unlock()
		if closed {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Trigger concurrent prompt + set_config_option while session is hibernated and blocked in resume.
	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 4, "method": "session/prompt", "params": map[string]any{"sessionId": s1.SessionID, "prompt": []any{}}})
	for !resumeStarted.Load() {
		time.Sleep(5 * time.Millisecond)
	}
	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 5, "method": "session/set_config_option", "params": map[string]any{
		"sessionId": s1.SessionID,
		"configId":  "model",
		"value":     "claude-sonnet-4-6",
	}})
	time.Sleep(20 * time.Millisecond)
	close(resumeGate)

	if r4 := h.waitForID(t, "4"); r4.Error != nil {
		t.Fatalf("concurrent wake prompt failed: %+v", r4.Error)
	}
	if r5 := h.waitForID(t, "5"); r5.Error != nil {
		t.Fatalf("concurrent wake set_config_option failed: %+v", r5.Error)
	}

	h.backendsMu.Lock()
	spawnCount := len(h.backends["quaywin"])
	h.backendsMu.Unlock()
	if spawnCount != 2 {
		t.Fatalf("expected exactly 1 woken backend spawned for concurrent calls, got %d", spawnCount)
	}

	// Wait for backend #2 to hibernate, then verify session/load wakes backend #3 preserving activeModel.
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		h.backendsMu.Lock()
		closed := h.backends["quaywin"][1].isClosed()
		h.backendsMu.Unlock()
		if closed {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Verify session/load and session/fork also wake hibernated session cleanly preserving activeModel.
	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 6, "method": "session/load", "params": map[string]any{"sessionId": s1.SessionID, "cwd": "/repo"}})
	if r6 := h.waitForID(t, "6"); r6.Error != nil {
		t.Fatalf("session/load on hibernated session failed: %+v", r6.Error)
	}
	snap := h.proxy.getSessionSnapshot(s1.SessionID)
	if snap == nil || snap.activeModel != "claude-sonnet-4-6" || snap.hibernated {
		t.Fatalf("expected activeModel preserved and hibernated=false after session/load, got %+v", snap)
	}

	// Wait for backend #3 to hibernate, then test session/fork waking it.
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		h.backendsMu.Lock()
		closed := len(h.backends["quaywin"]) >= 3 && h.backends["quaywin"][2].isClosed()
		h.backendsMu.Unlock()
		if closed {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 7, "method": "session/fork", "params": map[string]any{"sessionId": s1.SessionID, "cwd": "/repo"}})
	if r7 := h.waitForID(t, "7"); r7.Error != nil {
		t.Fatalf("session/fork on hibernated session failed: %+v", r7.Error)
	}
}

func TestProxy_CloseRacingWithWakeReleasesBackendCleanly(t *testing.T) {
	cat := &fakeCatalog{
		profiles:   []string{"quaywin"},
		autoTarget: "quaywin",
	}

	resumeGate := make(chan struct{})
	var resumeStarted atomic.Bool
	h := startProxyHarnessWithConfig(t, Config{
		InitialSelection: "quaywin",
		InitialResolved:  "quaywin",
		LockProfile:      true,
		IdleTimeout:      30 * time.Millisecond,
		Catalog:          cat,
	}, func(b *fakeBackend, ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *RPCError, error) {
		if method == "session/resume" {
			resumeStarted.Store(true)
			<-resumeGate
			var req struct {
				SessionID string `json:"sessionId"`
			}
			_ = json.Unmarshal(params, &req)
			raw, _ := json.Marshal(map[string]any{"sessionId": req.SessionID, "configOptions": []ConfigOption{}})
			return raw, nil, nil
		}
		return b.defaultHandle(method, params)
	})

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	h.waitForID(t, "1")
	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": "/repo"}})
	r2 := h.waitForID(t, "2")
	var s1 struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(r2.Result, &s1)

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 3, "method": "session/prompt", "params": map[string]any{"sessionId": s1.SessionID, "prompt": []any{}}})
	h.waitForID(t, "3")

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		h.backendsMu.Lock()
		closed := len(h.backends["quaywin"]) > 0 && h.backends["quaywin"][0].isClosed()
		h.backendsMu.Unlock()
		if closed {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 4, "method": "session/prompt", "params": map[string]any{"sessionId": s1.SessionID, "prompt": []any{}}})
	for !resumeStarted.Load() {
		time.Sleep(5 * time.Millisecond)
	}
	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 5, "method": "session/close", "params": map[string]any{"sessionId": s1.SessionID}})
	time.Sleep(20 * time.Millisecond)
	close(resumeGate)

	_ = h.waitForID(t, "4")
	r5 := h.waitForID(t, "5")
	if r5.Error != nil {
		t.Fatalf("session/close after wake failed: %+v", r5.Error)
	}

	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		h.backendsMu.Lock()
		closed := len(h.backends["quaywin"]) >= 2 && h.backends["quaywin"][1].isClosed()
		h.backendsMu.Unlock()
		if closed {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	h.backendsMu.Lock()
	b1 := h.backends["quaywin"][1]
	h.backendsMu.Unlock()
	if !b1.isClosed() {
		t.Fatalf("expected woken backend #2 closed after session/close completed")
	}
}

func TestProxy_LockProfileWarmInitCacheSpawnsZeroBackends(t *testing.T) {
	cat := &fakeCatalog{
		profiles: []string{"quaywin"},
		diskSessions: []SessionListItem{
			{SessionID: "q-1", Cwd: "/repo", Title: "Saved", Profile: "quaywin"},
		},
	}
	cache := NewDiskInitResultCacheAt(filepath.Join(t.TempDir(), "acp_init_cache.json"))
	initKey := buildInitCacheKey(nil, json.RawMessage(`{"protocolVersion":1}`))
	if initKey == "" {
		t.Skip("agy binary not available for buildInitCacheKey")
	}
	cache.Save(initKey, json.RawMessage(`{"protocolVersion":1,"agentInfo":{"name":"cached-acp","version":"1.0"}}`))

	h := startProxyHarnessWithConfig(t, Config{
		InitialSelection: "quaywin",
		InitialResolved:  "quaywin",
		LockProfile:      true,
		Catalog:          cat,
		InitCache:        cache,
	}, nil)

	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	h.waitForID(t, "1")
	h.send(t, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/list", "params": map[string]any{"cwd": "/repo"}})
	r2 := h.waitForID(t, "2")
	if r2.Error != nil {
		t.Fatalf("session/list failed: %+v", r2.Error)
	}

	h.backendsMu.Lock()
	cnt := len(h.backends["quaywin"])
	h.backendsMu.Unlock()
	if cnt != 0 {
		t.Fatalf("expected 0 backends spawned for initialize + session/list on warm cache, got %d", cnt)
	}
}

func TestDefaultProfileCatalog_ListProfileSessionsAndValidation(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	dirA, err := profile.Create("alpha")
	if err != nil {
		t.Fatalf("Create(alpha) failed: %v", err)
	}
	dirB, err := profile.Create("beta")
	if err != nil {
		t.Fatalf("Create(beta) failed: %v", err)
	}

	// Seed one valid conversation DB in each profile.
	for _, item := range []struct {
		dir, sid string
	}{
		{dirA, "conv-alpha-1"},
		{dirB, "conv-beta-1"},
	} {
		convDir := filepath.Join(item.dir, ".gemini", "antigravity-cli", "conversations")
		if err := os.MkdirAll(convDir, 0700); err != nil {
			t.Fatalf("MkdirAll failed: %v", err)
		}
		if err := os.WriteFile(filepath.Join(convDir, item.sid+".db"), []byte("sqlite"), 0600); err != nil {
			t.Fatalf("WriteFile failed: %v", err)
		}
	}

	cat := DefaultProfileCatalog{}
	if got := cat.FindProfileForSession("../etc"); got != "" {
		t.Errorf("expected path traversal FindProfileForSession to return empty, got %q", got)
	}
	if got := cat.FindProfileForSession("conv-alpha-1"); got != "alpha" {
		t.Errorf("expected conv-alpha-1 owned by alpha, got %q", got)
	}

	items, err := cat.ListProfileSessions(context.Background(), "alpha", "", 50)
	if err != nil {
		t.Fatalf("ListProfileSessions failed: %v", err)
	}
	for _, it := range items {
		if it.Profile != "alpha" {
			t.Errorf("expected only alpha sessions, got %+v", it)
		}
	}
}
