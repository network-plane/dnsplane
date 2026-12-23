// Copyright 2024-2026 George (earentir) Pantazis (https://earentir.dev)
// SPDX-License-Identifier: GPL-2.0-only

package daemon

import (
	"errors"
	"testing"
)

func TestTrackListener(t *testing.T) {
	s := NewState()
	first := s.TrackListener(ListenerDNSTCP, ":53")
	first.Up()
	second := s.TrackListener(ListenerDNSTCP, ":54")
	second.Up()
	first.Done(nil) // late report from the listener that was replaced
	got := s.ListenerStates()
	if len(got) != 1 || got[0].State != ListenerUp || got[0].Address != ":54" {
		t.Fatalf("after restart: %+v", got)
	}
	second.Done(errors.New("boom"))
	if got := s.ListenerStates()[0]; got.State != ListenerFailed || got.Error != "boom" {
		t.Errorf("after failure: %+v", got)
	}
	var none *ListenerHandle
	none.Up() // must not panic
}
