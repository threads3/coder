package t3

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/threads3/threads3/agent"
	"github.com/threads3/threads3/log"
	"github.com/threads3/threads3/model"
)

// LiveReply is a replaceable preview of one model call. It is never an entry,
// a receipt, or an indication that a run has finished.
type LiveReply struct {
	ID   string
	From int64
	Text string
}

// Workers can run in a different process from the console. Keep just the
// latest bounded prefix per call, using the shared database clock for expiry.
// A unique ID prevents cleanup from racing the next step or a retried call.
func (s *serviceOperatorMessageStore) initLiveReplies(ctx context.Context) error {
	key, body, opts := "TEXT", "TEXT", ""
	if s.d == log.MySQL {
		key, body, opts = "VARCHAR(191)", "MEDIUMTEXT", " ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin"
	}
	_, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS coder_service_live_replies (
        scope `+key+` NOT NULL, task_id `+key+` NOT NULL, call_id VARCHAR(64) NOT NULL,
        thread_id TEXT NOT NULL, from_seq BIGINT NOT NULL, preview `+body+` NOT NULL,
        expires_ms BIGINT NOT NULL, PRIMARY KEY (scope, task_id, call_id)
    )`+opts)
	return err
}

func (s *Service) LiveRepliesEnabled() bool {
	return s != nil && s.store != nil && s.store.messages != nil && s.store.messages.liveReplies
}

// Large drafts cost more to relay than the first few paragraphs. Slow both
// the publisher and its followers as the prefix grows.
func (r LiveReply) RefreshInterval() time.Duration {
	return min(1*time.Second, 120*time.Millisecond+time.Duration(len(r.Text)>>14)*80*time.Millisecond)
}

func (s *Service) CurrentReply(ctx context.Context, task, thread string) (LiveReply, error) {
	if !s.LiveRepliesEnabled() {
		return LiveReply{}, nil
	}
	db := s.store.messages.store
	var reply LiveReply
	err := db.db.QueryRowContext(ctx, db.query(`SELECT call_id,from_seq,preview FROM coder_service_live_replies
        WHERE scope=? AND task_id=? AND thread_id=? AND expires_ms>`+db.nowSQL()+`
        ORDER BY from_seq DESC, expires_ms DESC LIMIT 1`), db.scope, task, thread).Scan(&reply.ID, &reply.From, &reply.Text)
	if errors.Is(err, sql.ErrNoRows) {
		return LiveReply{}, nil
	}
	return reply, err
}

type replyObserver struct {
	task  string
	store *ServiceStore
}

type replyKey struct{}
type replyBuffer struct {
	from   int64
	mu     sync.Mutex
	text   strings.Builder
	full   bool
	proof  turnProof
	rows   []checkRow
	cancel context.CancelFunc
}

func (o replyObserver) OnStart(ctx context.Context, info agent.RunInfo, _ any) context.Context {
	if info.Kind != agent.KindModel || info.Replay || info.StepKey != "model" || len(info.Path) > 1 ||
		info.Thread == "" || o.store.messages == nil {
		return ctx
	}
	b := &replyBuffer{}
	if rt := agent.RuntimeOf(ctx); rt != nil && len(rt.Entries) > 0 {
		b.from = rt.Entries[len(rt.Entries)-1].Seq + 1
	}
	return context.WithValue(ctx, replyKey{}, b)
}

// Set the evidence boundary before the first provider delta. Even a first
// answer without a checklist can assert a test ran. Check each published
// prefix off the provider path, not every token in the model callback.
func guardReplyPreview(ctx context.Context, s acceptanceState) {
	if b, ok := ctx.Value(replyKey{}).(*replyBuffer); ok {
		b.mu.Lock()
		b.proof, b.rows = s.proof, s.rows
		b.full = s.needsVerification()
		b.mu.Unlock()
	}
}

// Callbacks only accumulate visible text. Database latency, a slow browser
// or a failed preview must never backpressure or cancel the queued model.
func (o replyObserver) OnStream(ctx context.Context, info agent.RunInfo, chunk any) {
	ev, ok := chunk.(model.StreamEvent)
	b, _ := ctx.Value(replyKey{}).(*replyBuffer)
	if !ok || b == nil || info.Kind != agent.KindModel || info.Replay || len(info.Path) > 1 ||
		ev.Type != model.EventTextDelta || ev.Delta == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.full || b.text.Len()+len(ev.Delta) > 256<<10 {
		b.full = true
		return
	}
	b.text.WriteString(ev.Delta)
	if b.cancel == nil {
		var publish context.Context
		publish, b.cancel = context.WithCancel(ctx)
		go o.publish(publish, info.Thread, b)
	}
}

func (o replyObserver) OnEnd(ctx context.Context, info agent.RunInfo, _ any) {
	if b, _ := ctx.Value(replyKey{}).(*replyBuffer); b != nil && info.Kind == agent.KindModel && len(info.Path) <= 1 {
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.cancel != nil {
			b.cancel()
		}
	}
}

func (o replyObserver) OnError(ctx context.Context, info agent.RunInfo, err error) {
	o.OnEnd(ctx, info, err)
}

// Prefixes only grow during a provider call. Reconsider the unfinished
// line (a claim can span deltas) without rescanning earlier paragraphs.
type previewCursor struct {
	offset int
	inCode bool
}

func (p *previewCursor) supported(s acceptanceState, text string) bool {
	tail := text[p.offset:]
	if i := strings.LastIndexByte(tail, '\n'); i >= 0 {
		claims, inCode := scanClaims(tail[:i], p.inCode)
		if s.verificationGap(claims) != "" {
			return false
		}
		p.offset, p.inCode = p.offset+i+1, inCode
		tail = tail[i+1:]
	}
	claims, _ := scanClaims(tail, p.inCode)
	return s.verificationGap(claims) == ""
}

func (o replyObserver) publish(ctx context.Context, thread string, b *replyBuffer) {
	if ctx.Err() != nil {
		return
	}
	id := rand.Text()
	db := o.store.messages.store
	// Sweep abandoned calls from a crashed worker. Normal completion removes
	// its own row immediately, even when the provider context is cancelled.
	_, _ = db.db.ExecContext(ctx, db.query("DELETE FROM coder_service_live_replies WHERE scope=? AND expires_ms<="+db.nowSQL()), db.scope)
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, _ = db.db.ExecContext(cleanup, db.query("DELETE FROM coder_service_live_replies WHERE scope=? AND task_id=? AND call_id=?"), db.scope, o.task, id)
	}()
	written := 0
	var cursor previewCursor
	var updated time.Time
	for ctx.Err() == nil {
		b.mu.Lock()
		text, state := b.text.String(), acceptanceState{proof: b.proof, rows: b.rows}
		b.mu.Unlock()
		if len(text) != written && !cursor.supported(state, text) {
			return
		}
		if len(text) != written || time.Since(updated) > 3*time.Second {
			var err error
			if written == 0 {
				_, err = db.db.ExecContext(ctx, db.query(`INSERT INTO coder_service_live_replies
                    (scope,task_id,call_id,thread_id,from_seq,preview,expires_ms)
                    VALUES(?,?,?,?,?,?,`+db.nowSQL()+`+12000)`), db.scope, o.task, id, thread, b.from, text)
			} else {
				_, err = db.db.ExecContext(ctx, db.query(`UPDATE coder_service_live_replies SET preview=?,expires_ms=`+db.nowSQL()+`+12000
                    WHERE scope=? AND task_id=? AND call_id=?`), text, db.scope, o.task, id)
			}
			if err != nil {
				return
			}
			written, updated = len(text), time.Now()
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After((LiveReply{Text: text}).RefreshInterval()):
		}
	}
}
