package queue

import (
	"errors"
	"testing"
	"time"

	"github.com/IvanRoslov/hopp/internal/activity"
	"github.com/IvanRoslov/hopp/internal/runtime"
	"github.com/IvanRoslov/hopp/internal/store"
)

// failedMessage waits until the message failed with reason and returns it.
func failedMessage(t *testing.T, h *testHarness, id int64, reason string) store.Message {
	t.Helper()
	waitUntil(t, func() bool { return messageStatus(t, h.st, id) == "failed" }, "message failed")
	m, err := h.st.GetMessage(id)
	if err != nil || m.Reason != reason {
		t.Fatalf("message = %+v, %v; want reason %s", m, err, reason)
	}
	return m
}

// Failures the queue itself writes before anything left it.
func TestNeverHandedOverForFailuresBeforeTheSend(t *testing.T) {
	for name, fail := range map[string]func(*testing.T) store.Message{
		"timed out while queued": func(t *testing.T) store.Message {
			h := newTestQueue(t)
			h.addRunningSession(t, "recv", activity.Active)
			id, err := h.st.AddMessage(store.Message{ToSession: "recv", Body: "x", CreatedAt: time.Now().Add(-time.Hour).Unix()})
			if err != nil {
				t.Fatal(err)
			}
			h.q.expireTimedOut()
			return failedMessage(t, h, id, "timeout")
		},
		"recipient gone": func(t *testing.T) store.Message {
			h := newTestQueue(t)
			h.addRunningSession(t, "recv", activity.Ready)
			if err := h.st.UpdateSessionState("recv", "killed"); err != nil {
				t.Fatal(err)
			}
			id := addMsg(t, h, "recv", "x")
			h.q.Wake("recv")
			return failedMessage(t, h, id, "recipient_gone")
		},
		"recipient blocked": func(t *testing.T) store.Message {
			h := newTestQueue(t)
			h.addRunningSession(t, "recv", activity.Blocked)
			id := addMsg(t, h, "recv", "x")
			h.q.Wake("recv")
			return failedMessage(t, h, id, "recipient_unavailable")
		},
		"claude not sent": func(t *testing.T) store.Message {
			h, _, id := claudeSenderFixture(t, SocketNotSent)
			msg, _ := h.st.GetMessage(id)
			h.q.deliver(h.ctx, msg)
			return failedMessage(t, h, id, "claude_not_sent")
		},
	} {
		t.Run(name, func(t *testing.T) {
			if m := fail(t); !NeverHandedOver(m) {
				t.Errorf("NeverHandedOver(%+v) = false, want true", m)
			}
		})
	}
}

// The same codes after a send, and codes that say nothing about it.
func TestNeverHandedOverIsFalseOnceTheTextMayHaveLeft(t *testing.T) {
	for name, fail := range map[string]func(*testing.T) store.Message{
		"requeued after a paste, then the recipient exited": func(t *testing.T) store.Message {
			h := newTestQueue(t)
			h.startConfirmer()
			h.addCodexSession(t, "cx", activity.Ready)
			h.queuedByAgent()
			id := addMsg(t, h, "cx", "x")
			h.q.Wake("cx")
			waitUntil(t, func() bool { return messageStatus(t, h.st, id) == "accepted" }, "accepted")
			h.activityTo("cx", activity.Exited)
			return failedMessage(t, h, id, "recipient_unavailable")
		},
		// The first try pressed Enter and then lost sight of the pane; the
		// second was put off by a human's draft; then the session ended.
		"an unclear try, a deferral, then gone": func(t *testing.T) store.Message {
			h := newTestQueue(t)
			h.addRunningSession(t, "recv", activity.Ready)
			h.rt.setInject(func(idx int, _ runtime.Handle, _ string) error {
				if idx == 0 {
					return errors.New("poll capture-pane: gone")
				}
				if err := h.st.UpdateSessionState("recv", "killed"); err != nil {
					t.Error(err)
				}
				return runtime.ErrComposerBusy
			})
			id := addMsg(t, h, "recv", "x")
			msg, _ := h.st.GetMessage(id)
			h.q.deliver(h.ctx, msg)
			return failedMessage(t, h, id, "recipient_gone")
		},
		"denied by the recipient": func(t *testing.T) store.Message {
			h, _, id := claudeSenderFixture(t, SocketDenied)
			msg, _ := h.st.GetMessage(id)
			h.q.deliver(h.ctx, msg)
			return failedMessage(t, h, id, "claude_denied")
		},
	} {
		t.Run(name, func(t *testing.T) {
			if m := fail(t); NeverHandedOver(m) {
				t.Errorf("NeverHandedOver(%+v) = true, want false", m)
			}
		})
	}

	for _, m := range []store.Message{
		{Status: "failed"},
		{Status: "failed", Reason: "a_new_code"},
		{Status: "failed", Reason: "delivery_failed", Attempts: maxAttempts},
		{Status: "failed", Reason: "not_confirmed", Attempts: 1},
		{Status: "failed", Reason: "delivery_unconfirmed", Attempts: 1, DeliveryTransport: ClaudeSocketTransport},
		{Status: "failed", Reason: "claude_expired", Attempts: 1, DeliveryTransport: ClaudeSocketTransport},
		{Status: "failed", Reason: nativeDeliveryUnconfirmed},
		{Status: "failed", Reason: unsupportedDeliveryTransport},
		{Status: "failed", Reason: "legacy_unproven"},
		// A row whose transport this daemon does not know may have been sent
		// by the one that did.
		{Status: "failed", Reason: "recipient_gone", DeliveryTransport: "future-v9"},
		{Status: "failed", Reason: "timeout", Attempts: 1},
		{Status: "accepted", Attempts: 1},
		{Status: "queued"},
	} {
		if NeverHandedOver(m) {
			t.Errorf("NeverHandedOver(%+v) = true, want false", m)
		}
	}
}
