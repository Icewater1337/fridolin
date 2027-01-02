package nodes

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/Icewater1337/fridolin/internal/nodeproto"
)

// Timing of the node port.
const (
	// handshakeTimeout bounds hello, challenge and auth together.
	handshakeTimeout = 15 * time.Second
	// idleTimeout closes a connection that sent nothing this long; agents
	// send a heartbeat every HeartbeatEvery.
	idleTimeout = 90 * time.Second
	// HeartbeatEvery is how often an agent reports.
	HeartbeatEvery = 20 * time.Second
	// callTimeout bounds a call that is not exec, whose own timeout counts.
	callTimeout = 60 * time.Second
	// writeTimeout bounds one message sent, unless Options say otherwise.
	writeTimeout = 15 * time.Second
)

// Options configure a Service.
type Options struct {
	// Dir is the nodes folder (config.Layout.Nodes()).
	Dir string
	Now func() time.Time
	// Logf logs; nil logs with the standard logger.
	Logf func(format string, args ...any)
	// OnEvent hears the news nodes report (nodeproto.TypeEvent), in the
	// order each node sent it; nil drops it. It must not block for long:
	// the node's connection waits for it.
	OnEvent func(nodeID string, ev nodeproto.Event)
	// OnDeclare hears that a node's declaration changed while it was
	// connected, after the registry recorded it; nil for nothing.
	OnDeclare func(n *Node)
	// OnConnect hears that a node connected, after it was welcomed, and
	// OnApprove that the owner approved what a node offers; nil for
	// nothing. Each runs on its own goroutine.
	OnConnect func(n *Node)
	OnApprove func(n *Node)
	// OnTailscaleOn hears that an approved node, which connected, had
	// switched its machine's Tailscale back on to reach the core
	// (nodeproto.TailscaleOn); nil for nothing. It runs on its own
	// goroutine.
	OnTailscaleOn func(n *Node, t nodeproto.TailscaleOn)
	// OnJoin hears that a device it did not know joined with a join code
	// and waits for approval, once, after the registry recorded it; nil
	// for nothing. It must not block for long.
	OnJoin func(n *Node)
	// Version is the core's own version, which nodes are updated to, and
	// BinariesDir the folder with its builds for each platform
	// (BinariesManifest); "" for none (update.go).
	Version     string
	BinariesDir string
	// Busy says why node id should not be updated now (a FrIDE task, a
	// backup running on it), "" when it may be; nil for never busy.
	Busy func(id string) string
	// Hold says why no node may be updated now (a lockdown), "" when they
	// may; nil for never.
	Hold func() string
	// BoxImages names the images of the core's version pinned by digest,
	// for updating a node in a box (update.go); nil when the core does not
	// know where its images are published (a local build).
	BoxImages func(ctx context.Context, version string) (node, fride string, err error)
	// OnMove hears a core move that ended (coremove.go); MovePoll is how
	// often the core asks the hosts of a move how it goes (5s when zero).
	OnMove   func(MoveRecord)
	MovePoll time.Duration
	// WriteTimeout bounds one message sent to a node, with its wait for
	// those before it (15s when zero); a node it is too long for loses
	// its connection.
	WriteTimeout time.Duration
	// OnMoveStopping hears a move just before the source is told to stop
	// the core, so the owner hears it while the core still runs; Site is
	// the site as the core runs it, for a move's report (coremove.go).
	// Either may be nil.
	OnMoveStopping func(MoveRecord)
	Site           func() *MoveSite
	// StaysBehind says what of the core a move does not take, for its
	// report; nil for nothing.
	StaysBehind func() []string
	// MovePolicy names what the node policy (#760) has against moving
	// the core to the node with this id and name: folders that would go
	// along and may not live there. Each blocks the move; nil for none.
	MovePolicy func(id, name string) []string
}

// Service is the node port and the registry behind it.
type Service struct {
	reg       *Registry
	logf      func(string, ...any)
	onEvent   func(string, nodeproto.Event)
	onDeclare func(*Node)
	onJoin    func(*Node)

	// Updates (update.go).
	dir, version, binDir string
	busy                 func(string) string
	hold                 func() string
	boxImages            func(context.Context, string) (string, string, error)
	keyMu                sync.Mutex
	key                  ed25519.PrivateKey
	// joins limits the node binaries sent to joining machines
	// (join_binary.go).
	joins joinLimiter

	// ctx ends with Stop, and with it every connection.
	ctx    context.Context
	cancel context.CancelFunc

	mu       sync.Mutex
	sessions map[string]*session
	srv      *http.Server
	addr     string
	closed   bool
	wg       sync.WaitGroup
	nextID   atomic.Uint64
	// updating are the nodes an update runs on, reports the failures
	// they reported meanwhile.
	updating map[string]bool
	reports  map[string]nodeproto.UpdateReport
	// sandboxBin is when the core last began to send a node the linux
	// fridolin for its sandboxes (sandbox_bin.go).
	sandboxBin map[string]time.Time

	// Core moves (coremove.go): the records followed in this process,
	// the move that runs ("" for none).
	moveMu        sync.Mutex
	moves         map[string]*MoveRecord
	moveActive    string
	onMove        func(MoveRecord)
	onStopping    func(MoveRecord)
	site          func() *MoveSite
	staysBehind   func() []string
	movePolicy    func(id, name string) []string
	movePollEvery time.Duration
	patience      time.Duration // Options.WriteTimeout
	// progs are the lists of programs sent to nodes (programs.go).
	progs     programsState
	onConnect func(*Node)
	onApprove func(*Node)
	onTSOn    func(*Node, nodeproto.TailscaleOn)

	// handshook and registered, when set, run in accept right after the
	// handshake and right after the connection is registered, pushing in
	// pushState before it tells the node. Tests stop there to change the
	// node, or call it, meanwhile.
	handshook, registered, pushing func(id string)
}

// New opens the registry in opts.Dir.
func New(opts Options) (*Service, error) {
	reg, err := OpenRegistry(opts.Dir, opts.Now)
	if err != nil {
		return nil, err
	}
	logf := opts.Logf
	if logf == nil {
		logf = log.Printf
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{
		reg: reg, logf: logf, onEvent: opts.OnEvent, onDeclare: opts.OnDeclare, onJoin: opts.OnJoin, ctx: ctx, cancel: cancel, sessions: map[string]*session{},
		dir: opts.Dir, version: opts.Version, binDir: opts.BinariesDir, busy: opts.Busy, hold: opts.Hold, boxImages: opts.BoxImages,
		updating: map[string]bool{}, reports: map[string]nodeproto.UpdateReport{}, sandboxBin: map[string]time.Time{}, onConnect: opts.OnConnect, onApprove: opts.OnApprove, onTSOn: opts.OnTailscaleOn,
		moves: map[string]*MoveRecord{}, onMove: opts.OnMove, onStopping: opts.OnMoveStopping, site: opts.Site, staysBehind: opts.StaysBehind, movePolicy: opts.MovePolicy, movePollEvery: opts.MovePoll, patience: cmp.Or(opts.WriteTimeout, writeTimeout),
	}
	s.resumeMoves()
	return s, nil
}

// Version is the core's version, which nodes are updated to.
func (s *Service) Version() string { return s.version }

// Registry is the service's registry.
func (s *Service) Registry() *Registry { return s.reg }

// Serve accepts node connections on ln until Stop; a tsnet listener works
// as well as a TCP one. It returns at once; the connections run in the
// background.
func (s *Service) Serve(ln net.Listener) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		_ = ln.Close()
		return errors.New("the node port is stopped")
	}
	if s.srv != nil {
		_ = ln.Close()
		return errors.New("the node port is already open")
	}
	s.endInterruptedLocked()
	// The node port serves the nodes' WebSocket, and a machine that holds
	// a join code the fridolin it installs (join_binary.go); none of the
	// dashboard's routes.
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == nodeproto.Path:
			s.accept(w, r)
		case strings.HasPrefix(r.URL.Path, joinPrefix):
			s.serveJoin(w, r)
		default:
			http.NotFound(w, r)
		}
	})
	s.srv = &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	s.addr = ln.Addr().String()
	srv := s.srv
	s.wg.Go(func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.logf("nodes: the node port %s stopped: %v", ln.Addr(), err)
		}
	})
	s.noteVersion()
	s.wg.Go(s.autoLoop)
	s.logf("nodes: listening for node agents on %s", s.addr)
	return nil
}

// Addr is the address the port listens on, "" before Serve.
func (s *Service) Addr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.addr
}

// Stop closes the port and every connection, telling each agent the core
// shuts down.
func (s *Service) Stop() {
	s.mu.Lock()
	s.closed = true
	srv := s.srv
	sessions := make([]*session, 0, len(s.sessions))
	for _, ss := range s.sessions {
		sessions = append(sessions, ss)
	}
	s.mu.Unlock()
	if srv != nil {
		_ = srv.Close()
	}
	for _, ss := range sessions {
		ss.close(nodeproto.CloseShutdown, "the core is stopping")
	}
	s.cancel()
	s.wg.Wait()
}

// Online reports whether node id is connected.
func (s *Service) Online(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.sessions[id]
	return ok
}

// session is one authenticated node connection.
type session struct {
	id   string
	conn *websocket.Conn
	ctx  context.Context
	stop context.CancelFunc
	// patience is Options.WriteTimeout.
	patience time.Duration

	mu      sync.Mutex
	pending map[string]chan nodeproto.Response
	gone    bool

	// told is the state the node was told last, in its welcome or since,
	// as JSON. stateMu orders telling it (Service.tell).
	stateMu sync.Mutex
	told    []byte
	// tailscaleOn is what the hello said about the node switching its
	// machine's Tailscale on, nil for nothing.
	tailscaleOn *nodeproto.TailscaleOn
}

func (ss *session) send(typ, id string, body any) error {
	data, err := nodeproto.Encode(typ, id, body)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ss.ctx, ss.patience)
	defer cancel()
	return ss.conn.Write(ctx, websocket.MessageText, data)
}

// close tells the agent why and closes the socket at once: a revoked
// node is off the port the moment it is revoked.
func (ss *session) close(reason, message string) {
	_ = ss.send(nodeproto.TypeClose, "", nodeproto.Close{Reason: reason, Message: message})
	_ = ss.conn.Close(websocket.StatusPolicyViolation, reason)
	_ = ss.conn.CloseNow()
	ss.stop()
}

func (ss *session) fail() {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	ss.gone = true
	for id, ch := range ss.pending {
		e := nodeproto.Errorf(nodeproto.CodeUnavailable, "the node disconnected")
		e.Cause = errDisconnected
		ch <- nodeproto.Response{Error: e}
		delete(ss.pending, id)
	}
}

func (s *Service) accept(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{nodeproto.Subprotocol}})
	if err != nil {
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = conn.Close(websocket.StatusGoingAway, nodeproto.CloseShutdown)
		return
	}
	s.wg.Add(1)
	s.mu.Unlock()
	defer s.wg.Done()
	defer conn.CloseNow()
	if conn.Subprotocol() != nodeproto.Subprotocol {
		_ = conn.Close(websocket.StatusPolicyViolation, "subprotocol "+nodeproto.Subprotocol+" required")
		return
	}
	conn.SetReadLimit(nodeproto.MaxPreAuthBytes)
	ctx, cancel := context.WithCancel(s.ctx)
	defer cancel()
	ss := &session{conn: conn, ctx: ctx, stop: cancel, patience: s.patience, pending: map[string]chan nodeproto.Response{}}
	node, err := s.handshake(ss, r.RemoteAddr)
	if err != nil {
		return
	}
	s.updateArrived(node)
	ss.id = node.ID
	conn.SetReadLimit(nodeproto.MaxMessageBytes)
	if s.handshook != nil {
		s.handshook(node.ID)
	}

	// The welcome goes first, before the connection is live: the agent
	// takes nothing else during its handshake, so no state or call may
	// reach it before.
	s.logf("nodes: %s (%s, %s) connected from %s, device %s, commands %s", node.Name, node.ID, node.OS, r.RemoteAddr, node.Device, node.Commands())
	welcome := s.stateOf(node)
	ss.told, _ = json.Marshal(welcome)
	if err := ss.send(nodeproto.TypeWelcome, "", welcome); err != nil {
		return
	}
	s.mu.Lock()
	old := s.sessions[node.ID]
	s.sessions[node.ID] = ss
	s.mu.Unlock()
	if old != nil {
		old.close(nodeproto.CloseReplaced, "a newer connection of this node replaced this one")
	}
	if s.registered != nil {
		s.registered(node.ID)
	}
	defer func() {
		s.mu.Lock()
		if s.sessions[node.ID] == ss {
			delete(s.sessions, node.ID)
		}
		s.mu.Unlock()
		ss.fail()
		if err := s.reg.Flush(node.ID); err != nil {
			s.logf("nodes: recording when %s was last heard from: %v", node.ID, err)
		}
	}()
	// A change since the handshake read the node did not reach this
	// connection, which was not live yet (#324). A revocation closes it
	// now, anything else is told now. A change from here on finds it.
	if cur, err := s.reg.Get(node.ID); err == nil {
		if cur.Device == nodeproto.DeviceRevoked {
			ss.close(nodeproto.CloseRevoked, "this node was revoked")
			return
		}
		node = cur
	}
	if err := s.tell(ss, nil, true); err != nil {
		s.logf("nodes: telling %s its new state: %v", node.ID, err)
		return
	}
	// A node that runs an older version than the core, with auto updates
	// on, is updated now: after the core itself was updated, every node
	// connects again.
	s.wg.Go(func() { s.maybeAuto(node.ID) })
	if s.onConnect != nil {
		s.wg.Go(func() { s.onConnect(clone(node)) })
	}
	if t := ss.tailscaleOn; t != nil {
		s.logf("nodes: %s (%s) switched its machine's Tailscale back on at %s; the core was out of its reach since %s", node.Name, node.ID, t.On.Format(time.RFC3339), t.Down.Format(time.RFC3339))
		if s.onTSOn != nil && node.Device == nodeproto.DeviceApproved {
			s.wg.Go(func() { s.onTSOn(clone(node), *t) })
		}
	}
	s.readLoop(ss)
	s.logf("nodes: %s (%s) disconnected", node.Name, node.ID)
}

// handshake reads hello, checks the device key with a challenge and
// records the node. It closes the connection with a reason when the node
// may not connect.
func (s *Service) handshake(ss *session, remote string) (*Node, error) {
	ctx, cancel := context.WithTimeout(ss.ctx, handshakeTimeout)
	defer cancel()
	env, err := readEnvelope(ctx, ss.conn)
	if err != nil || env.Type != nodeproto.TypeHello {
		ss.close(nodeproto.CloseProtocol, "the first message must be a hello")
		return nil, errors.New("no hello")
	}
	hello, err := nodeproto.DecodeBody[nodeproto.Hello](env)
	if err == nil {
		err = hello.Check()
	}
	if err != nil {
		ss.close(nodeproto.CloseProtocol, err.Error())
		return nil, err
	}
	nonce := make([]byte, nodeproto.NonceSize)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	if err := ss.send(nodeproto.TypeChallenge, "", nodeproto.Challenge{Nonce: nonce}); err != nil {
		return nil, err
	}
	env, err = readEnvelope(ctx, ss.conn)
	if err != nil || env.Type != nodeproto.TypeAuth {
		ss.close(nodeproto.CloseProtocol, "the answer to a challenge must be an auth")
		return nil, errors.New("no auth")
	}
	auth, err := nodeproto.DecodeBody[nodeproto.Auth](env)
	if err != nil || !nodeproto.Verify(hello.PublicKey, hello.DeviceID, nonce, auth.Signature) {
		s.logf("nodes: refused %s from %s: its signature does not verify", hello.DeviceID, remote)
		ss.close(nodeproto.CloseBadAuth, "the signature does not verify")
		return nil, errors.New("bad signature")
	}
	node, joined, err := s.reg.hello(hello, remote)
	switch {
	case errors.Is(err, ErrRevoked):
		s.logf("nodes: refused %s (%s) from %s: it is revoked", hello.Name, hello.DeviceID, remote)
		ss.close(nodeproto.CloseRevoked, "this node was revoked; join again with a new code")
		return nil, err
	case errors.Is(err, ErrBadJoinCode):
		s.logf("nodes: refused %s (%s) from %s: an unknown device without a valid join code", hello.Name, hello.DeviceID, remote)
		ss.close(nodeproto.CloseUnknownDevice, "this core does not know this device, and the join code is unknown, used or expired: send !join to the bridge in your WhatsApp chat, or run fridolin nodes join-code on the core")
		return nil, err
	case err != nil:
		s.logf("nodes: refused %s from %s: %v", hello.DeviceID, remote, err)
		ss.close(nodeproto.CloseProtocol, "the core could not record this node")
		return nil, err
	}
	ss.tailscaleOn = hello.TailscaleOn
	if joined {
		s.logf("nodes: %s (%s) joined; approve it with: fridolin nodes approve %s", node.Name, node.ID, node.ID)
		if s.onJoin != nil {
			s.onJoin(clone(node))
		}
	}
	return node, nil
}

func readEnvelope(ctx context.Context, conn *websocket.Conn) (nodeproto.Envelope, error) {
	typ, data, err := conn.Read(ctx)
	if err != nil {
		return nodeproto.Envelope{}, err
	}
	if typ != websocket.MessageText {
		return nodeproto.Envelope{}, errors.New("a binary message")
	}
	return nodeproto.Decode(data)
}

func (s *Service) readLoop(ss *session) {
	for {
		ctx, cancel := context.WithTimeout(ss.ctx, idleTimeout)
		env, err := readEnvelope(ctx, ss.conn)
		cancel()
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				ss.close(nodeproto.CloseIdle, "nothing heard for "+idleTimeout.String())
			} else if !errors.Is(err, context.Canceled) && websocket.CloseStatus(err) == -1 && ss.ctx.Err() == nil {
				ss.close(nodeproto.CloseProtocol, err.Error())
			}
			return
		}
		switch env.Type {
		case nodeproto.TypeHeartbeat:
			hb, err := nodeproto.DecodeBody[nodeproto.Heartbeat](env)
			if err != nil {
				ss.close(nodeproto.CloseProtocol, err.Error())
				return
			}
			if err := s.reg.Seen(ss.id, hb.Stats, false); err != nil {
				s.logf("nodes: recording a heartbeat of %s: %v", ss.id, err)
			}
		case nodeproto.TypeResponse:
			resp, err := nodeproto.DecodeBody[nodeproto.Response](env)
			if err != nil {
				resp = nodeproto.Response{Error: nodeproto.Errorf(nodeproto.CodeFailed, "unreadable response: %v", err)}
			}
			ss.mu.Lock()
			ch := ss.pending[env.ID]
			delete(ss.pending, env.ID)
			ss.mu.Unlock()
			if ch != nil {
				ch <- resp
			}
		case nodeproto.TypeDeclare:
			d, err := nodeproto.DecodeBody[nodeproto.Declare](env)
			if err == nil {
				err = d.Capabilities.Check()
			}
			if err != nil {
				ss.close(nodeproto.CloseProtocol, err.Error())
				return
			}
			prev, _ := s.reg.Get(ss.id)
			n, err := s.reg.Declare(ss.id, d.Capabilities)
			if err != nil {
				s.logf("nodes: recording what %s offers now: %v", ss.id, err)
				continue
			}
			if offersChanged(prev, n) {
				s.logf("nodes: %s (%s) offers now: %s; commands %s", n.Name, n.ID, n.Declared.Summary(), n.Commands())
			}
			s.pushState(n)
			if s.onDeclare != nil {
				s.onDeclare(n)
			}
		case nodeproto.TypeEvent:
			ev, err := nodeproto.DecodeBody[nodeproto.Event](env)
			if err != nil {
				ss.close(nodeproto.CloseProtocol, err.Error())
				return
			}
			// Only news a node may serve counts: FrIDE's needs fride
			// approved, so a pending node has nothing to report.
			if n, err := s.reg.Get(ss.id); err != nil || !n.Effective().Allows(eventMethod(ev.Kind)) {
				s.logf("nodes: dropped a %q event of %s, which may not serve it", ev.Kind, ss.id)
				continue
			}
			if ev.Kind == nodeproto.EventUpdate {
				s.onUpdateReport(ss.id, ev)
				continue
			}
			if s.onEvent != nil {
				s.onEvent(ss.id, ev)
			}
		case nodeproto.TypeClose:
			return
		default:
			ss.close(nodeproto.CloseProtocol, "unexpected "+env.Type)
			return
		}
	}
}

// eventMethod is the method whose approval lets a node report events of
// kind: FrIDE's news needs fride approved. Other kinds need what nothing
// grants. An update's report needs update approved, a session's news
// agent.
func eventMethod(kind string) string {
	switch kind {
	case nodeproto.EventFride:
		return nodeproto.MethodFrideStatus
	case nodeproto.EventFrideIdentities:
		return nodeproto.MethodFrideIdentities
	case nodeproto.EventUpdate:
		return nodeproto.MethodUpdateApply
	case nodeproto.EventAgent:
		return nodeproto.MethodAgentStatus
	}
	return ""
}

// pushState sends the node its state after an approval changed it.
func (s *Service) pushState(n *Node) {
	if s.pushing != nil {
		s.pushing(n.ID)
	}
	s.mu.Lock()
	ss := s.sessions[n.ID]
	if ss != nil && n.Device == nodeproto.DeviceRevoked {
		// Off the port before Revoke returns: no call reaches it after.
		delete(s.sessions, n.ID)
	}
	s.mu.Unlock()
	if ss == nil {
		// A connection that is not live yet hears it once it is (accept).
		return
	}
	if n.Device == nodeproto.DeviceRevoked {
		ss.close(nodeproto.CloseRevoked, "this node was revoked")
		return
	}
	if err := s.tell(ss, n, false); err != nil {
		s.logf("nodes: telling %s its new state: %v", n.ID, err)
	}
}

// tell sends ss's node what it may do as the registry has it now, or as
// n has it when the registry cannot say. With onlyNews it sends nothing
// when that is what the node was told last. It reads the registry as it
// sends, one at a time per connection: of two changes told at once, the
// node keeps the later one.
func (s *Service) tell(ss *session, n *Node, onlyNews bool) error {
	ss.stateMu.Lock()
	defer ss.stateMu.Unlock()
	cur, err := s.reg.Get(ss.id)
	if err != nil {
		if n == nil {
			return nil
		}
		cur = n
	}
	if cur.Device == nodeproto.DeviceRevoked {
		// Its revocation closes the connection (pushState, accept).
		return nil
	}
	st := s.stateOf(cur)
	data, err := json.Marshal(st)
	if err != nil {
		return err
	}
	if onlyNews && bytes.Equal(data, ss.told) {
		return nil
	}
	if err := ss.send(nodeproto.TypeState, "", st); err != nil {
		return err
	}
	ss.told = data
	return nil
}

// ApproveDevice approves node id's device and tells it.
func (s *Service) ApproveDevice(id string) (*Node, error) {
	n, err := s.reg.ApproveDevice(id)
	if err == nil {
		s.logf("nodes: approved the device %s (%s)", n.Name, n.ID)
		s.pushState(n)
	}
	return n, err
}

// ApproveCommands approves what node id declares and tells it.
func (s *Service) ApproveCommands(id string) (*Node, error) {
	n, err := s.reg.ApproveCommands(id)
	if err == nil {
		s.logf("nodes: approved what %s (%s) offers: %s", n.Name, n.ID, n.Approved.Summary())
		s.pushState(n)
		if s.onApprove != nil {
			s.wg.Go(func() { s.onApprove(clone(n)) })
		}
	}
	return n, err
}

// Revoke revokes node id and closes its connection at once.
//
// A core host that is connected forgets what moves brought it first
// (#187 §5, #266): once revoked, the core can no longer ask it to.
func (s *Service) Revoke(id string) (*Node, error) {
	n, _, err := s.RevokeForget(id)
	return n, err
}

// RevokeForget revokes node id like Revoke, and says what its forgetting
// what moves brought it did: nil for a node that is no core host, or one
// the owner never confirmed that held nothing (every node is a core
// host, and one that never took the core has nothing to forget, unless
// a pin let secrets go to it: it is asked while it is online).
func (s *Service) RevokeForget(id string) (*Node, *CoreForget, error) {
	var forgot *CoreForget
	if cur, err := s.reg.Get(id); err == nil && cur.Device == nodeproto.DeviceApproved && cur.Effective().CoreHost != nil && (cur.CoreHostConfirmed() || s.Online(id)) {
		ctx, cancel := context.WithTimeout(s.ctx, slowCalls[nodeproto.MethodCoreSecretsForget])
		f := s.ForgetCoreSecrets(ctx, id)
		cancel()
		if cur.CoreHostConfirmed() || len(f.Forgotten)+len(f.Files)+len(f.Data) > 0 || f.DataKept != "" {
			forgot = &f
		}
	}
	n, err := s.reg.Revoke(id)
	if err == nil {
		s.logf("nodes: revoked %s (%s)", n.Name, n.ID)
		s.pushState(n)
	}
	return n, forgot, err
}

// FridePending reports whether n offers fride its approval does not
// cover yet.
func FridePending(n *Node) bool {
	return n.Declared.Fride != nil && n.Approved.Fride == nil && n.Device != nodeproto.DeviceRevoked
}

// SetTags replaces node id's tags.
func (s *Service) SetTags(id string, tags []string) (*Node, error) { return s.reg.SetTags(id, tags) }

// NewJoinCode makes a join code.
func (s *Service) NewJoinCode() (string, time.Time, error) { return s.reg.NewJoinCode() }

// NewJoinCodeFrom makes a join code origin asked for (Registry.NewJoinCodeFrom).
func (s *Service) NewJoinCodeFrom(origin string) (string, time.Time, error) {
	return s.reg.NewJoinCodeFrom(origin)
}

// ErrCall is a call the core refuses before sending it.
var ErrCall = errors.New("refused")

// errNotSent marks a CodeUnavailable from Call whose request never left the
// core, so the node cannot have acted on it.
var errNotSent = errors.New("not sent")

// errDisconnected marks a CodeUnavailable from Call whose node went away
// after the request was sent: the node may have acted on it.
var errDisconnected = errors.New("disconnected before it answered")

func notSent(format string, args ...any) *nodeproto.Error {
	e := nodeproto.Errorf(nodeproto.CodeUnavailable, format, args...)
	e.Cause = errNotSent
	return e
}

// ApproveGitHost lets node id hold the git server's repositories, or no
// longer, and tells it.
func (s *Service) ApproveGitHost(id string, on bool) (*Node, error) {
	n, err := s.reg.ApproveGitHost(id, on)
	if err == nil {
		s.pushState(n)
	}
	return n, err
}

// Call calls method on node id with params and decodes the result into
// out (nil to drop it). The approvals are checked here before anything is
// sent, and again on the node. A failure on the node is a
// *nodeproto.Error.
func (s *Service) Call(ctx context.Context, id, method string, params, out any) error {
	return s.call(ctx, id, method, 0, params, out)
}

// call is Call for one that may take at least that long.
func (s *Service) call(ctx context.Context, id, method string, atLeast time.Duration, params, out any) error {
	n, err := s.reg.Get(id)
	if err != nil {
		return err
	}
	if n.Device != nodeproto.DeviceApproved {
		return nodeproto.Errorf(nodeproto.CodeDenied, "node %s: the device is %s", id, n.Device)
	}
	eff := n.Effective()
	if !eff.Allows(method) {
		return nodeproto.Errorf(nodeproto.CodeDenied, "node %s: %s is not approved", id, method)
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
	timeout := callTimeout
	if t, ok := slowCalls[method]; ok {
		timeout = t
	}
	timeout = max(timeout, atLeast)
	if method == nodeproto.MethodExec {
		var p nodeproto.ExecParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nodeproto.Errorf(nodeproto.CodeBadRequest, "%v", err)
		}
		switch {
		case p.Full && !eff.FullExec(nodeproto.MethodExec):
			return nodeproto.Errorf(nodeproto.CodeDenied, "node %s: full access is not approved", id)
		case !p.Full:
			if err := eff.PermitsExec(p.Argv); err != nil {
				return nodeproto.Errorf(nodeproto.CodeDenied, "node %s: %v", id, err)
			}
		}
		timeout = time.Duration(eff.Exec.Timeout())*time.Second + 15*time.Second
	}
	s.mu.Lock()
	ss := s.sessions[id]
	s.mu.Unlock()
	if ss == nil {
		return notSent("node %s is not connected", id)
	}
	// The node hears the state that allows the call before the call: the
	// change the core just recorded may not have been told it yet, and
	// the node checks the call against what it was told.
	if err := s.tell(ss, nil, true); err != nil {
		return notSent("telling node %s its state: %v", id, err)
	}
	reqID := strconv.FormatUint(s.nextID.Add(1), 10)
	ch := make(chan nodeproto.Response, 1)
	ss.mu.Lock()
	if ss.gone {
		ss.mu.Unlock()
		return notSent("node %s disconnected", id)
	}
	ss.pending[reqID] = ch
	ss.mu.Unlock()
	defer func() {
		ss.mu.Lock()
		delete(ss.pending, reqID)
		ss.mu.Unlock()
	}()
	if err := ss.send(nodeproto.TypeRequest, reqID, nodeproto.Request{Method: method, Params: raw}); err != nil {
		return nodeproto.Errorf(nodeproto.CodeUnavailable, "sending to node %s: %v", id, err)
	}
	return awaitAnswer(ctx, ch, id, method, timeout, out)
}

// awaitAnswer waits for the node's answer to a call, up to timeout. A
// caller that stops waiting first, as a run does when the core stops, is
// told so, not that the node took too long: a brain that read "did not
// answer within 15m" after 13 seconds told its owner the node hung.
func awaitAnswer(ctx context.Context, ch <-chan nodeproto.Response, id, method string, timeout time.Duration, out any) error {
	start := time.Now()
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	select {
	case <-ctx.Done():
		after := time.Since(start).Round(time.Second)
		switch err := parent.Err(); {
		case errors.Is(err, context.DeadlineExceeded):
			return nodeproto.Errorf(nodeproto.CodeTimeout, "node %s did not answer %s within the caller's %v", id, method, after)
		case err != nil:
			return nodeproto.Errorf(nodeproto.CodeUnavailable, "the call of %s on node %s was cancelled after %v, before the node answered (the core may be restarting); a command it ran may have stopped with it", method, id, after)
		}
		return nodeproto.Errorf(nodeproto.CodeTimeout, "node %s did not answer %s within %v", id, method, timeout)
	case resp := <-ch:
		if resp.Error != nil {
			return resp.Error
		}
		if out == nil {
			return nil
		}
		if err := json.Unmarshal(resp.Result, out); err != nil {
			return nodeproto.Errorf(nodeproto.CodeFailed, "node %s answered %s with %v", id, method, err)
		}
		return nil
	}
}

// Exec runs argv on node id.
func (s *Service) Exec(ctx context.Context, id string, p nodeproto.ExecParams) (nodeproto.ExecResult, error) {
	var out nodeproto.ExecResult
	return out, s.Call(ctx, id, nodeproto.MethodExec, p, &out)
}

// List lists a folder on node id.
func (s *Service) List(ctx context.Context, id, path string) (nodeproto.FSListResult, error) {
	var out nodeproto.FSListResult
	return out, s.Call(ctx, id, nodeproto.MethodFSList, nodeproto.PathParams{Path: path}, &out)
}

// ReadFile reads a file on node id.
func (s *Service) ReadFile(ctx context.Context, id string, p nodeproto.FSReadParams) (nodeproto.FSReadResult, error) {
	var out nodeproto.FSReadResult
	return out, s.Call(ctx, id, nodeproto.MethodFSRead, p, &out)
}

// WriteFile writes a file on node id.
func (s *Service) WriteFile(ctx context.Context, id string, p nodeproto.FSWriteParams) (nodeproto.FSWriteResult, error) {
	var out nodeproto.FSWriteResult
	return out, s.Call(ctx, id, nodeproto.MethodFSWrite, p, &out)
}

// HostInfo asks node id about its host.
func (s *Service) HostInfo(ctx context.Context, id string) (nodeproto.HostInfo, error) {
	var out nodeproto.HostInfo
	return out, s.Call(ctx, id, nodeproto.MethodHostInfo, struct{}{}, &out)
}

// Notify shows a notification on node id.
func (s *Service) Notify(ctx context.Context, id string, p nodeproto.NotifyParams) (nodeproto.NotifyResult, error) {
	var out nodeproto.NotifyResult
	return out, s.Call(ctx, id, nodeproto.MethodNotify, p, &out)
}

// View is a node as the dashboard, the CLI and !fleet show it.
type View struct {
	*Node
	Commands  string                 `json:"commands"`
	Effective nodeproto.Capabilities `json:"effective"`
	Online    bool                   `json:"online"`
	// UpdateTo is the core's version when the node runs an older one and
	// the core can update it; UpdateNote says why it cannot.
	UpdateTo   string `json:"update_to,omitempty"`
	UpdateNote string `json:"update_note,omitempty"`
	// CoreHost is set for a node that offers core-host (CoreHostView).
	CoreHost *CoreHostView `json:"core_host,omitempty"`
	// Allows says what approving what it offers lets it do, one plain
	// sentence each (nodeproto.Capabilities.Plain), as the owner's
	// WhatsApp alert says it.
	Allows []string `json:"allows"`
	// FrideApproval is what approving fride means, set while the node
	// offers fride that waits for approval.
	FrideApproval string `json:"fride_approval,omitempty"`
	// Programs is how the core's last list of programs for the node went
	// (programs.go); nil when none was sent since the core started.
	Programs *ProgramsStatus `json:"programs,omitempty"`
}

// Views lists every node with whether it is connected.
func (s *Service) Views() ([]View, error) {
	list, err := s.reg.List()
	out := make([]View, 0, len(list))
	for _, n := range list {
		v := View{Node: n, Commands: n.Commands(), Effective: n.Effective(), Online: s.Online(n.ID)}
		v.UpdateTo, v.UpdateNote = s.UpdateTarget(n)
		v.CoreHost = coreHostView(n)
		v.Allows = append([]string{}, n.Declared.Plain()...)
		if FridePending(n) {
			v.FrideApproval = nodeproto.FrideApproval
		}
		if st, ok := s.Programs(n.ID); ok {
			v.Programs = &st
		}
		out = append(out, v)
	}
	return out, err
}

// ListenAndServe binds addr with listen (net.Listen when nil) and serves
// it.
func (s *Service) ListenAndServe(addr string, listen func(network, addr string) (net.Listener, error)) error {
	if listen == nil {
		listen = net.Listen
	}
	ln, err := listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listening for nodes on %s: %w", addr, err)
	}
	return s.Serve(ln)
}

// offersChanged reports whether a declaration says something new about
// what the node offers: a fride_host node declares again whenever its
// free memory or an instance changes, which is no news for the log.
func offersChanged(prev, n *Node) bool {
	return prev == nil || prev.Declared.Summary() != n.Declared.Summary() || prev.Commands() != n.Commands()
}
