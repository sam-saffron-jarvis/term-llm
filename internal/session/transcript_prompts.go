package session

import (
	"context"
	"database/sql"

	"github.com/term-llm/term-llm/internal/session/promptnav"
)

type TranscriptPromptReader = promptnav.Reader

type TranscriptPromptTurnReader interface {
	GetTranscriptPromptTurn(ctx context.Context, sessionID string, promptID int64) (int64, []Message, error)
}

type TranscriptWindowReader interface {
	GetTranscriptWindow(ctx context.Context, sessionID string, query promptnav.WindowQuery) (promptnav.WindowMeta, []Message, error)
}

func (s *SQLiteStore) GetTranscriptPrompts(ctx context.Context, sessionID string, query promptnav.Query) (promptnav.Page, error) {
	return promptnav.QuerySQLite(ctx, s.transcriptReadDB(), promptnav.SchemaFlags{HasTranscriptRev: s.hasTranscriptRev, HasMessageCompactionTail: s.hasMessageCompactionTail, HasMessageClientID: s.hasMessageClientID}, sessionID, query, ErrNotFound)
}

func (s *SQLiteStore) GetTranscriptPromptTurn(ctx context.Context, sessionID string, promptID int64) (int64, []Message, error) {
	messages := make([]Message, 0)
	flags := promptnav.SchemaFlags{HasTranscriptRev: s.hasTranscriptRev, HasMessageCompactionTail: s.hasMessageCompactionTail, HasMessageClientID: s.hasMessageClientID}
	rev, err := promptnav.QueryPromptTurnRows(ctx, s.transcriptReadDB(), flags, sessionID, promptID, s.messageSelectCols(), ErrNotFound, func(rows *sql.Rows) error {
		var scanErr error
		if messages, scanErr = scanMessageRows(rows); scanErr != nil {
			return scanErr
		}
		messages = filterVisibleTranscriptMessages(messages)
		return nil
	})
	return rev, messages, err
}

func (s *SQLiteStore) GetTranscriptWindow(ctx context.Context, sessionID string, query promptnav.WindowQuery) (promptnav.WindowMeta, []Message, error) {
	messages := make([]Message, 0)
	flags := promptnav.SchemaFlags{HasTranscriptRev: s.hasTranscriptRev, HasMessageCompactionTail: s.hasMessageCompactionTail, HasMessageClientID: s.hasMessageClientID}
	meta, err := promptnav.QueryWindowRows(ctx, s.transcriptReadDB(), flags, sessionID, query, s.messageSelectCols(), ErrNotFound, func(rows *sql.Rows) error {
		var scanErr error
		if messages, scanErr = scanMessageRows(rows); scanErr != nil {
			return scanErr
		}
		messages = filterVisibleTranscriptMessages(messages)
		return nil
	})
	return meta, messages, err
}

func filterVisibleTranscriptMessages(messages []Message) []Message {
	visible := messages[:0]
	for i := range messages {
		if !messages[i].hiddenFromTranscript() {
			visible = append(visible, messages[i])
		}
	}
	return visible
}

func (s *LoggingStore) GetTranscriptPrompts(ctx context.Context, sessionID string, query promptnav.Query) (promptnav.Page, error) {
	if r, ok := s.Store.(TranscriptPromptReader); ok {
		return r.GetTranscriptPrompts(ctx, sessionID, query)
	}
	return promptnav.Page{}, ErrTranscriptRevisionUnsupported
}

func (s *LoggingStore) GetTranscriptPromptTurn(ctx context.Context, sessionID string, promptID int64) (int64, []Message, error) {
	if r, ok := s.Store.(TranscriptPromptTurnReader); ok {
		return r.GetTranscriptPromptTurn(ctx, sessionID, promptID)
	}
	return 0, nil, ErrTranscriptRevisionUnsupported
}

func (s *LoggingStore) GetTranscriptWindow(ctx context.Context, sessionID string, query promptnav.WindowQuery) (promptnav.WindowMeta, []Message, error) {
	if r, ok := s.Store.(TranscriptWindowReader); ok {
		return r.GetTranscriptWindow(ctx, sessionID, query)
	}
	return promptnav.WindowMeta{}, nil, ErrTranscriptRevisionUnsupported
}
