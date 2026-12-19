package agentprogress

import (
	"context"
	"fmt"
	"reflect"
	"time"
)

// Snapshot reports active completion channels, or settled when no child remains.
type Snapshot func() (active []<-chan struct{}, settled bool, err error)

func Wait(ctx context.Context, snapshot Snapshot) (bool, error) {
	for {
		active, settled, err := snapshot()
		if err != nil {
			return false, fmt.Errorf("wait for child progress: %w", err)
		}
		if len(active) > 0 {
			cases := make([]reflect.SelectCase, 0, len(active)+1)
			ctxCase := -1
			if done := ctx.Done(); done != nil {
				ctxCase = 0
				cases = append(cases, reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(done)})
			}
			for _, done := range active {
				cases = append(cases, reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(done)})
			}
			chosen, _, _ := reflect.Select(cases)
			if chosen == ctxCase {
				return false, ctx.Err()
			}
			return false, nil
		}
		if settled {
			return true, nil
		}
		timer := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false, ctx.Err()
		case <-timer.C:
			return false, nil
		}
	}
}
