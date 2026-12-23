package proxy

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"time"

	"github.com/term-llm/term-llm/internal/app/proxy/costs"
	"github.com/term-llm/term-llm/internal/app/proxy/pricing"
	"github.com/term-llm/term-llm/internal/app/proxy/usagetap"
)

// A connection keeps its admission row until its first observed turn commits.
// Frame observation only enqueues small metadata. It would wait on SQLite only
// if that fell a whole channel of turns behind on one socket.
func (s *Service) logWebSocketTurns(resp *http.Response, connection Record, route Route, snap *snapshot, custody *accountTransport) (finish func() bool, activity func() (time.Time, bool, bool)) {
	tap, ok := costs.ResponsesWebSocket(resp.Body, s.socketSpendCheck(route.Provider, connection.Revision, true))
	if !ok {
		return nil, nil
	}
	turns := make(chan usagetap.WebSocketTurn, 128)
	tap.SetTurnObserver(func(turn usagetap.WebSocketTurn) { turns <- turn })
	done := make(chan bool, 1)
	go func() {
		persisted := false
		for turn := range turns {
			record := webSocketTurnRecord(connection, turn)
			s.finalizeMoney(&record, route)
			s.recordWebSocketTurnHealth(snap, route.Name, custody, record)
			if err := s.finishWithSpending(&record, route.Provider, func() error {
				return s.store.insertWebSocketTurn(record, !persisted)
			}); err != nil {
				log.Print("proxy: WebSocket turn ledger write failed")
				continue
			}
			persisted = true
		}
		done <- persisted
	}()
	return func() bool {
		close(turns)
		return <-done
	}, tap.Activity
}

func webSocketTurnRecord(connection Record, turn usagetap.WebSocketTurn) Record {
	rec := connection
	// A turn's request metadata comes from a matched client frame, never
	// from the HTTP upgrade handshake.
	rec.RequestMeta = turn.RequestMeta
	rec.ID = randomToken("px_")[:35]
	rec.Seq = 0
	rec.WebSocketConnectionID = connection.ID
	rec.Status = http.StatusSwitchingProtocols
	turnStart := turn.Started
	if !turn.RequestedAt.IsZero() {
		turnStart = turn.RequestedAt
	}
	rec.Started, rec.Ended = turnStart.UnixMilli(), turn.Ended.UnixMilli()
	rec.Outcome = turn.Outcome
	rec.Usage = &ObservedUsage{Usage: turn.Usage, Protocol: usagetap.Responses}
	rec.ResponseMeta = turn.ResponseMeta
	// The handshake and wire counters describe the connection, not this turn.
	rec.UpstreamID, rec.HeaderMS, rec.FirstByteMS, rec.Sent, rec.Received = "", -1, -1, -1, -1
	rec.TotalMS = -1
	if turnStart.IsZero() {
		rec.Started = rec.Ended
	} else {
		rec.TotalMS = turn.Ended.Sub(turnStart).Milliseconds()
	}
	return rec
}

func (s *Service) finishDispatchRecord(rec *Record, route Route) {
	s.finalizeMoney(rec, route)
	if rec.Outcome == "not_dispatched" {
		// Never use this evidence for failures after inference was dispatched.
		money := pricing.CalculateMoney(pricing.MoneyInput{Billing: route.Billing, RefusedBeforeDispatch: true}, nil)
		rec.Money = &money
	}
	if err := s.finishWithSpending(rec, route.Provider, func() error { return s.store.finish(*rec) }); err != nil {
		log.Print("proxy: terminal ledger write failed; outcome remains unknown")
	}
}

func (s *store) insertWebSocketTurn(rec Record, replaceConnection bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	moneyData, err := marshalMoneyRecord(rec)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.StmtContext(ctx, s.startStmt).ExecContext(ctx, rec.ID, rec.Started, rec.CallerID, rec.Route, rec.Method, rec.Path, rec.Outcome, string(data)); err != nil {
		return err
	}
	if err := writeMoneyRecord(ctx, tx.StmtContext(ctx, s.moneyStmt), rec, moneyData); err != nil {
		return err
	}
	if replaceConnection {
		if _, err := tx.ExecContext(ctx, "DELETE FROM requests WHERE id=?", rec.WebSocketConnectionID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM money_history WHERE request_id=?", rec.WebSocketConnectionID); err != nil {
			return err
		}
	}
	return tx.Commit()
}
