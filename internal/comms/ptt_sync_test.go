package comms

import (
	"context"

	"github.com/openmanet/openmanetd/internal/comms/control"
)

// These run a press to its end in one call: the PTT loops wait for the settle timer in
// their select, and the tests that call them have no loop.

func (cfg *CommsConfig) beginTransmission(rt *CommsRuntime) {
	if timer := cfg.startTransmission(context.Background(), rt); timer != nil {
		<-timer.C
		cfg.openTXGate(context.Background(), rt)
	}
}

func (cfg *CommsConfig) handlePTTEvent(rt *CommsRuntime, ev control.PTTEvent) {
	var pending pendingPTTStart

	cfg.dispatchPTT(context.Background(), rt, &pending, ev)

	if pending.ready != nil {
		<-pending.ready
		cfg.openTXGate(context.Background(), rt)
	}
}
