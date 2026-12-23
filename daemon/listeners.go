// Copyright 2024-2026 George (earentir) Pantazis (https://earentir.dev)
// SPDX-License-Identifier: GPL-2.0-only

package daemon

import "sort"

// Names of the listeners tracked by State.
const (
	ListenerDNSUDP       = "DNS UDP"
	ListenerDNSTCP       = "DNS TCP"
	ListenerDoT          = "DoT"
	ListenerDoH          = "DoH"
	ListenerAPI          = "API"
	ListenerClientSocket = "Client socket"
	ListenerClientTCP    = "Client TCP"
	ListenerCluster      = "Cluster"
	ListenerPprof        = "Pprof"
)

// States a listener can be in.
const (
	ListenerStarting = "starting"
	ListenerUp       = "up"
	ListenerStopped  = "stopped"
	ListenerFailed   = "failed"
)

// ListenerState is the last known state of one listener.
type ListenerState struct {
	Name    string `json:"name"`
	Address string `json:"address"`
	State   string `json:"state"`
	Error   string `json:"error,omitempty"`
}

// ListenerHandle reports the state of one start of a listener. Once the same listener is started again,
// reports from the older handle are ignored, so a late shutdown cannot overwrite the new state.
type ListenerHandle struct {
	state *State
	name  string
}

type trackedListener struct {
	owner *ListenerHandle
	ListenerState
}

// TrackListener records that the named listener is starting on address.
func (s *State) TrackListener(name, address string) *ListenerHandle {
	h := &ListenerHandle{state: s, name: name}
	s.trackedMu.Lock()
	defer s.trackedMu.Unlock()
	if s.tracked == nil {
		s.tracked = make(map[string]*trackedListener)
	}
	s.tracked[name] = &trackedListener{owner: h, ListenerState: ListenerState{Name: name, Address: address, State: ListenerStarting}}
	return h
}

func (h *ListenerHandle) set(state, errText string) {
	if h == nil {
		return
	}
	h.state.trackedMu.Lock()
	defer h.state.trackedMu.Unlock()
	if t := h.state.tracked[h.name]; t != nil && t.owner == h {
		t.State = state
		t.Error = errText
	}
}

// Up marks the listener as accepting connections.
func (h *ListenerHandle) Up() { h.set(ListenerUp, "") }

// Done marks the listener as finished: failed when err is not nil, otherwise stopped.
func (h *ListenerHandle) Done(err error) {
	if err != nil {
		h.set(ListenerFailed, err.Error())
		return
	}
	h.set(ListenerStopped, "")
}

// MarkListenerStopped marks the named listener as stopped, if it is tracked.
func (s *State) MarkListenerStopped(name string) {
	s.trackedMu.Lock()
	defer s.trackedMu.Unlock()
	if t := s.tracked[name]; t != nil {
		t.State = ListenerStopped
		t.Error = ""
	}
}

// ListenerStates returns the state of every listener started so far, sorted by name.
func (s *State) ListenerStates() []ListenerState {
	s.trackedMu.Lock()
	defer s.trackedMu.Unlock()
	out := make([]ListenerState, 0, len(s.tracked))
	for _, t := range s.tracked {
		out = append(out, t.ListenerState)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}
