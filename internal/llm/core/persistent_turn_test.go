package core

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestPersistentTurnCannotSurviveARequestCheckpoint(t *testing.T) {
	req := Request{Persistent: NewPersistentTurn(), Model: "fixture"}
	must.NoErr(t, ValidatePersistentRequest(req))
	body, err := json.Marshal(Continuation{Request: req})
	must.NoErr(t, err)
	var restored Continuation
	must.NoErr(t, json.Unmarshal(body, &restored))
	if restored.Request.Persistent != nil || restored.Request.Model != req.Model {
		t.Fatalf("checkpoint inherited persistent activation: %+v", restored.Request)
	}
	for _, bad := range []Request{
		{Persistent: &PersistentTurn{}},
		{Persistent: req.Persistent, Ephemeral: true},
		{Persistent: req.Persistent, Resume: &restored},
		{Persistent: req.Persistent, ReasoningEffort: " high "},
		{Persistent: req.Persistent, Tools: []ToolSpec{PersistentClockSpec()}},
		{Persistent: req.Persistent, ToolMap: map[string]string{"other": PersistentClockName}},
	} {
		if err := ValidatePersistentRequest(bad); err == nil {
			t.Fatalf("admitted incompatible request: %+v", bad)
		}
	}
}

func TestPersistentTurnRespectsShorterParentAndDoesNotRenew(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		turn := NewPersistentTurn()
		deadline := turn.Deadline()
		parent, cancelParent := context.WithTimeout(context.Background(), time.Second)
		defer cancelParent()
		if deadline, _ := parent.Deadline(); !NewPersistentTurnForContext(parent).Deadline().Equal(deadline) {
			t.Fatal("model would be shown a longer deadline than the caller allows")
		}
		ctx, cancel := turn.WithDeadline(parent)
		defer cancel()
		<-ctx.Done()
		if !errors.Is(context.Cause(ctx), context.DeadlineExceeded) || !time.Now().Before(deadline) {
			t.Fatalf("shorter deadline overridden: %v at %s", context.Cause(ctx), time.Now())
		}
		time.Sleep(time.Until(deadline)) // virtual time
		if err := ValidatePersistentRequest(Request{Persistent: turn}); !errors.Is(err, ErrPersistentDeadlineExceeded) || !turn.Deadline().Equal(deadline) {
			t.Fatalf("expired state was renewed or admitted: deadline %s, error %v", turn.Deadline(), err)
		}
	})
}
