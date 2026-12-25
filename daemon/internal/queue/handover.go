package queue

import "github.com/IvanRoslov/hopp/internal/store"

// NeverHandedOver reports whether the failure stored on m proves that no part
// of its text left the queue. Everything else, a code this list does not know
// included, may have reached the recipient.
//
// Codes left out on purpose: delivery_failed also covers tries that lost sight
// of the pane after Enter; claude_denied and claude_expired come from a
// recipient that held the text; unsupported_delivery_transport and
// legacy_unproven are also written on rows an earlier daemon may have sent.
func NeverHandedOver(m store.Message) bool {
	if m.Status != "failed" {
		return false
	}
	switch m.Reason {
	case "timeout", "recipient_gone", "recipient_unavailable":
		// Written before a send, but also on a message that was sent and
		// queued again. Such a one has a counted attempt or a transport.
		return m.Attempts == 0 && m.DeliveryTransport == ""
	case claudeFailReason(SocketNotSent):
		// The socket was never written to, in this try or an earlier one: only
		// an unsent claim is released for another try.
		return true
	}
	return false
}
