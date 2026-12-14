package mcp

import (
	"encoding/json"
	"testing"
)

// The client must decode both the new reachability contract and the older
// responses that predate it, and keep the two apart: "not reported" is not the
// same claim as "reported false", and only an explicit true is proof.
func TestDebuggerStatusDecodesWireReachability(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name         string
		body         string
		wantReported bool
		wantReach    bool
		wantStamp    string
	}{
		{
			name:         "new helper, target answered",
			body:         `{"session_state":"attached","target_state":"stopped","last_stop_reason":"interrupt","target_reachable":true,"last_wire_event_at":"2026-09-14T10:31:44Z"}`,
			wantReported: true, wantReach: true, wantStamp: "2026-09-14T10:31:44Z",
		},
		{
			name:         "new helper, attach probe never landed",
			body:         `{"session_state":"attached","target_state":"running","target_reachable":false}`,
			wantReported: true, wantReach: false,
		},
		{
			name:         "older helper does not report reachability",
			body:         `{"session_state":"attached","target_state":"running"}`,
			wantReported: false, wantReach: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var st DebuggerStatus
			if err := json.Unmarshal([]byte(tc.body), &st); err != nil {
				t.Fatalf("decode: %v", err)
			}
			reachable, reported := st.WireReachable()
			if reported != tc.wantReported || reachable != tc.wantReach {
				t.Fatalf("WireReachable() = (%v, %v), want (%v, %v)", reachable, reported, tc.wantReach, tc.wantReported)
			}
			if st.LastWireEventAt != tc.wantStamp {
				t.Fatalf("LastWireEventAt = %q, want %q", st.LastWireEventAt, tc.wantStamp)
			}
		})
	}
}

// A nil receiver and a nil field both mean "unproven", never "reachable".
func TestWireReachableNeverAssumesReachable(t *testing.T) {
	t.Parallel()

	var missing *DebuggerStatus
	if reachable, reported := missing.WireReachable(); reachable || reported {
		t.Fatalf("nil status must be unproven, got (%v, %v)", reachable, reported)
	}
	st := &DebuggerStatus{SessionState: "attached", TargetState: "running"}
	if reachable, _ := st.WireReachable(); reachable {
		t.Fatal("attached/running alone must never read as wire-verified")
	}
}

// The readiness rule live tests apply: an explicit false blocks, while an
// unreported field falls back to the delivered-stop evidence the caller
// gathered itself, so a newer harness still runs against an older helper.
func TestLiveReadinessRejectsOnlyExplicitUnreachable(t *testing.T) {
	t.Parallel()

	reported := func(v bool) *bool { return &v }
	for _, tc := range []struct {
		name   string
		status DebuggerStatus
		wantOK bool
	}{
		{"explicit true", DebuggerStatus{TargetReachable: reported(true)}, true},
		{"explicit false", DebuggerStatus{TargetReachable: reported(false)}, false},
		{"unreported", DebuggerStatus{}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			reachable, isReported := tc.status.WireReachable()
			ok := !isReported || reachable
			if ok != tc.wantOK {
				t.Fatalf("readiness = %v, want %v", ok, tc.wantOK)
			}
		})
	}
}
