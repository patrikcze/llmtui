package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
)

// Status is a server's runtime connection state.
type Status string

const (
	StatusDisabled    Status = "disabled"     // not enabled in config/session
	StatusConfigured  Status = "configured"   // enabled but not connected
	StatusConnecting  Status = "connecting"   // dial/handshake in flight
	StatusConnected   Status = "connected"    // handshake complete, tools listed
	StatusError       Status = "error"        // last connect/list attempt failed
	StatusNoTransport Status = "no_transport" // enabled, but no transport implemented
)

// Server is one registered MCP server: its config plus runtime state.
type Server struct {
	Config  ServerConfig
	Status  Status
	Tools   []Tool
	LastErr error

	client        Client
	connectCancel context.CancelFunc // set while Connect is dialing; guarded by Registry.mu
	connectGen    int                // bumped per connect attempt; a stale attempt must not touch state
}

func (r *Registry) serverLocked(name string) (*Server, bool) {
	if s, ok := r.servers[name]; ok {
		return s, true
	}
	for configured, s := range r.servers {
		if strings.EqualFold(configured, name) {
			return s, true
		}
	}
	return nil, false
}

// Registry tracks configured MCP servers and their state. It is safe for
// concurrent use. With a nil factory it is config-only (no connections).
type Registry struct {
	mu       sync.Mutex
	factory  ClientFactory
	servers  map[string]*Server
	order    []string
	closed   bool
	inflight sync.WaitGroup
}

type connectState struct {
	ctx        context.Context
	server     *Server
	generation int
	config     ServerConfig
	factory    ClientFactory
}

// NewRegistry builds a registry from server configs. Servers start
// Configured (if enabled) or Disabled; nothing connects until Connect is
// called. A nil factory marks every enabled server StatusNoTransport.
func NewRegistry(configs []ServerConfig, factory ClientFactory) *Registry {
	r := &Registry{factory: factory, servers: map[string]*Server{}}
	for _, c := range configs {
		s := &Server{Config: c, Status: StatusDisabled}
		if c.Enabled {
			s.Status = r.enabledStatus()
		}
		r.servers[c.Name] = s
		r.order = append(r.order, c.Name)
	}
	sort.Strings(r.order)
	return r
}

func (r *Registry) enabledStatus() Status {
	if r.factory == nil {
		return StatusNoTransport
	}
	return StatusConfigured
}

// List returns servers in name order.
func (r *Registry) List() []*Server {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]*Server, 0, len(r.order))
	for _, name := range r.order {
		out = append(out, cloneServer(r.servers[name]))
	}
	return out
}

// Get returns one server by name.
func (r *Registry) Get(name string) (*Server, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.serverLocked(name)
	if !ok {
		return nil, false
	}
	return cloneServer(s), true
}

func cloneServer(s *Server) *Server {
	clone := *s
	clone.Tools = append([]Tool(nil), s.Tools...)
	return &clone
}

// Enable marks a server as intended-to-run. It does not connect; call
// Connect to establish the transport.
func (r *Registry) Enable(name string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.serverLocked(name)
	if !ok {
		return fmt.Errorf("no MCP server named %q", name)
	}
	s.Config.Enabled = true
	if s.Status == StatusDisabled {
		s.Status = r.enabledStatus()
	}
	return nil
}

// Disable closes any connection and marks the server disabled. The client is
// closed outside the registry lock because process teardown may block.
func (r *Registry) Disable(name string) error {
	r.mu.Lock()
	s, ok := r.serverLocked(name)
	if !ok {
		r.mu.Unlock()
		return fmt.Errorf("no MCP server named %q", name)
	}
	client := s.client
	s.client = nil
	s.Config.Enabled = false
	s.Status = StatusDisabled
	s.Tools = nil
	s.LastErr = nil
	if s.connectCancel != nil {
		s.connectCancel()
	}
	r.mu.Unlock()
	if client != nil {
		_ = client.Close()
	}
	return nil
}

// beginConnect validates and registers a connection attempt under one lock.
// The returned generation identifies this attempt: after a disable→enable
// cycle a newer attempt may own the server, and this (now stale) attempt must
// not commit a client, record an error, or cancel the newer attempt's context.
func (r *Registry) beginConnect(ctx context.Context, name string) (connectState, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return connectState{}, fmt.Errorf("mcp: registry is closed")
	}
	s, ok := r.serverLocked(name)
	if !ok {
		return connectState{}, fmt.Errorf("no MCP server named %q", name)
	}
	if err := s.Config.Validate(); err != nil {
		// Refuse to connect a misconfigured server (e.g. a name containing
		// "__", which would make tool-call routing ambiguous) instead of
		// leaving the problem to surface as a misrouted call later.
		return connectState{}, err
	}
	switch {
	case s.client != nil:
		return connectState{}, fmt.Errorf("MCP server %q is already connected", name)
	case s.Status == StatusConnecting:
		return connectState{}, fmt.Errorf("MCP server %q: connect already in progress", name)
	case !s.Config.Enabled:
		return connectState{}, fmt.Errorf("MCP server %q is disabled", name)
	}
	connectCtx, cancel := context.WithCancel(ctx)
	s.Status = StatusConnecting
	s.connectCancel = cancel
	s.connectGen++
	r.inflight.Add(1)
	return connectState{
		ctx:        connectCtx,
		server:     s,
		generation: s.connectGen,
		config:     s.Config,
		factory:    r.factory,
	}, nil
}

// Connect establishes the transport for one enabled server and lists its
// tools. It requires a factory (a transport implementation); without one it
// returns an error and leaves the server StatusNoTransport.
//
// Connect refuses to run twice concurrently (or on top of an already-live
// client) for the same server: without that guard a second call would either
// leak the first client's subprocess (overwritten, never closed) or race a
// concurrent Disable, which could be clobbered by this call's success path.
func (r *Registry) Connect(ctx context.Context, name string) error {
	state, err := r.beginConnect(ctx, name)
	if err != nil {
		return err
	}
	defer func() {
		r.mu.Lock()
		// After disable→enable→connect, connectCancel belongs to the newer
		// attempt; cancelling it here would abort that attempt spuriously.
		if state.server.connectGen == state.generation && state.server.connectCancel != nil {
			state.server.connectCancel()
			state.server.connectCancel = nil
		}
		r.mu.Unlock()
		r.inflight.Done()
	}()

	if state.factory == nil {
		err := fmt.Errorf("no MCP transport is available in this build")
		r.setError(state.server, state.generation, StatusNoTransport, err)
		return err
	}
	client, err := state.factory(state.config)
	if err != nil {
		r.setError(state.server, state.generation, StatusError, err)
		return err
	}
	if err := client.Connect(state.ctx); err != nil {
		_ = client.Close()
		r.setError(state.server, state.generation, StatusError, err)
		return err
	}
	tools, err := client.ListTools(state.ctx)
	if err != nil {
		_ = client.Close()
		r.setError(state.server, state.generation, StatusError, err)
		return err
	}

	r.mu.Lock()
	if state.server.connectGen != state.generation {
		// A newer attempt owns the server now; committing here would
		// overwrite (and leak) its client. Leave all state to it.
		r.mu.Unlock()
		_ = client.Close()
		return fmt.Errorf("MCP server %q: connect superseded by a newer attempt", name)
	}
	if r.closed || !state.server.Config.Enabled {
		reason := "was disabled during connect"
		if r.closed {
			reason = "registry closed during connect"
			state.server.Status = StatusConfigured
		} else {
			state.server.Status = StatusDisabled
		}
		r.mu.Unlock()
		_ = client.Close()
		return fmt.Errorf("MCP server %q %s", name, reason)
	}
	state.server.client = client
	state.server.Tools = tools
	state.server.Status = StatusConnected
	state.server.LastErr = nil
	r.mu.Unlock()
	return nil
}

func (r *Registry) setError(s *Server, gen int, status Status, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s.connectGen != gen {
		return // a newer attempt owns the server's status now
	}
	if !s.Config.Enabled {
		s.Status = StatusDisabled
		s.LastErr = nil
		return
	}
	s.Status = status
	s.LastErr = err
}

// Tools returns all tools across connected servers.
func (r *Registry) Tools() []Tool {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []Tool
	for _, name := range r.order {
		out = append(out, r.servers[name].Tools...)
	}
	return out
}

// CallTool routes a tool call to the server that advertised it.
func (r *Registry) CallTool(ctx context.Context, server, tool string, input json.RawMessage) (Result, error) {
	r.mu.Lock()
	s, ok := r.serverLocked(server)
	var client Client
	if ok {
		client = s.client
	}
	r.mu.Unlock()
	if !ok {
		return Result{}, fmt.Errorf("no MCP server named %q", server)
	}
	if client == nil {
		return Result{}, fmt.Errorf("MCP server %q is not connected", server)
	}
	result, err := client.CallTool(ctx, tool, input)
	if err != nil {
		r.dropRetired(server, client, err)
	}
	return result, err
}

// dropRetired forgets a client whose connection is gone, so that its tools are
// no longer offered and the server can be connected again. It does not do so
// by itself, nor repeat the call: the server may have acted on it.
func (r *Registry) dropRetired(server string, client Client, cause error) {
	if c, ok := client.(interface{ Retired() bool }); !ok || !c.Retired() {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.serverLocked(server)
	if !ok || s.client != client {
		return
	}
	s.client = nil
	s.Tools = nil
	s.Status = StatusError
	s.LastErr = cause
}

// Close refuses future connects, cancels in-flight ones, tears down every
// open connection, and waits for all connection attempts to unwind.
func (r *Registry) Close() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.closed = true
	var clients []Client
	for _, s := range r.servers {
		if s.connectCancel != nil {
			s.connectCancel()
		}
		if s.client != nil {
			clients = append(clients, s.client)
			s.client = nil
		}
	}
	r.mu.Unlock()
	for _, client := range clients {
		_ = client.Close()
	}
	r.inflight.Wait()
}
