package httpgateway

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"navmesh-go/domains"

	"github.com/wfu-work/nav-common-go-lib/global"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

const (
	defaultSessionWriterQueueSize = 4096
	defaultSessionWriterBatchSize = 100
	defaultSessionWriterFlush     = 100 * time.Millisecond
)

type sessionWriteOp struct {
	isClose          bool
	session          domains.TunnelSession
	guid             string
	bytesIn          int64
	bytesOut         int64
	endTime          int64
	disconnectReason string
}

// SessionWriter asynchronously persists HTTP TunnelSession lifecycle events
// (create/close) off the request hot path while preserving FIFO ordering per session.
type SessionWriter struct {
	db            *gorm.DB
	queue         chan sessionWriteOp
	batchSize     int
	flushInterval time.Duration
	ctx           context.Context
	cancel        context.CancelFunc
	wg            sync.WaitGroup
	enqueueMu     sync.RWMutex
	stopping      bool
	dropped       atomic.Int64
	written       atomic.Int64
}

func NewSessionWriter(db *gorm.DB, queueSize, batchSize int, flushInterval time.Duration) *SessionWriter {
	if queueSize <= 0 {
		queueSize = defaultSessionWriterQueueSize
	}
	if batchSize <= 0 {
		batchSize = defaultSessionWriterBatchSize
	}
	if flushInterval <= 0 {
		flushInterval = defaultSessionWriterFlush
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &SessionWriter{
		db:            db,
		queue:         make(chan sessionWriteOp, queueSize),
		batchSize:     batchSize,
		flushInterval: flushInterval,
		ctx:           ctx,
		cancel:        cancel,
	}
}

func (w *SessionWriter) Start() {
	if w == nil {
		return
	}
	w.wg.Add(1)
	go w.run()
}

func (w *SessionWriter) Enqueue(op sessionWriteOp) bool {
	if w == nil {
		return false
	}
	w.enqueueMu.RLock()
	defer w.enqueueMu.RUnlock()
	if w.stopping {
		return false
	}
	select {
	case w.queue <- op:
		return true
	default:
		w.dropped.Add(1)
		return false
	}
}

func (w *SessionWriter) Stop(ctx context.Context) error {
	if w == nil {
		return nil
	}
	w.enqueueMu.Lock()
	w.stopping = true
	w.cancel()
	w.enqueueMu.Unlock()
	done := make(chan struct{})
	go func() {
		w.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (w *SessionWriter) run() {
	defer w.wg.Done()
	ticker := time.NewTicker(w.flushInterval)
	defer ticker.Stop()

	ops := make([]sessionWriteOp, 0, w.batchSize)
	flush := func() {
		if len(ops) == 0 {
			return
		}
		w.flushOps(ops)
		clear(ops)
		ops = ops[:0]
	}

	for {
		select {
		case op := <-w.queue:
			ops = append(ops, op)
			if len(ops) >= w.batchSize {
				flush()
			}
		case <-ticker.C:
			flush()
		case <-w.ctx.Done():
			for {
				select {
				case op := <-w.queue:
					ops = append(ops, op)
					if len(ops) >= w.batchSize {
						flush()
					}
				default:
					flush()
					return
				}
			}
		}
	}
}

func (w *SessionWriter) flushOps(ops []sessionWriteOp) {
	db := w.db
	if db == nil {
		db = global.NAV_DB
	}
	if db == nil || len(ops) == 0 {
		return
	}
	// Coalesce create+close pairs within the same batch into a single INSERT.
	creates := make([]domains.TunnelSession, 0, len(ops))
	createIdx := make(map[string]int, len(ops))
	closes := make([]sessionWriteOp, 0, len(ops))

	for _, op := range ops {
		if !op.isClose {
			createIdx[op.session.Guid] = len(creates)
			creates = append(creates, op.session)
			continue
		}
		if idx, ok := createIdx[op.guid]; ok {
			creates[idx].Status = int(domains.StatusDisabled)
			creates[idx].BytesIn = op.bytesIn
			creates[idx].BytesOut = op.bytesOut
			creates[idx].EndTime = op.endTime
			creates[idx].UpdateTime = op.endTime
			creates[idx].DisconnectReason = strings.TrimSpace(op.disconnectReason)
			continue
		}
		closes = append(closes, op)
	}

	if len(creates) > 0 {
		if err := writeWithSQLiteRetry(func() error {
			return db.Session(&gorm.Session{SkipDefaultTransaction: true}).CreateInBatches(&creates, len(creates)).Error
		}); err != nil {
			if global.NAV_LOG != nil {
				global.NAV_LOG.Warn("write http session batch failed", zap.Int("rows", len(creates)), zap.Error(err))
			}
		} else {
			w.written.Add(int64(len(creates)))
		}
	}

	if len(closes) > 0 {
		if err := writeWithSQLiteRetry(func() error {
			return db.Transaction(func(tx *gorm.DB) error {
				for _, op := range closes {
					if err := tx.Model(&domains.TunnelSession{}).Where("guid = ?", op.guid).Updates(map[string]any{
						"status":            int(domains.StatusDisabled),
						"bytes_in":          op.bytesIn,
						"bytes_out":         op.bytesOut,
						"end_time":          op.endTime,
						"update_time":       op.endTime,
						"disconnect_reason": strings.TrimSpace(op.disconnectReason),
					}).Error; err != nil {
						return err
					}
				}
				return nil
			})
		}); err != nil {
			if global.NAV_LOG != nil {
				global.NAV_LOG.Warn("close http session batch failed", zap.Int("rows", len(closes)), zap.Error(err))
			}
		} else {
			w.written.Add(int64(len(closes)))
		}
	}
}

func writeWithSQLiteRetry(fn func() error) error {
	var err error
	for attempt := 0; attempt < accessLogWriteMaxAttempts; attempt++ {
		err = fn()
		if err == nil {
			return nil
		}
		if !isSQLiteBusyError(err) || attempt >= len(accessLogWriteRetryDelays) {
			return err
		}
		time.Sleep(accessLogWriteRetryDelays[attempt])
	}
	return err
}

var sessionWriterState struct {
	sync.RWMutex
	writer *SessionWriter
}

func StartSessionWriter(db *gorm.DB) error {
	sessionWriterState.Lock()
	defer sessionWriterState.Unlock()
	if sessionWriterState.writer != nil {
		return errors.New("http session writer already started")
	}
	writer := NewSessionWriter(db, defaultSessionWriterQueueSize, defaultSessionWriterBatchSize, defaultSessionWriterFlush)
	writer.Start()
	sessionWriterState.writer = writer
	return nil
}

func StopSessionWriter(ctx context.Context) error {
	sessionWriterState.Lock()
	writer := sessionWriterState.writer
	sessionWriterState.writer = nil
	sessionWriterState.Unlock()
	if writer == nil {
		return nil
	}
	return writer.Stop(ctx)
}

func enqueueSessionCreate(session domains.TunnelSession) {
	sessionWriterState.RLock()
	writer := sessionWriterState.writer
	sessionWriterState.RUnlock()
	if writer != nil {
		_ = writer.Enqueue(sessionWriteOp{session: session})
		return
	}
	if global.NAV_DB != nil {
		_ = global.NAV_DB.Create(&session).Error
	}
}

func enqueueSessionClose(guid string, bytesIn, bytesOut int64, reason string) {
	now := domains.NowMilli()
	sessionWriterState.RLock()
	writer := sessionWriterState.writer
	sessionWriterState.RUnlock()
	if writer != nil {
		_ = writer.Enqueue(sessionWriteOp{
			isClose:          true,
			guid:             guid,
			bytesIn:          bytesIn,
			bytesOut:         bytesOut,
			endTime:          now,
			disconnectReason: reason,
		})
		return
	}
	if global.NAV_DB != nil {
		_ = global.NAV_DB.Model(&domains.TunnelSession{}).Where("guid = ?", guid).Updates(map[string]any{
			"status":            int(domains.StatusDisabled),
			"bytes_in":          bytesIn,
			"bytes_out":         bytesOut,
			"end_time":          now,
			"update_time":       now,
			"disconnect_reason": strings.TrimSpace(reason),
		}).Error
	}
}
