package scheduler

import (
	"context"
	"errors"
	"log/slog"
	"runtime/debug"
	"sync"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/sessionkey"
)

var (
	ErrRateLimited   = errors.New("scheduler: rate limited")
	ErrUserQueueFull = errors.New("scheduler: user queue full")
	ErrQueueTimeout  = errors.New("scheduler: queue timeout")
	ErrStopped       = errors.New("scheduler: stopped")
)

type Options struct {
	MaxGlobal       int
	MaxPerGroup     int
	MaxQueuePerUser int
	RateLimitPerMin int
}

type StatusSnapshot struct {
	ActiveGlobal int
	QueuedGlobal int
	ActiveInChat int
	QueuedInChat int
}

type QueueReason int

const (
	QueueNone     QueueReason = iota // started immediately without waiting
	QueueSameUser                    // waiting behind the same user's own active or queued task in this chat
	QueueCapacity                    // user is idle in this chat, waiting for chat/global concurrency slot
)

type SubmitOptions struct {
	QueueTimeout time.Duration
	// Only one marked task may run in the same chat. Other chats and
	// tasks that do not use the shared resource keep their normal limits.
	SerializeInChat bool
	OnQueueReason   func(reason QueueReason)
}

type queuedTask struct {
	id         uint64
	chatID     string
	userID     string
	userKey    string
	runCtx     context.Context
	cancel     context.CancelFunc
	fn         func(ctx context.Context)
	onQueued   func(position int)
	ready      chan struct{}
	done       chan struct{}
	active     bool
	serial     bool
	doneClosed bool
	termErr    error
	queueTimer *time.Timer
}

// Scheduler enforces:
//   - Per-(chat_id, user_id) strict FIFO serialization (never corrupts a user's session)
//   - Cross-user and cross-group true concurrency bounded by MaxGlobal and MaxPerGroup
//   - Targeted /stop cancellation per user or per group
//   - Per-user sliding-window rate limiting (admins bypass)
type Scheduler struct {
	opts Options

	mu          sync.Mutex
	closed      bool
	nextID      uint64
	activeTotal int
	activeChat  map[string]int
	serialChat  map[string]bool
	activeUser  map[string]*queuedTask
	userQueues  map[string][]*queuedTask
	waitOrder   []*queuedTask // ready-to-run head tasks waiting on global/group slot
	rateHits    map[string][]time.Time
	wg          sync.WaitGroup
}

func normalizeOptions(opts Options) Options {
	if opts.MaxGlobal <= 0 {
		opts.MaxGlobal = 5
	}
	if opts.MaxPerGroup <= 0 || opts.MaxPerGroup > opts.MaxGlobal {
		opts.MaxPerGroup = opts.MaxGlobal
	}
	if opts.MaxQueuePerUser <= 0 {
		opts.MaxQueuePerUser = 3
	}
	if opts.RateLimitPerMin <= 0 {
		opts.RateLimitPerMin = 6
	}
	return opts
}

func New(opts Options) *Scheduler {
	opts = normalizeOptions(opts)
	return &Scheduler{
		opts:       opts,
		activeChat: make(map[string]int),
		serialChat: make(map[string]bool),
		activeUser: make(map[string]*queuedTask),
		userQueues: make(map[string][]*queuedTask),
		rateHits:   make(map[string][]time.Time),
	}
}

// UpdateOptions updates concurrency and rate-limit bounds at runtime.
// Waiting ready tasks are dispatched immediately if capacity increased.
func (s *Scheduler) UpdateOptions(opts Options) {
	opts = normalizeOptions(opts)
	s.mu.Lock()
	s.opts = opts
	s.dispatchLocked()
	s.mu.Unlock()
}

// AllowRate checks sliding-window per-minute rate limit for non-admin users.
func (s *Scheduler) AllowRate(chatID, userID string, isAdmin bool) bool {
	if isAdmin {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.allowRateLocked(chatID, userID, isAdmin)
}

func (s *Scheduler) allowRateLocked(chatID, userID string, isAdmin bool) bool {
	if isAdmin {
		return true
	}
	key := sessionkey.User(chatID, userID)
	now := time.Now()
	cutoff := now.Add(-time.Minute)

	// Opportunistically prune stale empty keys so rateHits stays bounded over months.
	if len(s.rateHits) > 256 {
		for k, ts := range s.rateHits {
			if len(ts) == 0 || ts[len(ts)-1].Before(cutoff) {
				delete(s.rateHits, k)
			}
		}
	}
	hits := s.rateHits[key]
	idx := 0
	for idx < len(hits) && hits[idx].Before(cutoff) {
		idx++
	}
	if idx > 0 {
		hits = append([]time.Time(nil), hits[idx:]...)
	}
	if len(hits) >= s.opts.RateLimitPerMin {
		s.rateHits[key] = hits
		return false
	}
	s.rateHits[key] = append(hits, now)
	return true
}

// Submit enqueues a task with no queue-wait timeout and waits until it finishes (or is cancelled).
func (s *Scheduler) Submit(parent context.Context, chatID, userID string, isAdmin bool, onAdmitted func(queuedPos int), fn func(ctx context.Context)) error {
	return s.SubmitWithQueueTimeout(parent, chatID, userID, isAdmin, 0, onAdmitted, fn)
}

// SubmitWithQueueTimeout enqueues a task and waits until it finishes, is cancelled,
// or exceeds queueTimeout while still waiting for a slot. Once a slot is granted,
// queueTimeout is disarmed so the running task keeps its own full execution budget.
func (s *Scheduler) SubmitWithQueueTimeout(parent context.Context, chatID, userID string, isAdmin bool, queueTimeout time.Duration, onAdmitted func(queuedPos int), fn func(ctx context.Context)) error {
	return s.SubmitWithOptions(parent, chatID, userID, isAdmin, SubmitOptions{QueueTimeout: queueTimeout}, onAdmitted, fn)
}

func (s *Scheduler) SubmitWithOptions(parent context.Context, chatID, userID string, isAdmin bool, opts SubmitOptions, onAdmitted func(queuedPos int), fn func(ctx context.Context)) error {
	if err := parent.Err(); err != nil {
		return err
	}

	userKey := sessionkey.User(chatID, userID)

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ErrStopped
	}
	inFlight := len(s.userQueues[userKey])
	if s.activeUser[userKey] != nil {
		inFlight++
	}
	if !isAdmin && inFlight >= s.opts.MaxQueuePerUser {
		s.mu.Unlock()
		return ErrUserQueueFull
	}
	if !s.allowRateLocked(chatID, userID, isAdmin) {
		s.mu.Unlock()
		return ErrRateLimited
	}

	runCtx, cancel := context.WithCancel(parent)
	task := &queuedTask{
		chatID:   chatID,
		userID:   userID,
		userKey:  userKey,
		serial:   opts.SerializeInChat,
		runCtx:   runCtx,
		cancel:   cancel,
		fn:       fn,
		onQueued: onAdmitted,
		done:     make(chan struct{}), ready: make(chan struct{}),
	}

	s.nextID++
	task.id = s.nextID

	admit := func(pos int, reason QueueReason) {
		defer close(task.ready)
		if opts.OnQueueReason != nil {
			opts.OnQueueReason(reason)
		}
		if onAdmitted != nil {
			onAdmitted(pos)
		}
	}
	armQueueWaitLocked := func() {
		if opts.QueueTimeout > 0 {
			task.queueTimer = time.AfterFunc(opts.QueueTimeout, func() {
				s.expireQueuedTask(task, ErrQueueTimeout)
			})
		}
	}

	var stopParentWatch func() bool
	if s.activeUser[userKey] == nil && len(s.userQueues[userKey]) == 0 {
		// User is idle; try immediate dispatch or join global waitOrder.
		if s.canStartLocked(task) {
			s.reserveTaskLocked(task)
			s.mu.Unlock()
			go s.runReservedTask(task)
			admit(0, QueueNone)
		} else {
			s.userQueues[userKey] = append(s.userQueues[userKey], task)
			s.waitOrder = append(s.waitOrder, task)
			pos := len(s.waitOrder)
			armQueueWaitLocked()
			s.mu.Unlock()
			stopParentWatch = context.AfterFunc(parent, func() {
				s.expireQueuedTask(task, parent.Err())
			})
			admit(pos, QueueCapacity)
		}
	} else {
		// User already has a running or waiting task; strictly serialize behind it.
		s.userQueues[userKey] = append(s.userQueues[userKey], task)
		pos := len(s.waitOrder) + len(s.userQueues[userKey])
		armQueueWaitLocked()
		s.mu.Unlock()
		stopParentWatch = context.AfterFunc(parent, func() {
			s.expireQueuedTask(task, parent.Err())
		})
		admit(pos, QueueSameUser)
	}
	if stopParentWatch != nil {
		defer stopParentWatch()
	}

	<-task.done
	s.mu.Lock()
	termErr := task.termErr
	s.mu.Unlock()
	runErr := runCtx.Err()
	cancel()
	if termErr != nil {
		return termErr
	}
	if runErr != nil {
		return runErr
	}
	return nil
}

func (s *Scheduler) canStartLocked(t *queuedTask) bool {
	if s.closed {
		return false
	}
	if s.activeTotal >= s.opts.MaxGlobal {
		return false
	}
	if s.activeUser[t.userKey] != nil {
		return false
	}
	if t.serial && s.serialChat[t.chatID] {
		return false
	}
	if t.chatID != "" && s.activeChat[t.chatID] >= s.opts.MaxPerGroup {
		return false
	}
	return true
}

func (s *Scheduler) reserveTaskLocked(t *queuedTask) {
	if t.queueTimer != nil {
		t.queueTimer.Stop()
		t.queueTimer = nil
	}
	t.active = true
	s.activeTotal++
	s.activeChat[t.chatID]++
	if t.serial {
		s.serialChat[t.chatID] = true
	}
	s.activeUser[t.userKey] = t
	s.wg.Add(1)
}

func (s *Scheduler) startTaskLocked(t *queuedTask) {
	s.reserveTaskLocked(t)
	go s.runReservedTask(t)
}

func (s *Scheduler) runReservedTask(t *queuedTask) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("scheduler task panic recovered",
				"chat", t.chatID, "user", t.userID, "panic", r, "stack", string(debug.Stack()))
			t.cancel()
		}
		s.finishTask(t)
		s.wg.Done()
	}()
	<-t.ready
	if t.runCtx.Err() == nil {
		t.fn(t.runCtx)
	}
}

func (s *Scheduler) finishTask(t *queuedTask) {
	s.mu.Lock()
	s.activeTotal--
	if t.serial {
		delete(s.serialChat, t.chatID)
	}
	if s.activeChat[t.chatID] <= 1 {
		delete(s.activeChat, t.chatID)
	} else {
		s.activeChat[t.chatID]--
	}
	if s.activeUser[t.userKey] == t {
		delete(s.activeUser, t.userKey)
	}
	if !t.doneClosed {
		t.doneClosed = true
		close(t.done)
	}
	// Promote next queued task of this same user into waitOrder if present.
	if !s.closed {
		if q := s.userQueues[t.userKey]; len(q) > 0 {
			head := q[0]
			if !s.inWaitOrderLocked(head) {
				s.waitOrder = append(s.waitOrder, head)
			}
		}
		s.dispatchLocked()
	}
	s.mu.Unlock()
}

func (s *Scheduler) expireQueuedTask(t *queuedTask, err error) {
	if err == nil {
		err = context.Canceled
	}
	s.mu.Lock()
	if s.terminateQueuedLocked(t, err, true) {
		s.dispatchLocked()
	}
	s.mu.Unlock()
}

// terminateQueuedLocked removes a still-waiting (non-active) task from all queues,
// stops its queue timer, optionally promotes the user's next queued task into
// waitOrder, and closes t.done exactly once. Must be called with s.mu held.
func (s *Scheduler) terminateQueuedLocked(t *queuedTask, err error, promoteNext bool) bool {
	if t.active || t.doneClosed {
		return false
	}
	wasInWait := s.removeFromWaitOrderByPtrLocked(t)
	_, wasHead := s.removeFromUserQueueLocked(t)
	if t.queueTimer != nil {
		t.queueTimer.Stop()
		t.queueTimer = nil
	}
	t.doneClosed = true
	t.termErr = err
	t.cancel()
	close(t.done)
	if promoteNext && !s.closed && (wasHead || wasInWait) && s.activeUser[t.userKey] == nil {
		if q := s.userQueues[t.userKey]; len(q) > 0 {
			head := q[0]
			if !s.inWaitOrderLocked(head) {
				s.waitOrder = append(s.waitOrder, head)
			}
		}
	}
	return true
}

func (s *Scheduler) inWaitOrderLocked(t *queuedTask) bool {
	for _, w := range s.waitOrder {
		if w == t {
			return true
		}
	}
	return false
}

func (s *Scheduler) dispatchLocked() {
	if s.closed {
		return
	}
	i := 0
	for i < len(s.waitOrder) {
		t := s.waitOrder[i]
		if t.runCtx.Err() != nil {
			s.terminateQueuedLocked(t, t.runCtx.Err(), true)
			continue
		}
		if s.canStartLocked(t) {
			s.removeWaitAtLocked(i)
			s.removeFromUserQueueLocked(t)
			s.startTaskLocked(t)
			continue
		}
		i++
	}
}

func (s *Scheduler) removeWaitAtLocked(idx int) {
	copy(s.waitOrder[idx:], s.waitOrder[idx+1:])
	s.waitOrder[len(s.waitOrder)-1] = nil
	s.waitOrder = s.waitOrder[:len(s.waitOrder)-1]
}

func (s *Scheduler) removeFromUserQueueLocked(t *queuedTask) (found, wasHead bool) {
	q := s.userQueues[t.userKey]
	for i, item := range q {
		if item == t {
			wasHead = i == 0
			q = append(q[:i], q[i+1:]...)
			found = true
			break
		}
	}
	if len(q) == 0 {
		delete(s.userQueues, t.userKey)
	} else {
		s.userQueues[t.userKey] = q
	}
	return found, wasHead
}

// CancelUser stops the active task and drops all queued tasks for (chatID, userID).
func (s *Scheduler) CancelUser(chatID, userID string) int {
	userKey := sessionkey.User(chatID, userID)
	s.mu.Lock()
	count := 0
	if cur := s.activeUser[userKey]; cur != nil {
		cur.cancel()
		count++
	}
	for _, t := range append([]*queuedTask(nil), s.userQueues[userKey]...) {
		if s.terminateQueuedLocked(t, context.Canceled, false) {
			count++
		}
	}
	s.dispatchLocked()
	s.mu.Unlock()
	return count
}

// CancelUserAllChats stops all active and queued tasks belonging to userID across every chat.
func (s *Scheduler) CancelUserAllChats(userID string) int {
	if userID == "" {
		return 0
	}
	s.mu.Lock()
	count := 0
	for _, t := range s.activeUser {
		if t.userID == userID {
			t.cancel()
			count++
		}
	}
	var toDrop []*queuedTask
	for _, q := range s.userQueues {
		for _, t := range q {
			if t.userID == userID {
				toDrop = append(toDrop, t)
			}
		}
	}
	for _, t := range toDrop {
		if s.terminateQueuedLocked(t, context.Canceled, false) {
			count++
		}
	}
	s.dispatchLocked()
	s.mu.Unlock()
	return count
}

// CancelChat stops all active and queued tasks in chatID (optionally excluding admins).
func (s *Scheduler) CancelChat(chatID string) int {
	s.mu.Lock()
	count := 0
	for _, t := range s.activeUser {
		if t.chatID == chatID {
			t.cancel()
			count++
		}
	}
	var toDrop []*queuedTask
	for _, q := range s.userQueues {
		for _, t := range q {
			if t.chatID == chatID {
				toDrop = append(toDrop, t)
			}
		}
	}
	for _, t := range toDrop {
		if s.terminateQueuedLocked(t, context.Canceled, false) {
			count++
		}
	}
	s.dispatchLocked()
	s.mu.Unlock()
	return count
}

func (s *Scheduler) removeFromWaitOrderByPtrLocked(target *queuedTask) bool {
	for i, w := range s.waitOrder {
		if w == target {
			s.removeWaitAtLocked(i)
			return true
		}
	}
	return false
}

// HasUserTask reports whether (chatID, userID) currently has an active or queued task.
func (s *Scheduler) HasUserTask(chatID, userID string) bool {
	if userID == "" {
		return false
	}
	userKey := sessionkey.User(chatID, userID)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.activeUser[userKey] != nil || len(s.userQueues[userKey]) > 0
}

func (s *Scheduler) Stats(chatID string) StatusSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	queuedTotal := 0
	queuedChat := 0
	for _, q := range s.userQueues {
		for _, t := range q {
			queuedTotal++
			if t.chatID == chatID {
				queuedChat++
			}
		}
	}
	return StatusSnapshot{
		ActiveGlobal: s.activeTotal,
		QueuedGlobal: queuedTotal,
		ActiveInChat: s.activeChat[chatID],
		QueuedInChat: queuedChat,
	}
}

func (s *Scheduler) Close() {
	s.mu.Lock()
	s.closed = true
	for _, t := range s.activeUser {
		t.cancel()
	}
	var toDrop []*queuedTask
	for _, q := range s.userQueues {
		toDrop = append(toDrop, q...)
	}
	for _, t := range toDrop {
		s.terminateQueuedLocked(t, ErrStopped, false)
	}
	s.waitOrder = nil
	s.mu.Unlock()
	s.wg.Wait()
}
