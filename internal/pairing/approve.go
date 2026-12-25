package pairing

import (
	"context"
	"time"
)

// PairingPrompt is what the host operator must review before approving.
type PairingPrompt struct {
	DeviceName        string
	DeviceFingerprint string
	HostFingerprint   string
	SAS               string
	ExpiresAt         time.Time
}

// Approver decides whether a verified pairing request becomes a grant.
// There is deliberately no auto-accepting implementation.
type Approver interface {
	ApprovePairing(ctx context.Context, p PairingPrompt) (bool, error)
}

// ApproverFunc adapts a function to Approver.
type ApproverFunc func(ctx context.Context, p PairingPrompt) (bool, error)

// ApprovePairing implements Approver.
func (f ApproverFunc) ApprovePairing(ctx context.Context, p PairingPrompt) (bool, error) {
	return f(ctx, p)
}
