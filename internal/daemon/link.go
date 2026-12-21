package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/niparis/agent-net/internal/linkkeepalive"
	"github.com/niparis/agent-net/internal/protocol"
)

// link is one WebSocket connection to the gateway.
type link struct {
	ws     *websocket.Conn
	dead   chan struct{}
	health *linkkeepalive.Monitor

	mu      sync.Mutex
	nextID  int
	pending map[string]chan protocol.Header

	// readErr is why the read loop ended. It is set before dead is closed.
	readErr error
}

// closeCause says why the link ended, for the log: the 2026-11-12 20:32 drop
// left only "link closed", so nobody could tell a keepalive timeout from a
// close by the gateway.
func (l *link) closeCause() string { return l.closeErr().Error() }

// closeErr is closeCause as an error, which keeps the gateway's close status.
func (l *link) closeErr() error { return l.health.Cause("gateway", l.readErr) }

func newLink(ws *websocket.Conn, health *linkkeepalive.Monitor) *link {
	return &link{ws: ws, health: health, dead: make(chan struct{}), pending: map[string]chan protocol.Header{}}
}

func (l *link) write(ctx context.Context, b []byte) error {
	return l.health.Write(ctx, l.ws, b)
}

func (l *link) call(ctx context.Context, typ string, params any) (json.RawMessage, error) {
	via := viaFrom(ctx)
	l.mu.Lock()
	l.nextID++
	id := strconv.Itoa(l.nextID)
	ch := make(chan protocol.Header, 1)
	l.pending[id] = ch
	l.mu.Unlock()
	defer func() {
		l.mu.Lock()
		delete(l.pending, id)
		l.mu.Unlock()
	}()
	frame, err := protocol.EncodeRequestVia(typ, id, via, params)
	if err != nil {
		return nil, err
	}
	if err := l.write(ctx, frame); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errNotConnected
	}
	select {
	case h := <-ch:
		if !h.OK {
			if h.Retry {
				return nil, retryableRemote{RemoteError(h.Error)}
			}
			return nil, RemoteError(h.Error)
		}
		return h.Data, nil
	case <-l.dead:
		return nil, errNotConnected
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(callWait(ctx)):
		return nil, errGatewayTimeout
	}
}

func (l *link) readLoop(ctx context.Context, d *Daemon) {
	defer close(l.dead)
	firstSettings := true
	for {
		_, raw, err := l.health.Read(ctx, l.ws)
		if err != nil {
			l.readErr = err
			return
		}
		var h protocol.Header
		if json.Unmarshal(raw, &h) != nil {
			continue
		}
		switch h.Type {
		case "result":
			l.mu.Lock()
			ch := l.pending[h.ID]
			l.mu.Unlock()
			if ch != nil {
				ch <- h
			}
		case protocol.FrameTopicChanged:
			var event protocol.TopicEvent
			if json.Unmarshal(raw, &event) == nil {
				d.topics.publish(l, event)
			}
		case "node.token":
			var p struct {
				Token string `json:"token"`
			}
			if json.Unmarshal(raw, &p) != nil || p.Token == "" {
				continue
			}
			dir := d.cfg.NodeConfigDir
			if dir == "" {
				dir = ConfigDir()
			}
			err := saveRotatedToken(dir, d.cfg.NodeID, d.nodeToken(), p.Token)
			if err == nil {
				d.mu.Lock()
				d.cfg.Token = p.Token
				d.mu.Unlock()
			}
			if res, e := protocol.EncodeResult(h.ID, map[string]bool{"saved": err == nil}, err); e == nil {
				l.write(ctx, res)
			}
		case "node.upgrade":
			var p protocol.NodeUpgrade
			if json.Unmarshal(raw, &p) != nil {
				continue
			}
			go d.onUpgrade(ctx, l, h.ID, p.Version, p.Force)
		case "msg.deliver":
			var p protocol.MsgDeliver
			if json.Unmarshal(raw, &p) != nil {
				continue
			}
			// "accepted for delivery"; the outcome follows as delivery.update.
			if res, err := protocol.EncodeResult(h.ID, map[string]bool{"accepted": true}, nil); err == nil {
				l.write(ctx, res)
			}
			if len(p.Message.Files) > 0 {
				// Delivered only when every file is in (decision 0054).
				d.receiveFiles(p.Message)
				continue
			}
			d.enqueue(p.Message.To, func() { d.onDeliver(ctx, p.Message) })
		case protocol.FrameUrgentHeld:
			var p protocol.UrgentHeld
			if json.Unmarshal(raw, &p) == nil {
				d.onUrgentHeld(p.SessionID)
			}
		case protocol.FrameNodeModels:
			d.wg.Add(1)
			go func() {
				defer d.wg.Done()
				d.onModelsFrame(ctx, l, h, raw)
			}()
		case "node.name":
			var p protocol.NodeName
			if json.Unmarshal(raw, &p) == nil && p.Hostname != "" {
				d.shownHost.Store(p.Hostname)
			}
		case "node.owner_ui.request", "node.machine_log", "node.machine_usage", "node.machine_processes", "node.usage_top", "node.session_text", "node.session_enter", "node.message_body":
			d.wg.Add(1)
			go func() {
				defer d.wg.Done()
				d.onOperatorFrame(ctx, l, h.Type, h.ID, raw)
			}()
		case "worker.brief_repo", "worker.launch", "worker.kill", "worker.validate_stop", "worker.resume", "worker.task", "worker.continue", "worker.continue_judge", "cto.worker_capabilities", protocol.FrameModelTest:
			d.wg.Add(1)
			go func() {
				defer d.wg.Done()
				d.onWorkerFrame(ctx, l, h, raw)
			}()
		case protocol.FrameSessionWake:
			d.wg.Add(1)
			go func() {
				defer d.wg.Done()
				d.onSessionWakeFrame(ctx, l, h, raw)
			}()
		case protocol.FrameSessionOwnerStart, protocol.FrameSessionOwnerProposalStart, protocol.FrameSessionOwnerProposalClone, protocol.FrameSessionOwnerResume, protocol.FrameSessionOwnerStop, protocol.FrameSessionOwnerGet:
			d.wg.Add(1)
			go func() {
				defer d.wg.Done()
				d.onSessionOwnerFrame(ctx, l, h, raw)
			}()
		case protocol.FrameSessionOwnerMCPServers:
			d.wg.Add(1)
			go func() {
				defer d.wg.Done()
				d.onFolderMCPFrame(ctx, l, h, raw)
			}()
		case protocol.FrameSessionOwnerTrustFolder:
			d.wg.Add(1)
			go func() {
				defer d.wg.Done()
				d.onFolderTrustFrame(ctx, l, h, raw)
			}()
		case protocol.FrameSessionOwnerStopProcess:
			d.wg.Add(1)
			go func() {
				defer d.wg.Done()
				d.onProcessStopFrame(ctx, l, h, raw)
			}()
		case protocol.FramePermissionApply:
			d.wg.Add(1)
			go func() {
				defer d.wg.Done()
				d.onPermissionFrame(ctx, l, h, raw)
			}()
		case protocol.FrameProjectOwnerChange:
			d.wg.Add(1)
			go func() {
				defer d.wg.Done()
				d.onProjectOwnerFrame(ctx, l, h, raw)
			}()
		case "node.projects_layout":
			d.wg.Add(1)
			go func() {
				defer d.wg.Done()
				d.onProjectsLayout(ctx, l, h.ID)
			}()
		case protocol.FrameCharterChanged:
			// A charter value changed. The next turn of every session
			// reads the charter again (policy.go, graphread.go).
			d.charterEpoch.Add(1)
		case "settings.sync":
			// Later frames must see these settings, so they are taken here.
			// The store is not: while it waited, no result and no pong was read.
			store, err := d.useSettingsSnapshot(raw, firstSettings)
			// Settings feed the charter text, so cached policy is read again.
			d.charterEpoch.Add(1)
			if err != nil {
				d.Logf("settings sync: %v", err)
				continue
			}
			firstSettings = false
			d.wg.Add(1)
			go func() {
				defer d.wg.Done()
				if err := store(); err != nil {
					d.Logf("settings sync: %v", err)
				}
			}()
		case "mcp.sync":
			// Applied here, in frame order. A call the gateway sends after this
			// sync must find the servers it names, so it cannot run beside it.
			d.onMCPFrame(ctx, l, h, raw)
		case "mcp.probe", "mcp.invoke", "mcp.feature", "mcp.changed":
			d.wg.Add(1)
			go func() {
				defer d.wg.Done()
				d.onMCPFrame(ctx, l, h, raw)
			}()
		}
	}
}

// call sends a request over the current link.
func (d *Daemon) call(ctx context.Context, typ string, params any) (out json.RawMessage, callErr error) {
	defer func() {
		if callErr != nil || d.st == nil {
			return
		}
		var id string
		var ended int64
		if r, ok := params.(protocol.SessionRemove); ok && (typ == "session.remove" || typ == protocol.FrameSessionStopped) && !r.Reopen {
			id = r.SessionID
			ended = time.Now().UnixNano()
		} else if typ == "session.upsert" {
			var r struct {
				SessionID string `json:"session_id"`
			}
			if json.Unmarshal(out, &r) == nil {
				id = r.SessionID
			}
			if p, ok := params.(protocol.SessionUpsert); ok && p.Session.Status == "exited" {
				ended = time.Now().UnixNano()
			}
		}
		if id != "" && (ended != 0 || d.sessionMarkerLive(id)) {
			query := `UPDATE cleanup_sessions SET ended_at=? WHERE session_id=?`
			if ended != 0 {
				query += ` AND ended_at=0`
			}
			if _, err := d.st.db.Exec(query, ended, id); err != nil {
				d.Logf("process.session_record error=%q", err)
			}
		}
	}()

	if r, ok := params.(protocol.SessionRemove); ok && typ == "session.remove" {
		// The gateway forgets what it knew of this session. The next report
		// must go out even when it repeats the last one.
		d.invalidatePush(r.SessionID)
		defer d.invalidatePush(r.SessionID)
	}
	if fake := d.cfg.testGatewayCall; fake != nil {
		if res, handled, err := fake(ctx, typ, params); handled {
			return res, err
		}
	}
	if actor := ctoActor(ctx); actor != "" && (typ == "session.trust" || typ == "node.rename") {
		var err error
		if params, err = withCallActor(params, actor); err != nil {
			return nil, err
		}
	}
	// A public switch writes the owner's saved state, so a CTO change carries
	// its actor the same way. A read keeps none.
	if actor := ctoSettingsActor(ctx); actor != "" && appsPublicWrite(typ) {
		var err error
		if params, err = withCallActor(params, actor); err != nil {
			return nil, err
		}
	}

	d.mu.Lock()
	l := d.lk
	d.mu.Unlock()
	if l == nil {
		return nil, errNotConnected
	}
	return l.call(ctx, typ, params)
}

// appsPublicWrite names the public switch calls that write the owner's saved
// state. A status read is not one.
func appsPublicWrite(typ string) bool {
	switch typ {
	case "apps.public.on", "apps.public.off", "apps.public.url", "apps.public.restore":
		return true
	}
	return false
}

// withCallActor adds the daemon's attribution to a frame's arguments. params
// is a struct or raw JSON, and an empty body counts as an empty object.
func withCallActor(params any, actor string) (any, error) {
	fields := map[string]any{}
	if raw, ok := params.(json.RawMessage); ok {
		if len(bytes.TrimSpace(raw)) > 0 && string(bytes.TrimSpace(raw)) != "null" {
			if err := json.Unmarshal(raw, &fields); err != nil {
				return nil, err
			}
		}
	} else {
		raw, err := json.Marshal(params)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &fields); err != nil {
			return nil, err
		}
	}
	fields["by"] = actor
	return fields, nil
}

// A gateway that closes with "going away" is restarting and listens again in a
// few seconds. Waiting out the backoff would only make the outage longer, so for
// a while the daemon dials this often.
const (
	restartRedial    = 250 * time.Millisecond
	restartRedialFor = 20 * time.Second
)

func (d *Daemon) linkLoop(ctx context.Context) {
	delay := d.cfg.BackoffMin
	var restarting time.Time // dial quickly until then
	for ctx.Err() == nil {
		up, err := d.runLink(ctx)
		if ctx.Err() != nil {
			return
		}
		if up {
			delay, restarting = d.cfg.BackoffMin, time.Time{}
		}
		if websocket.CloseStatus(err) == websocket.StatusGoingAway {
			restarting = time.Now().Add(restartRedialFor)
		}
		quick := time.Now().Before(restarting)
		// The refused dials of a restart are expected, and its close has a line.
		if up || !quick {
			d.Logf("gateway link: %v", err)
		}
		var wait time.Duration
		if quick {
			wait = restartRedial + time.Duration(rand.Int63n(int64(restartRedial/5)))
		} else {
			wait = delay/2 + time.Duration(rand.Int63n(int64(delay/2)+1))
			delay = min(delay*2, d.cfg.BackoffMax)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// runLink connects, does the handshake and blocks until the link drops.
// up tells whether the handshake finished.
func (d *Daemon) runLink(ctx context.Context) (up bool, err error) {
	dctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	health := linkkeepalive.New()
	ws, response, err := websocket.Dial(dctx, d.cfg.GatewayURL+"/v1/node", &websocket.DialOptions{
		HTTPClient:     health.Client(d.client),
		HTTPHeader:     http.Header{"Authorization": {"Bearer " + d.nodeToken()}, "X-Agent-Net-Node-ID": {d.cfg.NodeID}},
		OnPingReceived: func(context.Context, []byte) bool { return health.PingReceived() },
		OnPongReceived: func(context.Context, []byte) { health.Received() },
	})
	cancel()
	if err != nil {
		if response != nil && response.Header.Get("Agent-Net-Removed") == "true" {
			return false, errors.New("this machine was removed from the network; run agent-net setup to join again")
		}
		return false, err
	}
	ws.SetReadLimit(protocol.LinkFrameLimit)
	d.mu.Lock()
	d.connecting = true
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		d.connecting = false
		d.mu.Unlock()
	}()
	l := newLink(ws, health)
	rctx, rcancel := context.WithCancel(ctx)
	health.Received()
	go health.Run(rctx, ws, d.cfg.KeepalivePingInterval, d.cfg.KeepaliveTimeout)
	go l.readLoop(rctx, d)
	// readLoop adds to d.wg when a frame comes in. runLink is counted in d.wg
	// (through linkLoop), so it must not return while readLoop still runs:
	// an Add after the count has reached zero races with Stop's Wait.
	defer func() {
		rcancel()
		ws.CloseNow()
		<-l.dead
	}()

	hctx, hcancel := context.WithTimeout(ctx, 20*time.Second)
	defer hcancel()
	inv, gen := d.inventory()
	var sleeps []protocol.NodeSleep
	if d.sleep != nil {
		// A wake often reconnects before the next ticker fires. Observe now so
		// the hello carries the span that explains the gap.
		d.sleep.addPending(d.sleep.observe(d.sleep.now(), d.sleep.mono()))
		sleeps = d.sleep.takePending()
	}
	hello, err := l.call(hctx, "hello", protocol.Hello{SessionAgents: true, GraphRefs: true, Version: d.helloVersion(), Hostname: d.cfg.Hostname, TimeZone: machineTimeZone(), Harnesses: inv, Launch: d.launchFlag(), TailscaleIP: d.fileConfig().TailscaleIP(), Health: d.machineHealth(), Sleeps: sleeps})
	if err != nil {
		if d.sleep != nil {
			d.sleep.restorePending(sleeps)
		}
		return false, err
	}
	// A sleep detected while this handshake ran arrived after the hello.
	d.flushSleepReports(hctx, l)
	var hr protocol.NodeName
	if json.Unmarshal(hello, &hr) == nil && hr.Hostname != "" {
		d.shownHost.Store(hr.Hostname)
	}
	snap := d.snapshot()
	if d.cfg.testAfterSyncSnapshot != nil {
		d.cfg.testAfterSyncSnapshot()
	}
	data, err := l.call(hctx, "session.sync", protocol.SessionSync{Sessions: snap})
	if err != nil {
		return false, err
	}
	var r struct {
		Sessions []struct {
			NativeID  string `json:"native_id"`
			Harness   string `json:"harness"`
			SessionID string `json:"session_id"`
		} `json:"sessions"`
		OfflineLeads []protocol.OfflineLead `json:"offline_leads"`
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return false, err
	}
	d.mu.Lock()
	// A session in the snapshot can end before the gateway answers. Its
	// remove found no link and was dropped, and the sync has just marked it
	// online. Nothing else would take it offline before the next reconnect.
	var left []sessionRemoval
	for _, s := range r.Sessions {
		k := key(s.Harness, s.NativeID)
		if ls := d.sessions[k]; ls != nil {
			ls.sessionID = s.SessionID
		} else if s.SessionID != "" {
			left = append(left, sessionRemoval{key: k, remove: protocol.SessionRemove{SessionID: s.SessionID}})
		}
	}
	d.lk = l
	d.signalLinkChangedLocked()
	d.linkEpoch++
	d.connecting = false
	// A new link may have missed mcp.changed pushes: the next catalog read
	// asks the gateway.
	d.catalog.invalidate()
	// A session that is new or changed after the snapshot was taken was not
	// pushed (there was no link yet), so push it now.
	sent := map[string]protocol.SessionInfo{}
	for _, in := range snap {
		sent[key(in.Harness, in.NativeID)] = in
	}
	var missing []*localSession
	for k, ls := range d.sessions {
		info := d.infoLocked(ls)
		if in, ok := sent[k]; ls.sessionID == "" || !ok || in != info {
			missing = append(missing, ls)
		}
	}
	d.mu.Unlock()
	d.Logf("connected to gateway")
	// Keep the topic versions current for the daemon's own caches, even when
	// no TUI is open. It is one call per link.
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		if err := d.topics.watch(rctx, l); err != nil && rctx.Err() == nil {
			d.Logf("topic watch: %v", err)
		}
	}()
	// Starts wait at the gateway for a machine with room, so it hears of this
	// one now and not at the next periodic report.
	d.reportUsage(rctx, l)
	for _, rm := range left {
		if d.sessionByID(rm.remove.SessionID) == nil {
			d.removeSession(rm.remove, rm.key)
		}
	}
	d.scheduleCTOPresence()
	if _, now := d.inventory(); now != gen {
		// Detection ended while the handshake ran, so hello did not carry it.
		d.publishHarnesses(rctx)
	}
	for _, ls := range missing {
		d.pushSession(ls)
	}
	// keepOutbox then sends what is queued
	// while this link stays up. It ends when rctx is cancelled (runLink does
	// that on return), and d.wg counts it, so Stop waits for it.
	stalled := d.flushOutbox(rctx)
	if d.flushClaudeReports(rctx) {
		stalled = true
	}
	d.wg.Add(1)
	go func() { defer d.wg.Done(); d.keepOutbox(rctx, stalled) }()
	d.flushWorkerAssessments(rctx)
	d.flushStartOutcomes(rctx)
	d.wg.Add(1)
	go func() { defer d.wg.Done(); d.refillOwnerWords(rctx) }()
	d.wg.Add(1)
	go func() { defer d.wg.Done(); d.reportLeadFolders(rctx, r.OfflineLeads) }()
	d.reportWorkerEnds(rctx)
	d.cleanupWorkers(rctx)
	go d.autoUpgrade(rctx) // not tracked: it may stop the daemon itself to restart

	select {
	case <-l.dead:
	case <-ctx.Done():
	}
	d.topics.disconnected(l)
	d.mu.Lock()
	if d.lk == l {
		d.lk = nil
		d.signalLinkChangedLocked()
	}
	d.mu.Unlock()
	if ctx.Err() != nil {
		return true, errors.New("link closed")
	}
	select {
	case <-l.dead:
		return true, fmt.Errorf("link closed: %w", l.closeErr())
	default:
		return true, errors.New("link closed")
	}
}
